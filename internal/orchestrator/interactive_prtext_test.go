package orchestrator_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	llms "github.com/aholstenson/llms-go"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/session"
)

// revisingAgent is a chat agent whose conversations revise pull request
// text with a scripted answer and record every request.
type revisingAgent struct {
	*restoringAgent

	mu        sync.Mutex
	revisions []agent.PullRequestRevision
	revise    func(agent.PullRequestRevision) (*agent.Result, error)
}

func (a *revisingAgent) StartInteractive(ctx context.Context, actx *agent.Context, opts agent.InteractiveOptions) (agent.InteractiveConversation, error) {
	conv, err := a.restoringAgent.StartInteractive(ctx, actx, opts)
	if err != nil {
		return nil, err
	}
	return &revisingConversation{InteractiveConversation: conv, a: a}, nil
}

func (a *revisingAgent) RestoreInteractive(ctx context.Context, actx *agent.Context, state []byte, opts agent.InteractiveOptions) (agent.InteractiveConversation, error) {
	conv, err := a.restoringAgent.RestoreInteractive(ctx, actx, state, opts)
	if err != nil {
		return nil, err
	}
	return &revisingConversation{InteractiveConversation: conv, a: a}, nil
}

func (a *revisingAgent) requests() []agent.PullRequestRevision {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agent.PullRequestRevision(nil), a.revisions...)
}

type revisingConversation struct {
	agent.InteractiveConversation
	a *revisingAgent
}

func (c *revisingConversation) RevisePullRequest(_ context.Context, in agent.PullRequestRevision) (*agent.Result, error) {
	c.a.mu.Lock()
	c.a.revisions = append(c.a.revisions, in)
	revise := c.a.revise
	c.a.mu.Unlock()
	if revise == nil {
		return nil, errors.New("no revision scripted")
	}
	return revise(in)
}

var _ = Describe("Revising the text of a person's pull request from a chat", func() {
	const (
		prRef       = "7"
		personTitle = "Add blog publication dates"
		personBody  = "Shows the date a post was published.\n\nRun migration 278 first."
	)

	var (
		h       *chatHarness
		reviser *revisingAgent
	)

	BeforeEach(func() {
		h = newChatHarness()
		reviser = &revisingAgent{restoringAgent: h.env.agent}
		reviser.revise = func(in agent.PullRequestRevision) (*agent.Result, error) {
			return &agent.Result{
				Title:       in.Title,
				Description: strings.ReplaceAll(in.Description, "278", "279 and 280"),
			}, nil
		}
		h.env.serviceAgent = reviser

		// A person opened pull request 7 from the branch "feature".
		dir, err := os.MkdirTemp(h.env.tmpDir, "person-*")
		Expect(err).NotTo(HaveOccurred())
		gitIn(h.env.tmpDir, "clone", h.env.bareDir, dir)
		gitIn(dir, "config", "user.email", "person@example.com")
		gitIn(dir, "config", "user.name", "Person")
		gitIn(dir, "checkout", "-b", "feature")
		Expect(os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o644)).To(Succeed())
		gitIn(dir, "add", "-A")
		gitIn(dir, "commit", "-m", "Add the feature")
		gitIn(dir, "push", "origin", "feature")
		h.env.forgeInst.pullRequests[prRef] = &forge.PullRequestDetails{
			Ref: prRef, State: "open", HeadBranch: "feature", HeadSHA: gitIn(dir, "rev-parse", "HEAD"),
			HeadRepo: "owner/repo", BaseBranch: "main", BaseRepo: "owner/repo",
			Title: personTitle, Body: personBody, URL: "https://github.com/test/repo/pull/7",
		}
	})

	startOnPR := func(svc *orchestrator.Service) string {
		GinkgoHelper()
		resp, err := svc.StartJob(h.ctx, &v1.StartJobRequest{
			Project: "test-project", Prompt: "renumber the migrations", Interactive: true,
			StartFrom: &v1.StartJobRequest_PrRef{PrRef: prRef},
		})
		Expect(err).NotTo(HaveOccurred())
		h.settlesAs(resp.SessionId, session.StateAwaitingInput)
		return resp.SessionId
	}

	submit := func(svc *orchestrator.Service, id string, prText bool) string {
		GinkgoHelper()
		var submitID string
		Eventually(func() error {
			resp, err := svc.SubmitSession(h.ctx, &v1.SubmitSessionRequest{SessionId: id, RevisePullRequestText: prText})
			if err == nil {
				submitID = resp.SubmitId
			}
			return err
		}, "10s", "50ms").Should(Succeed())
		return submitID
	}

	storedPR := func() forge.PullRequestDetails {
		h.env.forgeInst.mu.Lock()
		defer h.env.forgeInst.mu.Unlock()
		return *h.env.forgeInst.pullRequests[prRef]
	}

	comments := func() []string {
		h.env.forgeInst.mu.Lock()
		defer h.env.forgeInst.mu.Unlock()
		return append([]string(nil), h.env.forgeInst.comments...)
	}

	updates := func() int {
		h.env.forgeInst.mu.Lock()
		defer h.env.forgeInst.mu.Unlock()
		return h.env.forgeInst.updateCalls
	}

	It("leaves the text alone without --pr-text", func() {
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startOnPR(svc)

		res := h.finalResult(id, submit(svc, id, false))
		Expect(res.Outcome).To(Equal(session.SubmitDelivered))
		Expect(res.Message).To(Equal("Submitted: https://github.com/test/repo/pull/7"))
		Expect(reviser.requests()).To(BeEmpty())
		Expect(updates()).To(BeZero())
		Expect(storedPR().Title).To(Equal(personTitle))
		Expect(storedPR().Body).To(Equal(personBody))
		Expect(h.session(id).PullRequestWritten).To(BeNil())
	})

	It("revises the text with --pr-text, records it, and later revises it only while nobody edits it", func() {
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startOnPR(svc)

		res := h.finalResult(id, submit(svc, id, true))
		Expect(res.Outcome).To(Equal(session.SubmitDelivered))
		requests := reviser.requests()
		Expect(requests).To(HaveLen(1))
		Expect(requests[0].Title).To(Equal(personTitle))
		Expect(requests[0].Description).To(Equal(personBody), "the agent revises the person's text, it does not start over")

		revisedBody := "Shows the date a post was published.\n\nRun migration 279 and 280 first."
		Expect(storedPR().Body).To(Equal(revisedBody))
		Expect(storedPR().Title).To(Equal(personTitle))
		Expect(h.session(id).PullRequestWritten).To(Equal(&session.PullRequestText{
			Body: revisedBody, Description: revisedBody,
		}), "the request did not write the title, so the record does not claim it")
		Expect(res.Message).To(ContainSubstring("At the user's request, kvarn replaced the pull request description"))
		Expect(comments()).To(HaveLen(1))
		Expect(comments()[0]).To(ContainSubstring("At the user's request, kvarn replaced the pull request description"))

		// The text is kvarn's now, so a submit without the flag revises it.
		reviser.mu.Lock()
		reviser.revise = func(in agent.PullRequestRevision) (*agent.Result, error) {
			return &agent.Result{Title: in.Title, Description: in.Description + "\n\nAlso renames the helper."}, nil
		}
		reviser.mu.Unlock()
		h.turn(svc, id, "rename the helper")
		res = h.finalResult(id, submit(svc, id, false))
		Expect(res.Outcome).To(Equal(session.SubmitDelivered))
		Expect(reviser.requests()).To(HaveLen(2))
		Expect(storedPR().Body).To(Equal(revisedBody + "\n\nAlso renames the helper."))
		Expect(comments()).To(HaveLen(2))
		Expect(comments()[1]).To(ContainSubstring("Updated the pull request description to match the change as it is now."))

		// A person edits the description: a submit without the flag keeps it.
		h.env.forgeInst.mu.Lock()
		h.env.forgeInst.pullRequests[prRef].Body = "The person's own description."
		h.env.forgeInst.mu.Unlock()
		h.turn(svc, id, "add a test")
		res = h.finalResult(id, submit(svc, id, false))
		Expect(res.Outcome).To(Equal(session.SubmitDelivered))
		Expect(storedPR().Body).To(Equal("The person's own description."))
		Expect(comments()).To(HaveLen(3))
		Expect(comments()[2]).To(ContainSubstring("The description was edited by hand, so this run left it as it is."))
	})

	It("keeps a title that --pr-text did not write from a later revision", func() {
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startOnPR(svc)

		// The request changes only the description.
		res := h.finalResult(id, submit(svc, id, true))
		Expect(res.Outcome).To(Equal(session.SubmitDelivered))
		revisedBody := "Shows the date a post was published.\n\nRun migration 279 and 280 first."
		Expect(storedPR().Body).To(Equal(revisedBody))
		Expect(storedPR().Title).To(Equal(personTitle))

		// A later submit without the flag wants a new title too.
		reviser.mu.Lock()
		reviser.revise = func(in agent.PullRequestRevision) (*agent.Result, error) {
			return &agent.Result{Title: "Renumber the migrations", Description: in.Description + "\n\nAlso renames the helper."}, nil
		}
		reviser.mu.Unlock()
		h.turn(svc, id, "rename the helper")
		res = h.finalResult(id, submit(svc, id, false))
		Expect(res.Outcome).To(Equal(session.SubmitDelivered))
		Expect(reviser.requests()).To(HaveLen(2))
		Expect(storedPR().Title).To(Equal(personTitle), "the person's title stays")
		Expect(storedPR().Body).To(Equal(revisedBody + "\n\nAlso renames the helper."))
		Expect(h.session(id).PullRequestWritten.Title).To(BeEmpty())
		Expect(comments()).To(HaveLen(2))
		Expect(comments()[1]).To(ContainSubstring("Updated the pull request description to match the change as it is now."))
		Expect(comments()[1]).NotTo(ContainSubstring("edited by hand"))
	})

	It("says that the text was not revised when the budget is spent", func() {
		usd := func(v float64) *float64 { return &v }
		h.env.pricing = llms.NewPricingManager(slog.New(slog.NewTextHandler(io.Discard, nil)))
		h.env.limits = project.InteractiveLimits{MaxCostUSD: usd(5), MaxTurnCostUSD: usd(10)}
		h.env.chat.spend = func(turn int) int {
			if turn == 2 {
				return 2_000_000 // $6 at $3 per million input tokens.
			}
			return 0
		}
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startOnPR(svc)
		h.turn(svc, id, "do a lot")

		res := h.finalResult(id, submit(svc, id, true))
		Expect(res.Outcome).To(Equal(session.SubmitDelivered))
		Expect(res.Message).To(ContainSubstring(
			"The pull request title and description were not revised as the user asked: the session's budget is spent."))
		Expect(reviser.requests()).To(BeEmpty())
		Expect(updates()).To(BeZero())
		Expect(storedPR().Body).To(Equal(personBody))
		Expect(h.session(id).PullRequestWritten).To(BeNil())
	})

	It("keeps the request through a delivery retry after a restart", func() {
		DeferCleanup(orchestrator.SetDeliveryBackoffForTest(2 * time.Second))
		first := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startOnPR(first)

		// The forge cannot be read, so the push waits for a retry.
		h.env.forgeInst.mu.Lock()
		h.env.forgeInst.getPRErr = &forge.APIError{Op: "get pull request", StatusCode: 502, Body: "bad gateway"}
		h.env.forgeInst.mu.Unlock()
		submitID := submit(first, id, true)
		Eventually(h.message(id), "20s").Should(ContainSubstring("retrying"))
		stop(first)

		h.env.forgeInst.mu.Lock()
		h.env.forgeInst.getPRErr = nil
		h.env.forgeInst.mu.Unlock()
		h.env.boot(orchestrator.InteractivePolicy{}, nil)

		res := h.finalResult(id, submitID)
		Expect(res.Outcome).To(Equal(session.SubmitDelivered))
		Expect(res.Message).To(ContainSubstring(
			"The pull request title and description were not revised as the user asked: the delivery was retried"))
		Expect(comments()).To(HaveLen(1))
		Expect(comments()[0]).To(ContainSubstring("not revised as the user asked"))
		Expect(updates()).To(BeZero())
		Expect(storedPR().Body).To(Equal(personBody))
	})
})
