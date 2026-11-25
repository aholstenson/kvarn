//go:build darwin

package orchestrator_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/attachment"
	"github.com/aholstenson/kvarn/internal/config/credential"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/sandbox/transfer"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
	"github.com/aholstenson/kvarn/internal/vm"
	"github.com/aholstenson/kvarn/internal/vm/local"
)

// vmChatAgent is an interactive agent that needs no model: each turn runs
// one shell command in the guest's session shell. The shell keeps a variable
// the first turn sets, so a later turn can tell whether the guest's memory
// survived.
type vmChatAgent struct{}

func (vmChatAgent) Start(context.Context, *agent.Context) (agent.Conversation, error) {
	return nil, fmt.Errorf("vmChatAgent only holds interactive sessions")
}

func (vmChatAgent) StartInteractive(_ context.Context, actx *agent.Context, _ agent.InteractiveOptions) (agent.InteractiveConversation, error) {
	return &vmChatConversation{actx: actx}, nil
}

func (vmChatAgent) RestoreInteractive(_ context.Context, actx *agent.Context, state []byte, _ agent.InteractiveOptions) (agent.InteractiveConversation, error) {
	c := &vmChatConversation{actx: actx}
	return c, json.Unmarshal(state, &c.state)
}

type vmChatConversation struct {
	actx  *agent.Context
	mu    sync.Mutex
	state struct {
		Turns int `json:"turns"`
	}
}

func (c *vmChatConversation) RunTurn(ctx context.Context, _ agent.UserMessage) (*agent.TurnResult, error) {
	c.mu.Lock()
	c.state.Turns++
	turn := c.state.Turns
	c.mu.Unlock()
	cmd := fmt.Sprintf(`echo "${KVARN_MARK:-unset}" > turn%d.txt`, turn)
	if turn == 1 {
		cmd = `export KVARN_MARK=mark-$$; echo "$KVARN_MARK" > turn1.txt`
	}
	resp, err := c.actx.Runner.SessionExec(ctx, &v1.SessionExecRequest{SessionId: c.actx.SessionID, Command: cmd, TimeoutSeconds: 30}, nil)
	if err != nil {
		return nil, err
	}
	if resp.ExitCode != 0 {
		return nil, fmt.Errorf("turn command failed: %s", resp.Stderr)
	}
	return &agent.TurnResult{Outcome: agent.OutcomeReply, Text: fmt.Sprintf("turn %d done", turn)}, nil
}

func (c *vmChatConversation) Run(ctx context.Context, followup string) (string, error) {
	res, err := c.RunTurn(ctx, agent.UserMessage{Text: followup})
	if err != nil {
		return "", err
	}
	return res.Text, nil
}
func (c *vmChatConversation) Summarize(context.Context) (*agent.Result, error) {
	return &agent.Result{Title: "chat", Description: "chat"}, nil
}
func (c *vmChatConversation) Close() error { return nil }
func (c *vmChatConversation) PlanPromptAttachments(_ context.Context, f []attachment.File) ([]attachment.File, error) {
	return f, nil
}
func (c *vmChatConversation) Enqueue(agent.UserMessage) bool { return false }
func (c *vmChatConversation) Interrupt() bool                { return false }
func (c *vmChatConversation) ExportState() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return json.Marshal(c.state)
}

// This spec boots real VMs. It runs only when KVARN_VM_IMAGE names a base
// image, and the test binary must carry the runner and the virtualization
// entitlement:
//
//	go test -c -tags embedrunner -o orchestrator.test ./internal/orchestrator
//	codesign -f --entitlements entitlements.plist -s - orchestrator.test
//	KVARN_VM_IMAGE=$PWD/dist/arm64/disk.qcow2 ./orchestrator.test -ginkgo.focus "real VM" -ginkgo.v
var _ = Describe("Interactive sessions on a real VM", func() {
	It("suspends, resumes and survives a restart with the guest's memory", func() {
		image := os.Getenv("KVARN_VM_IMAGE")
		if image == "" {
			Skip("KVARN_VM_IMAGE is not set")
		}
		if runtime.GOARCH != "arm64" {
			Skip("snapshots need Apple silicon")
		}
		ctx := context.Background()
		tmpDir := GinkgoT().TempDir()
		bareDir := filepath.Join(tmpDir, "repo.git")
		gitIn(tmpDir, "init", "--bare", "-b", "main", bareDir)
		seed := filepath.Join(tmpDir, "seed")
		gitIn(tmpDir, "clone", bareDir, seed)
		gitIn(seed, "config", "user.email", "test@test.com")
		gitIn(seed, "config", "user.name", "Test")
		Expect(os.WriteFile(filepath.Join(seed, "kvarn.yml"), []byte("version: 1\n"), 0o644)).To(Succeed())
		gitIn(seed, "add", "-A")
		gitIn(seed, "commit", "-m", "initial")
		gitIn(seed, "push", "origin", "main")

		sessionMgr := session.NewManager(session.NewMemStore())
		forgeInst := &mockForge{scmImpl: &gitscm.Git{}, pullRequests: map[string]*forge.PullRequestDetails{}}
		boot := func() (*orchestrator.Service, *local.Provider) {
			// The zero value, not NewProvider: the startup sweep would delete
			// the files of VMs that another process on this host runs.
			provider := &local.Provider{}
			img, err := provider.PrepareImage(ctx, vm.BaseImage{DiskImagePath: image})
			Expect(err).NotTo(HaveOccurred())
			svc := orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{
				JobsDir:    filepath.Join(tmpDir, "jobs"),
				Provider:   provider,
				CreateOpts: vm.CreateOpts{Image: img},
				ProjectStore: &memProjectStore{projects: map[string]*project.Project{
					"test-project": {Name: "test-project", RepoURL: bareDir, DefaultBranch: "main", Forge: "test-forge"},
				}},
				CredentialStore: &memCredentialStore{creds: map[string]*credential.Credential{
					"test-cred": {Name: "test-cred", Config: map[string]string{"token": "x"}},
				}},
				ForgeConfigStore: &memForgeConfigStore{configs: map[string]*forgeconfig.ForgeConfig{
					"test-forge": {Name: "test-forge", Type: "mock", BranchPrefix: "kvarn", Credential: "test-cred"},
				}},
				ForgeTypes: map[string]forge.Forge{"mock": forgeInst},
				SessionMgr: sessionMgr,
				Agent:      vmChatAgent{},
				Transferer: &transfer.StreamingTransferer{},
			})
			DeferCleanup(stop, svc)
			return svc, provider
		}
		settles := func(id string, state session.State) {
			GinkgoHelper()
			Eventually(func() session.State {
				sess, _ := sessionMgr.Get(ctx, id)
				return sess.State
			}, "5m", "100ms").Should(Equal(state))
		}
		lifecycle := func(id string) []session.LifecycleEvent {
			list, err := sessionMgr.ListEvents(ctx, id, 0, 100000)
			Expect(err).NotTo(HaveOccurred())
			var out []session.LifecycleEvent
			for _, we := range list {
				if e, ok := we.Event.(session.LifecycleEvent); ok {
					out = append(out, e)
				}
			}
			return out
		}
		var id string
		turnsEnded := func() int {
			list, err := sessionMgr.ListEvents(ctx, id, 0, 100000)
			Expect(err).NotTo(HaveOccurred())
			n := 0
			for _, we := range list {
				if t, ok := we.Event.(session.TurnEvent); ok && t.Phase == session.TurnEnded {
					n++
				}
			}
			return n
		}
		checkpointFile := func(id, name string) string {
			GinkgoHelper()
			info, err := sessionMgr.GetSuspendInfo(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(gitIn(info.ClonePath, "show", info.CheckpointCommit+":"+name))
		}
		report := func(what string, e session.LifecycleEvent) {
			AddReportEntry(what, fmt.Sprintf("%s via method %d in %s", e.Reason, e.Method, e.Duration))
			GinkgoWriter.Printf("%s: reason=%s method=%d duration=%s error=%q\n", what, e.Reason, e.Method, e.Duration, e.Error)
		}

		svc, _ := boot()
		start := time.Now()
		resp, err := svc.StartJob(ctx, &v1.StartJobRequest{Project: "test-project", Prompt: "chat", Interactive: true})
		Expect(err).NotTo(HaveOccurred())
		id = resp.SessionId
		settles(id, session.StateAwaitingInput)
		GinkgoWriter.Printf("first turn after %s\n", time.Since(start))
		mark := checkpointFile(id, "turn1.txt")
		Expect(mark).To(HavePrefix("mark-"))

		_, err = svc.SuspendSession(ctx, &v1.SuspendSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		settles(id, session.StateSuspended)
		events := lifecycle(id)
		report("suspend", events[0])
		Expect(events[0].Method).To(Equal(session.LifecycleMemorySnapshot))

		sendStart := time.Now()
		_, err = svc.SendMessage(ctx, &v1.SendMessageRequest{SessionId: id, Text: "second"})
		Expect(err).NotTo(HaveOccurred())
		Eventually(turnsEnded, "5m", "100ms").Should(Equal(2))
		settles(id, session.StateAwaitingInput)
		GinkgoWriter.Printf("message to reply after resume: %s\n", time.Since(sendStart))
		events = lifecycle(id)
		report("resume", events[1])
		Expect(events[1].Method).To(Equal(session.LifecycleMemorySnapshot))
		Expect(checkpointFile(id, "turn2.txt")).To(Equal(mark), "the shell kept its variable")

		// The shutdown saves the session; a new process takes it over.
		stopStart := time.Now()
		stop(svc)
		GinkgoWriter.Printf("shutdown with suspend: %s\n", time.Since(stopStart))
		events = lifecycle(id)
		report("shutdown suspend", events[2])
		Expect(events[2].Method).To(Equal(session.LifecycleMemorySnapshot))

		svc2, _ := boot()
		sendStart = time.Now()
		_, err = svc2.SendMessage(ctx, &v1.SendMessageRequest{SessionId: id, Text: "third"})
		Expect(err).NotTo(HaveOccurred())
		Eventually(turnsEnded, "5m", "100ms").Should(Equal(3))
		settles(id, session.StateAwaitingInput)
		GinkgoWriter.Printf("message to reply after restart: %s\n", time.Since(sendStart))
		events = lifecycle(id)
		report("resume after restart", events[3])
		Expect(events[3].Method).To(Equal(session.LifecycleMemorySnapshot))
		Expect(checkpointFile(id, "turn3.txt")).To(Equal(mark), "the guest's memory survived the restart")

		_, err = svc2.EndSession(ctx, &v1.EndSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		settles(id, session.StateCompleted)
	})
})
