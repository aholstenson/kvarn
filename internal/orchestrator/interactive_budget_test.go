package orchestrator_test

import (
	"context"
	"io"
	"log/slog"

	"connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	llms "github.com/aholstenson/llms-go"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/cmd/client"
	"github.com/aholstenson/kvarn/internal/config/apikey"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/orchestrator/auth"
	"github.com/aholstenson/kvarn/internal/session"
)

var _ = Describe("RaiseSessionBudget", func() {
	var (
		ctx                  context.Context
		addr, token          string
		chat, other, notChat string
		mgr                  session.Manager
	)

	BeforeEach(func() {
		ctx = context.Background()
		keys := &memAPIKeyStore{keys: map[string]*apikey.APIKey{}}
		token = addKey(keys, "scoped", "allowed-project")
		mgr = session.NewManager(session.NewMemStore())
		create := func(project string, interactive bool) string {
			s, err := mgr.Create(ctx, session.CreateParams{
				ProjectName: project, Prompt: "p", Mode: "auto", Interactive: interactive,
			})
			Expect(err).NotTo(HaveOccurred())
			return s.ID
		}
		chat = create("allowed-project", true)
		other = create("other-project", true)
		notChat = create("allowed-project", false)
		addr = serveOrchestrator(orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{
			SessionMgr: mgr, APIKeyStore: keys, AuthEnabled: true,
		}), auth.NewInterceptor(keys))
	})

	raise := func(tok, id string) error {
		_, err := client.NewOrchestrator(addr, tok).RaiseSessionBudget(ctx,
			&v1.RaiseSessionBudgetRequest{SessionId: id, MaxUsd: 40})
		return err
	}

	It("authorizes like the other interactive session RPCs", func() {
		Expect(connect.CodeOf(raise("", chat))).To(Equal(connect.CodeUnauthenticated))
		Expect(connect.CodeOf(raise(token, other))).To(Equal(connect.CodePermissionDenied))
		Expect(connect.CodeOf(raise(token, "missing"))).To(Equal(connect.CodeNotFound))
		Expect(connect.CodeOf(raise(token, notChat))).To(Equal(connect.CodeFailedPrecondition))
	})

	It("refuses to raise a session that has finished", func() {
		Expect(mgr.UpdateState(ctx, chat, session.StateCompleted, "done")).To(Succeed())
		Expect(connect.CodeOf(raise(token, chat))).To(Equal(connect.CodeFailedPrecondition))
	})
})

var _ = Describe("Budget events on the wire", func() {
	It("carries every budget event kind and the budget turn outcome", func() {
		ctx := context.Background()
		mgr := session.NewManager(session.NewMemStore())
		sess, err := mgr.Create(ctx, session.CreateParams{
			ProjectName: "proj", Prompt: "p", Mode: "auto", Interactive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		id := sess.ID
		for _, ev := range []session.Event{
			session.BudgetEvent{
				SessionID: id, Kind: session.BudgetTurnCapReached, SpentUSD: 9, LimitUSD: 20,
				CeilingUSD: 80, TurnSpentUSD: 5.5, TurnLimitUSD: 5, Turn: 2,
			},
			session.TurnEvent{SessionID: id, Phase: session.TurnEnded, Turn: 2, Outcome: session.TurnOutcomeBudget},
			session.BudgetEvent{SessionID: id, Kind: session.BudgetReached, SpentUSD: 20.1, LimitUSD: 20, CeilingUSD: 80, Turn: 3},
		} {
			Expect(mgr.EmitEvent(ctx, id, ev)).To(Succeed())
		}
		Expect(mgr.RaiseBudget(ctx, id, session.BudgetRaise{
			MaxUSD: 40, PreviousUSD: 20, SpentUSD: 20.1, CeilingUSD: 80, KeyID: "key-1",
		})).To(Succeed())

		addr := serveOrchestrator(orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{SessionMgr: mgr}))
		resp, err := client.NewOrchestrator(addr, "").ListSessionEvents(ctx,
			&v1.ListSessionEventsRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Events).To(HaveLen(4))

		turnCap := resp.Events[0].GetBudget()
		Expect(turnCap.Kind).To(Equal(v1.BudgetEventKind_BUDGET_EVENT_KIND_TURN_CAP_REACHED))
		Expect(turnCap.TurnSpentUsd).To(Equal(5.5))
		Expect(turnCap.TurnLimitUsd).To(Equal(5.0))
		Expect(turnCap.Turn).To(Equal(int32(2)))

		Expect(resp.Events[1].GetTurn().Outcome).To(Equal(v1.TurnOutcome_TURN_OUTCOME_BUDGET_REACHED))

		reached := resp.Events[2].GetBudget()
		Expect(reached.Kind).To(Equal(v1.BudgetEventKind_BUDGET_EVENT_KIND_REACHED))
		Expect(reached.SpentUsd).To(Equal(20.1))
		Expect(reached.LimitUsd).To(Equal(20.0))
		Expect(reached.CeilingUsd).To(Equal(80.0))

		raised := resp.Events[3].GetBudget()
		Expect(raised.Kind).To(Equal(v1.BudgetEventKind_BUDGET_EVENT_KIND_RAISED))
		Expect(raised.LimitUsd).To(Equal(40.0))
		Expect(raised.PreviousLimitUsd).To(Equal(20.0))
		Expect(raised.RaisedByKeyId).To(Equal("key-1"))
	})
})

var _ = Describe("Chat budgets", func() {
	var (
		ctx context.Context
		env *suspendEnv
	)

	BeforeEach(func() {
		ctx = context.Background()
		env = newSuspendEnv()
		env.pricing = llms.NewPricingManager(slog.New(slog.NewTextHandler(io.Discard, nil)))
	})

	sessionOf := func(id string) *session.Session {
		GinkgoHelper()
		sess, err := env.sessionMgr.Get(ctx, id)
		Expect(err).NotTo(HaveOccurred())
		return sess
	}
	settlesAs := func(id string, state session.State) {
		GinkgoHelper()
		Eventually(func() session.State { return sessionOf(id).State }, "20s", "20ms").Should(Equal(state))
	}
	eventsOf := func(id string) []session.Event {
		GinkgoHelper()
		list, err := env.sessionMgr.ListEvents(ctx, id, 0, 10000)
		Expect(err).NotTo(HaveOccurred())
		out := make([]session.Event, len(list))
		for i, we := range list {
			out[i] = we.Event
		}
		return out
	}
	budgetEvents := func(id string) []session.BudgetEvent {
		var out []session.BudgetEvent
		for _, e := range eventsOf(id) {
			if b, ok := e.(session.BudgetEvent); ok {
				out = append(out, b)
			}
		}
		return out
	}
	turns := func(id string, phase session.TurnPhase) []session.TurnEvent {
		var out []session.TurnEvent
		for _, e := range eventsOf(id) {
			if t, ok := e.(session.TurnEvent); ok && t.Phase == phase {
				out = append(out, t)
			}
		}
		return out
	}
	turnsEnded := func(id string) func() int {
		return func() int { return len(turns(id, session.TurnEnded)) }
	}
	startIdle := func(svc *orchestrator.Service) string {
		GinkgoHelper()
		resp, err := svc.StartJob(ctx, &v1.StartJobRequest{Project: "test-project", Prompt: "add a greeting", Interactive: true})
		Expect(err).NotTo(HaveOccurred())
		settlesAs(resp.SessionId, session.StateAwaitingInput)
		return resp.SessionId
	}
	send := func(svc *orchestrator.Service, id, text string) {
		GinkgoHelper()
		_, err := svc.SendMessage(ctx, &v1.SendMessageRequest{SessionId: id, Text: text})
		Expect(err).NotTo(HaveOccurred())
	}
	usd := func(v float64) *float64 { return &v }
	// spendOn makes the given turns spend dollars each.
	spendOn := func(dollars float64, turnNumbers ...int) {
		env.chat.spend = func(turn int) int {
			for _, n := range turnNumbers {
				if n == turn {
					return int(dollars / 3 * 1_000_000)
				}
			}
			return 0
		}
	}

	It("stops a turn at the turn cap and runs the next message", func() {
		env.limits = project.InteractiveLimits{MaxCostUSD: usd(20), MaxTurnCostUSD: usd(2)}
		spendOn(3, 2)
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)

		send(svc, id, "do a lot")
		Eventually(turnsEnded(id), "20s").Should(Equal(2))
		settlesAs(id, session.StateAwaitingInput)
		ended := turns(id, session.TurnEnded)
		Expect(ended[1].Outcome).To(Equal(session.TurnOutcomeBudget))
		Expect(ended[1].Error).To(ContainSubstring("$2.00"))
		Expect(budgetEvents(id)).To(ConsistOf(
			And(
				HaveField("Kind", session.BudgetTurnCapReached),
				HaveField("Turn", 2),
				HaveField("TurnLimitUSD", 2.0),
				HaveField("TurnSpentUSD", BeNumerically("~", 3, 0.01)),
				HaveField("LimitUSD", 20.0),
				HaveField("CeilingUSD", 80.0),
			),
		))

		send(svc, id, "a small change")
		Eventually(turnsEnded(id), "20s").Should(Equal(3))
		settlesAs(id, session.StateAwaitingInput)
		Expect(turns(id, session.TurnEnded)[2].Outcome).To(Equal(session.TurnOutcomeReply))
	})

	It("stops the session at its total and refuses the next message", func() {
		env.limits = project.InteractiveLimits{MaxCostUSD: usd(5), MaxTurnCostUSD: usd(10)}
		spendOn(6, 2)
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)

		send(svc, id, "do a lot")
		Eventually(turnsEnded(id), "20s").Should(Equal(2))
		settlesAs(id, session.StateAwaitingInput)
		ended := turns(id, session.TurnEnded)
		Expect(ended[1].Outcome).To(Equal(session.TurnOutcomeBudget))
		Expect(ended[1].Error).To(ContainSubstring("budget of $5.00 is spent"))
		Expect(budgetEvents(id)).To(ConsistOf(And(
			HaveField("Kind", session.BudgetReached),
			HaveField("Turn", 2),
			HaveField("LimitUSD", 5.0),
			HaveField("CeilingUSD", 20.0),
			HaveField("SpentUSD", BeNumerically("~", 6, 0.01)),
		)))

		send(svc, id, "one more thing")
		Eventually(func() []session.BudgetEvent { return budgetEvents(id) }, "10s").Should(HaveLen(2))
		Eventually(func() string { return sessionOf(id).Message }, "10s").Should(ContainSubstring("RaiseSessionBudget"))
		Expect(turns(id, session.TurnStarted)).To(HaveLen(2), "no turn starts over the session total")
		Expect(sessionOf(id).State).To(Equal(session.StateAwaitingInput), "the session stays open")
	})

	raise := func(svc *orchestrator.Service, id string, maxUSD float64) (*v1.RaiseSessionBudgetResponse, error) {
		return svc.RaiseSessionBudget(ctx, &v1.RaiseSessionBudgetRequest{SessionId: id, MaxUsd: maxUSD})
	}
	// spendPastTotal starts a session with a $5 total whose second turn
	// spends $6.
	spendPastTotal := func(svc *orchestrator.Service) string {
		GinkgoHelper()
		id := startIdle(svc)
		send(svc, id, "do a lot")
		Eventually(turnsEnded(id), "20s").Should(Equal(2))
		settlesAs(id, session.StateAwaitingInput)
		Expect(budgetEvents(id)).To(HaveLen(1))
		return id
	}

	It("raises a spent budget so that the next message runs at once", func() {
		env.limits = project.InteractiveLimits{MaxCostUSD: usd(5), MaxTurnCostUSD: usd(10)}
		spendOn(6, 2)
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := spendPastTotal(svc)

		resp, err := raise(svc, id, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.MaxUsd).To(Equal(10.0))
		Expect(resp.CeilingUsd).To(Equal(20.0))
		Expect(resp.SpentUsd).To(BeNumerically("~", 6, 0.01))

		send(svc, id, "one more thing")
		Eventually(turnsEnded(id), "20s").Should(Equal(3))
		settlesAs(id, session.StateAwaitingInput)
		Expect(turns(id, session.TurnEnded)[2].Outcome).To(Equal(session.TurnOutcomeReply))
		Expect(sessionOf(id).BudgetMaxUSD).To(Equal(10.0))
		Expect(budgetEvents(id)[1]).To(And(
			HaveField("Kind", session.BudgetRaised),
			HaveField("LimitUSD", 10.0),
			HaveField("PreviousLimitUSD", 5.0),
			HaveField("CeilingUSD", 20.0),
		))
	})

	It("refuses a total above the ceiling or not above the spend, and allows a lower one", func() {
		env.limits = project.InteractiveLimits{MaxCostUSD: usd(5), MaxTurnCostUSD: usd(10), MaxCostCeilingUSD: usd(12)}
		spendOn(3, 2)
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)
		send(svc, id, "do some")
		Eventually(turnsEnded(id), "20s").Should(Equal(2))
		settlesAs(id, session.StateAwaitingInput)

		_, err := raise(svc, id, 13)
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		Expect(err.Error()).To(ContainSubstring("ceiling"))
		_, err = raise(svc, id, 2.5)
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		_, err = raise(svc, id, 0)
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))

		resp, err := raise(svc, id, 4)
		Expect(err).NotTo(HaveOccurred(), "a lower total above the spend is accepted")
		Expect(resp.MaxUsd).To(Equal(4.0))
	})

	It("stores a raise for a suspended session and applies it on resume", func() {
		env.limits = project.InteractiveLimits{MaxCostUSD: usd(5), MaxTurnCostUSD: usd(10)}
		spendOn(6, 2)
		first := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := spendPastTotal(first)
		stop(first)
		settlesAs(id, session.StateSuspended)

		second := env.boot(orchestrator.InteractivePolicy{}, nil)
		resp, err := raise(second, id, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.SpentUsd).To(BeNumerically("~", 6, 0.01))
		Expect(sessionOf(id).BudgetMaxUSD).To(Equal(10.0))

		env.chat.mu.Lock()
		env.chat.spend = nil
		env.chat.mu.Unlock()
		send(second, id, "one more thing")
		Eventually(turnsEnded(id), "20s").Should(Equal(3))
		settlesAs(id, session.StateAwaitingInput)
		Expect(turns(id, session.TurnEnded)[2].Outcome).To(Equal(session.TurnOutcomeReply))
	})

	submitted := func(id string) func() string {
		return func() string { return sessionOf(id).Message }
	}

	It("submits over budget without a summary or a fix turn", func() {
		env.limits = project.InteractiveLimits{MaxCostUSD: usd(5), MaxTurnCostUSD: usd(10)}
		env.commitFile("kvarn.yml", "version: 1\nvalidation:\n  required:\n    - name: Has hello\n      run: test -f hello.txt\n")
		spendOn(6, 2)
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := spendPastTotal(svc)

		_, err := svc.SubmitSession(ctx, &v1.SubmitSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		Eventually(submitted(id), "20s").Should(ContainSubstring("Submitted"))
		settlesAs(id, session.StateAwaitingInput)

		env.forgeInst.mu.Lock()
		opts := env.forgeInst.lastPROpts
		env.forgeInst.mu.Unlock()
		Expect(opts.Title).To(Equal("Apply agent changes"))
		Expect(opts.Body).To(ContainSubstring("No summary was written: the session's budget was spent."))
		Expect(env.chat.summaries.Load()).To(BeZero())
		Expect(turns(id, session.TurnStarted)).To(HaveLen(2))
	})

	It("stops an over-budget submit whose required step fails", func() {
		env.limits = project.InteractiveLimits{MaxCostUSD: usd(5), MaxTurnCostUSD: usd(10)}
		env.commitFile("kvarn.yml", "version: 1\nvalidation:\n  required:\n    - name: Never\n      run: exit 1\n")
		spendOn(6, 2)
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := spendPastTotal(svc)

		_, err := svc.SubmitSession(ctx, &v1.SubmitSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		Eventually(submitted(id), "20s").Should(ContainSubstring("the agent cannot fix them"))
		settlesAs(id, session.StateAwaitingInput)
		Expect(turns(id, session.TurnStarted)).To(HaveLen(2), "no fix turn over budget")
		env.forgeInst.mu.Lock()
		defer env.forgeInst.mu.Unlock()
		Expect(env.forgeInst.prCalls).To(BeZero())
	})
})
