package orchestrator_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	llms "github.com/aholstenson/llms-go"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/boottime"
	"github.com/aholstenson/kvarn/internal/config/credential"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/config/project"
	egressproxy "github.com/aholstenson/kvarn/internal/egress/proxy"
	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/orchestrator/scheduler"
	"github.com/aholstenson/kvarn/internal/preview"
	projconfig "github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/runner"
	"github.com/aholstenson/kvarn/internal/sandbox"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
	"github.com/aholstenson/kvarn/internal/vm"
)

// snapProvider is a VM provider that can save and resume VMs. A "VM" is the
// workspace directory of a snapSandbox; a snapshot records which one.
type snapProvider struct {
	mu sync.Mutex
	// unsupported makes Suspend refuse, as a provider without snapshots does.
	unsupported bool
	// destroyOnSuspend makes Suspend fail after it has stopped the VM.
	destroyOnSuspend bool
	// failResume makes Resume fail.
	failResume bool
	// snapshotBytes is the size of the state file a suspend writes.
	snapshotBytes int

	suspends, resumes int
	destroyed         []string
	// resumeGit is the git handler each resume gave the VM's network.
	resumeGit []http.Handler
}

type snapManifest struct {
	ID string `json:"id"`
}

func (p *snapProvider) Name() string { return "snap" }
func (p *snapProvider) PrepareImage(context.Context, vm.BaseImage) (*vm.ProviderImage, error) {
	return &vm.ProviderImage{}, nil
}
func (p *snapProvider) Create(context.Context, vm.CreateOpts) (*vm.VM, *vm.RunnerConn, error) {
	return nil, nil, errors.New("snapProvider boots nothing; the sandbox factory does")
}
func (p *snapProvider) Destroy(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.destroyed = append(p.destroyed, id)
	return nil
}
func (p *snapProvider) List(context.Context) ([]*vm.VM, error) { return nil, nil }

func (p *snapProvider) Suspend(_ context.Context, id, dir string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.unsupported {
		return fmt.Errorf("%w: test provider", vm.ErrSnapshotUnsupported)
	}
	if p.destroyOnSuspend {
		return fmt.Errorf("%w: test provider", vm.ErrDestroyedDuringSuspend)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, _ := json.Marshal(snapManifest{ID: id})
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "state"), make([]byte, p.snapshotBytes), 0o600); err != nil {
		return err
	}
	p.suspends++
	return nil
}

func (p *snapProvider) Resume(_ context.Context, dir string, opts vm.ResumeOpts) (*vm.VM, *vm.RunnerConn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resumeGit = append(p.resumeGit, opts.Network.GitHandler)
	if p.failResume {
		return nil, nil, errors.New("test provider cannot resume")
	}
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, nil, err
	}
	var m snapManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, nil, err
	}
	_ = os.RemoveAll(dir)
	p.resumes++
	return &vm.VM{ID: m.ID}, &vm.RunnerConn{}, nil
}

func (p *snapProvider) resumeGitHandlers() []http.Handler {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]http.Handler(nil), p.resumeGit...)
}

func (p *snapProvider) counts() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.suspends, p.resumes
}

// snapSandbox is a sandbox on a local workspace that can be suspended. After
// VMGone its workspace belongs to the snapshot, so Close keeps it.
type snapSandbox struct {
	*testSandbox
	id string
	// ca is the proxy CA the VM reports.
	ca []byte

	mu           sync.Mutex
	gone         bool
	closed       bool
	afterResumes int
	cancels      int
	// failExtract makes the extraction of the workspace fail.
	failExtract atomic.Bool
	// failImport makes each copy of host commits into the guest fail.
	failImport atomic.Bool
}

func (s *snapSandbox) VM() *vm.VM {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gone {
		return nil
	}
	return &vm.VM{ID: s.id, ProxyCAPEM: s.ca}
}

func (s *snapSandbox) PrepareSuspend(context.Context) (*sandbox.ResumeState, error) {
	return &sandbox.ResumeState{
		Token:          s.id,
		ShellSessionID: s.shellSessionID,
		WorkingDir:     s.workingDir,
		BaseCommit:     s.baseCommit,
	}, nil
}

func (s *snapSandbox) CancelSuspend() {
	s.mu.Lock()
	s.cancels++
	s.mu.Unlock()
}

func (s *snapSandbox) VMGone() {
	s.mu.Lock()
	s.gone = true
	s.mu.Unlock()
}

func (s *snapSandbox) AfterResume(context.Context, *vm.VM, *vm.RunnerConn) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gone = false
	s.afterResumes++
	return nil
}

func (s *snapSandbox) ExtractChanges(ctx context.Context, destDir string) error {
	if s.failExtract.Load() {
		return errors.New("extraction fails in this test")
	}
	return s.testSandbox.ExtractChanges(ctx, destDir)
}

// ExportCommits fails with ExtractChanges: a chat that keeps the guest's
// commits takes its checkpoint as an export.
func (s *snapSandbox) ExportCommits(ctx context.Context, snap sandbox.WorkspaceSnapshot, exclude []string, maxBytes int64, w io.Writer) (bool, error) {
	if s.failExtract.Load() {
		return false, errors.New("export fails in this test")
	}
	return s.testSandbox.ExportCommits(ctx, snap, exclude, maxBytes, w)
}

func (s *snapSandbox) ImportCommits(ctx context.Context, bundle io.Reader, size int64, refspecs []string) error {
	if s.failImport.Load() {
		return errors.New("import fails in this test")
	}
	return s.testSandbox.ImportCommits(ctx, bundle, size, refspecs)
}

func (s *snapSandbox) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	if !s.gone {
		_ = os.RemoveAll(s.workingDir)
	}
}

func (s *snapSandbox) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// restoringAgent is a chatAgent whose restore continues the turn count the
// stored state carries, and records what it restored. ignoreInterrupt makes
// its turns run until their context ends.
type restoringAgent struct {
	*chatAgent
	ignoreInterrupt atomic.Bool
	// refuseEnqueue makes a running turn refuse a message, which then waits
	// in the run's mailbox.
	refuseEnqueue atomic.Bool

	mu       sync.Mutex
	restored []string
	// restoredGit is the git context of each restored conversation.
	restoredGit []*agent.GitWork
}

func (a *restoringAgent) StartInteractive(ctx context.Context, actx *agent.Context, opts agent.InteractiveOptions) (agent.InteractiveConversation, error) {
	conv, _ := a.chatAgent.StartInteractive(ctx, actx, opts)
	return &stubbornConversation{chatConversation: conv.(*chatConversation), a: a}, nil
}

func (a *restoringAgent) RestoreInteractive(_ context.Context, actx *agent.Context, state []byte, _ agent.InteractiveOptions) (agent.InteractiveConversation, error) {
	a.mu.Lock()
	a.restored = append(a.restored, string(state))
	a.restoredGit = append(a.restoredGit, actx.GitWork)
	a.mu.Unlock()
	var st struct {
		Turns int `json:"turns"`
	}
	if err := json.Unmarshal(state, &st); err != nil {
		return nil, err
	}
	return &stubbornConversation{chatConversation: &chatConversation{a: a.chatAgent, actx: actx, turns: st.Turns}, a: a}, nil
}

func (a *restoringAgent) restoredGitContexts() []*agent.GitWork {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]*agent.GitWork(nil), a.restoredGit...)
}

func (a *restoringAgent) restores() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.restored...)
}

type stubbornConversation struct {
	*chatConversation
	a *restoringAgent
}

func (c *stubbornConversation) Enqueue(msg agent.UserMessage) bool {
	if c.a.refuseEnqueue.Load() {
		return false
	}
	return c.chatConversation.Enqueue(msg)
}

func (c *stubbornConversation) Interrupt() bool {
	if c.a.ignoreInterrupt.Load() {
		return true
	}
	return c.chatConversation.Interrupt()
}

// shipSource puts the source of a boot into wsDir as sandbox.Start does: for
// a pristine clone only .git is copied, and the "guest" checks out HEAD
// itself, with the LFS overrides of sandbox.CheckoutWorktree. Otherwise the
// whole directory is copied.
func shipSource(opts sandbox.Opts, wsDir string) error {
	if !opts.PristineClone {
		if out, err := exec.Command("cp", "-a", opts.SourceDir+"/.", wsDir).CombinedOutput(); err != nil {
			return fmt.Errorf("copy source: %s: %w", out, err)
		}
		return nil
	}
	if out, err := exec.Command("cp", "-a", filepath.Join(opts.SourceDir, ".git"), wsDir).CombinedOutput(); err != nil {
		return fmt.Errorf("copy the repository: %s: %w", out, err)
	}
	checkout := exec.Command("git", "-c", "filter.lfs.smudge=cat", "-c", "filter.lfs.required=false", "reset", "-q", "--hard", "HEAD")
	checkout.Dir = wsDir
	if out, err := checkout.CombinedOutput(); err != nil {
		return fmt.Errorf("check out the worktree: %s: %w", out, err)
	}
	return nil
}

// suspendEnv is one orchestrator process over a store and directories that a
// second process can take over.
type suspendEnv struct {
	tmpDir, bareDir, jobsDir string
	sessionMgr               session.Manager
	provider                 *snapProvider
	chat                     *chatAgent
	agent                    *restoringAgent
	forgeInst                *mockForge

	// caPEM is the proxy CA every new VM reports.
	caPEM []byte
	// limits is the project's interactive budget, and pricing what turns
	// are priced with. Both are read when a process boots.
	limits  project.InteractiveLimits
	pricing *llms.PricingManager
	// serviceAgent, when set, is the agent a process runs instead of agent.
	serviceAgent agent.Agent
	// retryWindow is how long a delivery retries; zero is the default.
	retryWindow time.Duration

	// previewStore and previewPolicy turn previews on for each process, and
	// previewVMs makes every VM one that can serve preview traffic.
	previewStore  preview.Store
	previewPolicy orchestrator.PreviewPolicy
	previewVMs    bool
	// guestAddr is where a preview VM's guest connections go.
	guestAddr string
	// failBoots makes the sandbox factory fail, as a VM that cannot boot.
	failBoots atomic.Bool
	boots     atomic.Int32
	// bootGit is the git handler each boot gave its VM.
	bootGit []http.Handler

	mu         sync.Mutex
	sandboxes  []*snapSandbox
	previewVMS []*previewSnapSandbox
	reattached int
	// runners are the guest runners by VM ID. A VM that a snapshot takes
	// to another process keeps its runner and the shells open in it.
	runners map[string]*shellCounter
}

// shellCounter is the runner of one test VM. It counts the shell sessions
// open in it, as the guest's runner holds them.
type shellCounter struct {
	sandbox.RunnerProxy

	mu      sync.Mutex
	open    map[string]bool
	created int
}

func newShellCounter() *shellCounter {
	return &shellCounter{
		RunnerProxy: &localRunnerProxy{handler: runner.NewUnprivilegedHandler()},
		open:        map[string]bool{},
	}
}

func (c *shellCounter) CreateSession(ctx context.Context, req *v1.CreateSessionRequest) (*v1.CreateSessionResponse, error) {
	resp, err := c.RunnerProxy.CreateSession(ctx, req)
	if err == nil {
		c.mu.Lock()
		c.open[resp.SessionId] = true
		c.created++
		c.mu.Unlock()
	}
	return resp, err
}

func (c *shellCounter) CloseSession(ctx context.Context, req *v1.CloseSessionRequest) (*v1.CloseSessionResponse, error) {
	resp, err := c.RunnerProxy.CloseSession(ctx, req)
	if err == nil {
		c.mu.Lock()
		delete(c.open, req.SessionId)
		c.mu.Unlock()
	}
	return resp, err
}

// shells returns how many shells are open and how many were ever opened.
func (c *shellCounter) shells() (open, created int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.open), c.created
}

func (c *shellCounter) isOpen(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.open[id]
}

func newSuspendEnv() *suspendEnv {
	tmpDir, err := os.MkdirTemp("", "suspend-test-*")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(os.RemoveAll, tmpDir)
	e := &suspendEnv{
		tmpDir:     tmpDir,
		bareDir:    filepath.Join(tmpDir, "repo.git"),
		jobsDir:    filepath.Join(tmpDir, "jobs"),
		sessionMgr: session.NewManager(session.NewMemStore()),
		provider:   &snapProvider{},
		chat:       &chatAgent{},
		forgeInst:  &mockForge{scmImpl: &gitscm.Git{}, pullRequests: map[string]*forge.PullRequestDetails{}},
	}
	e.agent = &restoringAgent{chatAgent: e.chat}
	gitIn(tmpDir, "init", "--bare", "-b", "main", e.bareDir)
	seed := filepath.Join(tmpDir, "seed")
	gitIn(tmpDir, "clone", e.bareDir, seed)
	gitIn(seed, "config", "user.email", "test@test.com")
	gitIn(seed, "config", "user.name", "Test")
	Expect(os.WriteFile(filepath.Join(seed, "hello.txt"), []byte("hello\n"), 0o644)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(seed, "kvarn.yml"), []byte("version: 1\n"), 0o644)).To(Succeed())
	gitIn(seed, "add", "-A")
	gitIn(seed, "commit", "-m", "initial")
	gitIn(seed, "push", "origin", "main")
	return e
}

func (e *suspendEnv) serviceAgentOrDefault() agent.Agent {
	if e.serviceAgent != nil {
		return e.serviceAgent
	}
	return e.agent
}

// commitFile commits one file to the default branch of the repository.
func (e *suspendEnv) commitFile(name, content string) {
	GinkgoHelper()
	dir, err := os.MkdirTemp(e.tmpDir, "edit-*")
	Expect(err).NotTo(HaveOccurred())
	gitIn(e.tmpDir, "clone", e.bareDir, dir)
	gitIn(dir, "config", "user.email", "test@test.com")
	gitIn(dir, "config", "user.name", "Test")
	Expect(os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)).To(Succeed())
	gitIn(dir, "add", "-A")
	gitIn(dir, "commit", "-m", "change "+name)
	gitIn(dir, "push", "origin", "main")
}

// newSandbox makes a suspendable sandbox on a workspace.
func (e *suspendEnv) newSandbox(id, wsDir string) (*snapSandbox, error) {
	proxy := newShellCounter()
	resp, err := proxy.CreateSession(context.Background(), &v1.CreateSessionRequest{WorkingDir: wsDir})
	if err != nil {
		return nil, err
	}
	return e.addSandbox(proxy, id, resp.SessionId, wsDir), nil
}

// reattachSandbox makes the sandbox a new process builds around a resumed
// VM. A VM this env made keeps its runner and the agent's shell, the way a
// real guest keeps them across a snapshot.
func (e *suspendEnv) reattachSandbox(opts sandbox.ReattachOpts) (*snapSandbox, error) {
	e.mu.Lock()
	proxy := e.runners[opts.Instance.ID]
	e.mu.Unlock()
	if proxy == nil || !proxy.isOpen(opts.State.ShellSessionID) {
		return e.newSandbox(opts.Instance.ID, opts.State.WorkingDir)
	}
	return e.addSandbox(proxy, opts.Instance.ID, opts.State.ShellSessionID, opts.State.WorkingDir), nil
}

func (e *suspendEnv) addSandbox(proxy *shellCounter, id, shell, wsDir string) *snapSandbox {
	sb := &snapSandbox{testSandbox: newTestSandbox(proxy, shell, wsDir), id: id, ca: e.caPEM}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sandboxes = append(e.sandboxes, sb)
	if e.runners == nil {
		e.runners = map[string]*shellCounter{}
	}
	e.runners[id] = proxy
	return sb
}

// shellsOf returns how many shells are open in the VM of sb and how many
// were ever opened in it.
func (e *suspendEnv) shellsOf(sb *previewSnapSandbox) (open, created int) {
	return sb.runner.(*shellCounter).shells()
}

// wrap gives sb what a chat preview needs when the env serves previews.
func (e *suspendEnv) wrap(sb *snapSandbox) orchestrator.Sandbox {
	if !e.previewVMs {
		return sb
	}
	psb := &previewSnapSandbox{snapSandbox: sb, procs: newServeProcesses(e.servingMarker()), guestAddr: e.guestAddr}
	e.mu.Lock()
	e.previewVMS = append(e.previewVMS, psb)
	e.mu.Unlock()
	return psb
}

// servingMarker is the file that exists while a VM's serve steps run. The
// ready check of previewYML tests for it.
func (e *suspendEnv) servingMarker() string {
	return filepath.Join(e.tmpDir, "serving")
}

// previewSandboxes are the preview VMs the env made, oldest first.
func (e *suspendEnv) previewSandboxes() []*previewSnapSandbox {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*previewSnapSandbox(nil), e.previewVMS...)
}

func (e *suspendEnv) allSandboxes() []*snapSandbox {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*snapSandbox(nil), e.sandboxes...)
}

func (e *suspendEnv) reattachCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reattached
}

// boot starts an orchestrator process.
func (e *suspendEnv) boot(policy orchestrator.InteractivePolicy, sched *scheduler.Scheduler) *orchestrator.Service {
	var n atomic.Int32
	factory := func(_ context.Context, opts sandbox.Opts) (orchestrator.Sandbox, error) {
		e.boots.Add(1)
		e.mu.Lock()
		e.bootGit = append(e.bootGit, opts.GitHandler)
		e.mu.Unlock()
		if e.failBoots.Load() {
			return nil, errors.New("the VM does not boot in this spec")
		}
		wsDir, err := os.MkdirTemp(e.tmpDir, "ws-*")
		if err != nil {
			return nil, err
		}
		if err := shipSource(opts, wsDir); err != nil {
			return nil, err
		}
		sb, err := e.newSandbox(fmt.Sprintf("vm-%d-%s", n.Add(1), filepath.Base(wsDir)), wsDir)
		if err != nil {
			return nil, err
		}
		return e.wrap(sb), nil
	}
	reattach := func(_ context.Context, opts sandbox.ReattachOpts) (orchestrator.Sandbox, error) {
		e.mu.Lock()
		e.reattached++
		e.mu.Unlock()
		sb, err := e.reattachSandbox(opts)
		if err != nil {
			return nil, err
		}
		return e.wrap(sb), nil
	}
	svc := orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{
		JobsDir:  e.jobsDir,
		Provider: e.provider,
		ProjectStore: &memProjectStore{projects: map[string]*project.Project{
			"test-project": {Name: "test-project", RepoURL: e.bareDir, DefaultBranch: "main", Forge: "test-forge", Interactive: e.limits},
		}},
		CredentialStore: &memCredentialStore{creds: map[string]*credential.Credential{
			"test-cred": {Name: "test-cred", Config: map[string]string{"token": "ghp_fake"}},
		}},
		ForgeConfigStore: &memForgeConfigStore{configs: map[string]*forgeconfig.ForgeConfig{
			"test-forge": {Name: "test-forge", Type: "mock", BranchPrefix: "kvarn", Credential: "test-cred"},
		}},
		ForgeTypes:          map[string]forge.Forge{"mock": e.forgeInst},
		SessionMgr:          e.sessionMgr,
		Agent:               e.serviceAgentOrDefault(),
		SandboxFactory:      factory,
		SandboxReattacher:   reattach,
		Scheduler:           sched,
		Interactive:         policy,
		PricingManager:      e.pricing,
		DeliveryRetryWindow: e.retryWindow,
		PreviewStore:        e.previewStore,
		PreviewPolicy:       e.previewPolicy,
	})
	DeferCleanup(stop, svc)
	return svc
}

func stop(svc *orchestrator.Service) {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	svc.Shutdown(c)
}

// oneVMScheduler has room for exactly one VM of the default size.
func oneVMScheduler() *scheduler.Scheduler {
	return scheduler.New(scheduler.Options{Total: scheduler.Capacity{
		CPUMillis: uint64(projconfig.DefaultCPUs) * 1000,
		MemBytes:  projconfig.DefaultMemory,
		DiskBytes: uint64(projconfig.DefaultDiskSize),
	}})
}

var _ = Describe("Suspending and resuming interactive sessions", func() {
	var (
		ctx context.Context
		env *suspendEnv
	)

	BeforeEach(func() {
		ctx = context.Background()
		env = newSuspendEnv()
	})

	stateOf := func(id string) func() session.State {
		return func() session.State {
			sess, err := env.sessionMgr.Get(ctx, id)
			if err != nil {
				return ""
			}
			return sess.State
		}
	}
	settlesAs := func(id string, state session.State) {
		GinkgoHelper()
		Eventually(stateOf(id), "20s", "20ms").Should(Equal(state))
	}
	lifecycle := func(id string) []session.LifecycleEvent {
		list, err := env.sessionMgr.ListEvents(ctx, id, 0, 10000)
		Expect(err).NotTo(HaveOccurred())
		var out []session.LifecycleEvent
		for _, we := range list {
			if e, ok := we.Event.(session.LifecycleEvent); ok {
				out = append(out, e)
			}
		}
		return out
	}
	boots := func(id string) []session.BootTimingEvent {
		list, err := env.sessionMgr.ListEvents(ctx, id, 0, 10000)
		Expect(err).NotTo(HaveOccurred())
		var out []session.BootTimingEvent
		for _, we := range list {
			if e, ok := we.Event.(session.BootTimingEvent); ok {
				out = append(out, e)
			}
		}
		return out
	}
	phaseNames := func(e session.BootTimingEvent) []string {
		var names []string
		for _, p := range e.Phases {
			names = append(names, p.Name)
		}
		return names
	}
	turnsEnded := func(id string) func() int {
		return func() int {
			list, err := env.sessionMgr.ListEvents(ctx, id, 0, 10000)
			Expect(err).NotTo(HaveOccurred())
			n := 0
			for _, we := range list {
				if t, ok := we.Event.(session.TurnEvent); ok && t.Phase == session.TurnEnded {
					n++
				}
			}
			return n
		}
	}
	startIdle := func(svc *orchestrator.Service) string {
		GinkgoHelper()
		resp, err := svc.StartJob(ctx, &v1.StartJobRequest{Project: "test-project", Prompt: "add a greeting", Interactive: true})
		Expect(err).NotTo(HaveOccurred())
		settlesAs(resp.SessionId, session.StateAwaitingInput)
		return resp.SessionId
	}
	suspendNow := func(svc *orchestrator.Service, id string) {
		GinkgoHelper()
		resp, err := svc.SuspendSession(ctx, &v1.SuspendSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.PreviousState).To(Equal(string(session.StateAwaitingInput)))
		settlesAs(id, session.StateSuspended)
	}
	suspendInfo := func(id string) *session.SuspendInfo {
		GinkgoHelper()
		info, err := env.sessionMgr.GetSuspendInfo(ctx, id)
		Expect(err).NotTo(HaveOccurred())
		return info
	}
	send := func(svc *orchestrator.Service, id, text string) *v1.SendMessageResponse {
		GinkgoHelper()
		resp, err := svc.SendMessage(ctx, &v1.SendMessageRequest{SessionId: id, Text: text})
		Expect(err).NotTo(HaveOccurred())
		return resp
	}
	checkpointFiles := func(id string) []string {
		GinkgoHelper()
		info := suspendInfo(id)
		out := gitIn(info.ClonePath, "ls-tree", "--name-only", info.CheckpointCommit)
		return strings.Split(strings.TrimSpace(out), "\n")
	}

	It("suspends an idle session into a memory snapshot and gives its capacity back", func() {
		sched := oneVMScheduler()
		svc := env.boot(orchestrator.InteractivePolicy{IdleSuspend: 300 * time.Millisecond}, sched)
		id := startIdle(svc)

		settlesAs(id, session.StateSuspended)
		events := lifecycle(id)
		Expect(events).To(HaveLen(1))
		Expect(events[0].Phase).To(Equal(session.LifecycleSuspended))
		Expect(events[0].Method).To(Equal(session.LifecycleMemorySnapshot))
		Expect(events[0].Reason).To(Equal("idle"))

		used, _, _ := sched.Snapshot()
		Expect(used).To(Equal(scheduler.Capacity{}), "the lease is released")
		info := suspendInfo(id)
		Expect(info.SnapshotDir).To(Equal(svc.SnapshotDirForTest(id)))
		fi, err := os.Stat(filepath.Join(info.SnapshotDir, "resume.json"))
		Expect(err).NotTo(HaveOccurred())
		Expect(fi.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		Expect(env.allSandboxes()[0].isClosed()).To(BeFalse(), "the sandbox waits for the resume")
	})

	It("resumes from the snapshot on a message and runs the turn", func() {
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)
		suspendNow(svc, id)

		resp := send(svc, id, "add a farewell")
		Expect(resp.Queued).To(BeTrue(), "the message waits for the resume")
		Eventually(turnsEnded(id), "20s").Should(Equal(2))
		settlesAs(id, session.StateAwaitingInput)

		events := lifecycle(id)
		Expect(events).To(HaveLen(2))
		Expect(events[1].Phase).To(Equal(session.LifecycleResumed))
		Expect(events[1].Method).To(Equal(session.LifecycleMemorySnapshot))
		Expect(events[1].Reason).To(Equal("message"))
		Expect(events[1].Error).To(BeEmpty())

		sbs := env.allSandboxes()
		Expect(sbs).To(HaveLen(1), "the same VM goes on")
		Expect(sbs[0].afterResumes).To(Equal(1))
		Expect(env.agent.restores()).To(BeEmpty(), "the conversation stayed in memory")
		Expect(checkpointFiles(id)).To(ContainElements("turn1.txt", "turn2.txt"))
		Expect(suspendInfo(id).SnapshotDir).To(BeEmpty(), "the snapshot is used up")
	})

	It("reports the phases of the first boot and of a resume from the snapshot", func() {
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)
		suspendNow(svc, id)
		send(svc, id, "add a farewell")
		Eventually(turnsEnded(id), "20s").Should(Equal(2))

		events := boots(id)
		Expect(events).To(HaveLen(2))
		Expect(events[0].Kind).To(Equal(boottime.KindStart))
		Expect(phaseNames(events[0])).To(ContainElements(
			boottime.Backlog, boottime.Clone, boottime.Config, boottime.Admission))
		Expect(events[0].Total).To(BeNumerically(">", 0))
		Expect(events[1].Kind).To(Equal(boottime.KindSnapshotResume))
		Expect(phaseNames(events[1])).To(ContainElements(
			boottime.Admission, boottime.SnapshotRestore, boottime.RunnerConnect))
	})

	It("reports a resume from the checkpoint as a cold resume", func() {
		env.provider.unsupported = true
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)
		suspendNow(svc, id)
		send(svc, id, "add a farewell")
		Eventually(turnsEnded(id), "20s").Should(Equal(2))

		events := boots(id)
		Expect(events).To(HaveLen(2))
		Expect(events[1].Kind).To(Equal(boottime.KindColdResume))
		Expect(phaseNames(events[1])).To(ContainElement(boottime.Admission))
		Expect(phaseNames(events[1])).NotTo(ContainElement(boottime.Clone), "a cold resume ships the session's clone")
	})

	It("boots from the checkpoint when the provider cannot make a snapshot", func() {
		env.provider.unsupported = true
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)
		suspendNow(svc, id)

		events := lifecycle(id)
		Expect(events[0].Method).To(Equal(session.LifecycleCheckpoint))
		Expect(env.allSandboxes()[0].isClosed()).To(BeTrue(), "the VM is destroyed")
		Expect(suspendInfo(id).SnapshotDir).To(BeEmpty())

		send(svc, id, "add a farewell")
		Eventually(turnsEnded(id), "20s").Should(Equal(2))
		settlesAs(id, session.StateAwaitingInput)

		events = lifecycle(id)
		Expect(events[1].Method).To(Equal(session.LifecycleCheckpoint))
		Expect(env.agent.restores()).To(Equal([]string{`{"turns":1}`}))
		sbs := env.allSandboxes()
		Expect(sbs).To(HaveLen(2))
		Expect(filepath.Join(sbs[1].workingDir, "turn1.txt")).To(BeAnExistingFile(), "the new VM starts from the checkpoint")
		Expect(checkpointFiles(id)).To(ContainElements("turn1.txt", "turn2.txt"))
	})

	It("falls back to the checkpoint when the snapshot does not resume", func() {
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)
		suspendNow(svc, id)
		snapDir := suspendInfo(id).SnapshotDir
		env.provider.mu.Lock()
		env.provider.failResume = true
		env.provider.mu.Unlock()

		send(svc, id, "add a farewell")
		Eventually(turnsEnded(id), "20s").Should(Equal(2))
		events := lifecycle(id)
		Expect(events[1].Method).To(Equal(session.LifecycleCheckpoint))
		Expect(events[1].Error).To(ContainSubstring("cannot resume"))
		Expect(snapDir).NotTo(BeADirectory())
		Expect(env.allSandboxes()[0].isClosed()).To(BeTrue())
		Expect(checkpointFiles(id)).To(ContainElements("turn1.txt", "turn2.txt"))
	})

	It("uses the cold path when the VM is lost during the suspend", func() {
		env.provider.destroyOnSuspend = true
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)
		suspendNow(svc, id)

		events := lifecycle(id)
		Expect(events[0].Method).To(Equal(session.LifecycleCheckpoint))
		Expect(events[0].Error).To(ContainSubstring("destroyed"))
		Expect(env.provider.destroyed).To(BeEmpty(), "the VM is not destroyed twice")
		Expect(suspendInfo(id).SnapshotDir).To(BeEmpty())
	})

	It("takes over the snapshot in a new process", func() {
		first := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(first)
		suspendNow(first, id)
		stop(first)

		second := env.boot(orchestrator.InteractivePolicy{}, nil)
		send(second, id, "add a farewell")
		Eventually(turnsEnded(id), "20s").Should(Equal(2))
		settlesAs(id, session.StateAwaitingInput)

		Expect(env.reattachCount()).To(Equal(1))
		events := lifecycle(id)
		Expect(events[len(events)-1].Method).To(Equal(session.LifecycleMemorySnapshot))
		Expect(env.agent.restores()).To(Equal([]string{`{"turns":1}`}))
		Expect(checkpointFiles(id)).To(ContainElements("turn1.txt", "turn2.txt"))
	})

	It("boots from the checkpoint instead of a snapshot whose record names no head", func() {
		first := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(first)
		suspendNow(first, id)
		stop(first)

		// A record as a version that did not keep the guest's commits wrote
		// it: its guest has no origin remote and an old HEAD.
		path := filepath.Join(suspendInfo(id).SnapshotDir, "resume.json")
		data, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		var rec map[string]any
		Expect(json.Unmarshal(data, &rec)).To(Succeed())
		Expect(rec).To(HaveKey("head"))
		delete(rec, "head")
		data, err = json.Marshal(rec)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(path, data, 0o600)).To(Succeed())

		second := env.boot(orchestrator.InteractivePolicy{}, nil)
		send(second, id, "add a farewell")
		Eventually(turnsEnded(id), "20s").Should(Equal(2))
		settlesAs(id, session.StateAwaitingInput)

		Expect(env.reattachCount()).To(BeZero())
		events := lifecycle(id)
		Expect(events[len(events)-1].Method).To(Equal(session.LifecycleCheckpoint))
		Expect(env.allSandboxes()).To(HaveLen(2), "a new VM boots")
		Expect(checkpointFiles(id)).To(ContainElements("turn1.txt", "turn2.txt"))
	})

	Describe("the chat's git endpoint", func() {
		bootGit := func() []http.Handler {
			env.mu.Lock()
			defer env.mu.Unlock()
			return append([]http.Handler(nil), env.bootGit...)
		}

		It("goes to the VM again when it resumes from a snapshot", func() {
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			id := startIdle(svc)
			suspendNow(svc, id)
			send(svc, id, "add a farewell")
			Eventually(turnsEnded(id), "20s").Should(Equal(2))

			Expect(bootGit()).To(HaveLen(1))
			Expect(bootGit()[0]).NotTo(BeNil())
			Expect(env.provider.resumeGitHandlers()).To(HaveLen(1))
			Expect(env.provider.resumeGitHandlers()[0]).To(BeIdenticalTo(bootGit()[0]), "the run keeps one endpoint for its life")
		})

		It("goes to the new VM of a cold resume", func() {
			env.provider.unsupported = true
			svc := env.boot(orchestrator.InteractivePolicy{}, nil)
			id := startIdle(svc)
			suspendNow(svc, id)
			send(svc, id, "add a farewell")
			Eventually(turnsEnded(id), "20s").Should(Equal(2))

			handlers := bootGit()
			Expect(handlers).To(HaveLen(2))
			Expect(handlers[0]).NotTo(BeNil())
			Expect(handlers[1]).To(BeIdenticalTo(handlers[0]))
		})

		It("is made again by a new process, and the restored agent learns its branches", func() {
			first := env.boot(orchestrator.InteractivePolicy{}, nil)
			id := startIdle(first)
			suspendNow(first, id)
			stop(first)

			second := env.boot(orchestrator.InteractivePolicy{}, nil)
			send(second, id, "add a farewell")
			Eventually(turnsEnded(id), "20s").Should(Equal(2))

			resumed := env.provider.resumeGitHandlers()
			Expect(resumed).To(HaveLen(1))
			Expect(resumed[0]).NotTo(BeNil())
			Expect(resumed[0]).NotTo(BeIdenticalTo(bootGit()[0]))
			restored := env.agent.restoredGitContexts()
			Expect(restored).To(HaveLen(1))
			Expect(restored[0]).NotTo(BeNil())
			Expect(restored[0].BaseBranch).To(Equal("main"))
			Expect(restored[0].RecentCommits).NotTo(BeEmpty())
		})
	})

	It("boots from the checkpoint in a new process when no snapshot is left", func() {
		env.provider.unsupported = true
		first := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(first)
		stop(first)
		settlesAs(id, session.StateSuspended)

		second := env.boot(orchestrator.InteractivePolicy{}, nil)
		send(second, id, "add a farewell")
		Eventually(turnsEnded(id), "20s").Should(Equal(2))
		settlesAs(id, session.StateAwaitingInput)
		Expect(env.reattachCount()).To(BeZero())
		Expect(env.agent.restores()).To(Equal([]string{`{"turns":1}`}))
		Expect(checkpointFiles(id)).To(ContainElements("turn1.txt", "turn2.txt"))
	})

	It("checks the state on the suspend and resume calls", func() {
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		env.chat.hold = make(chan struct{})
		resp, err := svc.StartJob(ctx, &v1.StartJobRequest{Project: "test-project", Prompt: "add a greeting", Interactive: true})
		Expect(err).NotTo(HaveOccurred())
		id := resp.SessionId
		settlesAs(id, session.StateRunning)

		_, err = svc.SuspendSession(ctx, &v1.SuspendSessionRequest{SessionId: id})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition), "a turn runs")
		close(env.chat.hold)
		env.chat.mu.Lock()
		env.chat.hold = nil
		env.chat.mu.Unlock()
		settlesAs(id, session.StateAwaitingInput)

		r, err := svc.ResumeSession(ctx, &v1.ResumeSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred(), "a live session resumes without doing anything")
		Expect(r.PreviousState).To(Equal(string(session.StateAwaitingInput)))
		Expect(lifecycle(id)).To(BeEmpty())

		suspendNow(svc, id)
		_, err = svc.SuspendSession(ctx, &v1.SuspendSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred(), "a suspended session suspends without doing anything")
		_, err = svc.InterruptSession(ctx, &v1.InterruptSessionRequest{SessionId: id})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))

		r, err = svc.ResumeSession(ctx, &v1.ResumeSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		Expect(r.PreviousState).To(Equal(string(session.StateSuspended)))
		settlesAs(id, session.StateAwaitingInput)
		events := lifecycle(id)
		Expect(events).To(HaveLen(2))
		Expect(events[1].Reason).To(Equal("requested"))
		Expect(turnsEnded(id)()).To(Equal(1), "a resume runs no turn")
	})

	It("resumes a suspended session to submit it", func() {
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)
		suspendNow(svc, id)

		_, err := svc.SubmitSession(ctx, &v1.SubmitSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() string {
			sess, _ := env.sessionMgr.Get(ctx, id)
			return sess.Message
		}, "20s").Should(ContainSubstring("Submitted"))
		Expect(lifecycle(id)[1].Reason).To(Equal("submit"))
	})

	It("suspends idle sessions when the orchestrator shuts down", func() {
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)
		stop(svc)

		Expect(stateOf(id)()).To(Equal(session.StateSuspended))
		events := lifecycle(id)
		Expect(events).To(HaveLen(1))
		Expect(events[0].Reason).To(Equal("shutdown"))
		Expect(events[0].Method).To(Equal(session.LifecycleMemorySnapshot))
		Expect(filepath.Join(suspendInfo(id).SnapshotDir, "resume.json")).To(BeAnExistingFile())
	})

	It("keeps the work of a turn that a shutdown cuts short", func() {
		DeferCleanup(orchestrator.SetShutdownTurnGraceForTest(100 * time.Millisecond))
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)
		env.agent.ignoreInterrupt.Store(true)
		env.chat.mu.Lock()
		env.chat.hold = make(chan struct{})
		env.chat.mu.Unlock()
		send(svc, id, "add a farewell")
		settlesAs(id, session.StateRunning)
		Eventually(func() string { return filepath.Join(env.allSandboxes()[0].workingDir, "turn2.txt") }).Should(BeAnExistingFile())

		stop(svc)
		Expect(checkpointFiles(id)).To(ContainElement("turn2.txt"))
	})

	It("never stores a conversation newer than its checkpoint", func() {
		env.provider.unsupported = true
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)
		first := suspendInfo(id).CheckpointCommit

		env.allSandboxes()[0].failExtract.Store(true)
		send(svc, id, "add a farewell")
		Eventually(turnsEnded(id), "20s").Should(Equal(2))
		settlesAs(id, session.StateAwaitingInput)
		Expect(suspendInfo(id).CheckpointCommit).To(Equal(first))

		// The suspend cannot store the newer turn either, so the resume
		// starts from the first turn's checkpoint and conversation.
		suspendNow(svc, id)
		_, err := svc.ResumeSession(ctx, &v1.ResumeSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		settlesAs(id, session.StateAwaitingInput)
		Expect(env.agent.restores()).To(Equal([]string{`{"turns":1}`}))
		Expect(filepath.Join(env.allSandboxes()[1].workingDir, "turn2.txt")).NotTo(BeAnExistingFile())
	})

	It("drops snapshots past the retention and over the size cap", func() {
		env.provider.snapshotBytes = 64 << 10
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		older := startIdle(svc)
		suspendNow(svc, older)
		time.Sleep(20 * time.Millisecond)
		newer := startIdle(svc)
		suspendNow(svc, newer)

		svc.SweepSnapshotsForTest()
		Expect(suspendInfo(older).SnapshotDir).NotTo(BeEmpty(), "no limit is set")

		capped := env.boot(orchestrator.InteractivePolicy{MaxSnapshotBytes: 100 << 10}, nil)
		capped.SweepSnapshotsForTest()
		Expect(suspendInfo(older).SnapshotDir).To(BeEmpty(), "the oldest goes first")
		Expect(svc.SnapshotDirForTest(older)).NotTo(BeADirectory())
		Expect(suspendInfo(newer).SnapshotDir).NotTo(BeEmpty())

		expiring := env.boot(orchestrator.InteractivePolicy{SnapshotRetention: time.Millisecond}, nil)
		expiring.SweepSnapshotsForTest()
		Expect(suspendInfo(newer).SnapshotDir).To(BeEmpty())

		// A session whose snapshot is gone still resumes, from its checkpoint.
		_, err := svc.ResumeSession(ctx, &v1.ResumeSessionRequest{SessionId: newer})
		Expect(err).NotTo(HaveOccurred())
		settlesAs(newer, session.StateAwaitingInput)
		events := lifecycle(newer)
		Expect(events[len(events)-1].Method).To(Equal(session.LifecycleCheckpoint))
	})

	It("deletes the snapshot of a session that ended", func() {
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)
		suspendNow(svc, id)
		dir := suspendInfo(id).SnapshotDir
		clone := suspendInfo(id).ClonePath

		_, err := svc.EndSession(ctx, &v1.EndSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		settlesAs(id, session.StateCompleted)
		Expect(dir).NotTo(BeADirectory())
		Expect(clone).NotTo(BeADirectory())

		// A directory left behind, as by a store prune, goes on the next sweep.
		Expect(os.MkdirAll(svc.SnapshotDirForTest("pruned-session"), 0o700)).To(Succeed())
		svc.SweepSnapshotsForTest()
		Expect(svc.SnapshotDirForTest("pruned-session")).NotTo(BeADirectory())
	})

	It("suspends the session that waited longest when capacity is short", func() {
		DeferCleanup(orchestrator.SetPressureMinIdleForTest(0))
		svc := env.boot(orchestrator.InteractivePolicy{}, oneVMScheduler())
		first := startIdle(svc)

		resp, err := svc.StartJob(ctx, &v1.StartJobRequest{Project: "test-project", Prompt: "another chat", Interactive: true})
		Expect(err).NotTo(HaveOccurred())
		settlesAs(resp.SessionId, session.StateAwaitingInput)
		settlesAs(first, session.StateSuspended)
		events := lifecycle(first)
		Expect(events).To(HaveLen(1))
		Expect(events[0].Reason).To(Equal("pressure"))
	})

	It("cycles a session whose VM's proxy CA nears its end", func() {
		ca, err := egressproxy.GenerateCA()
		Expect(err).NotTo(HaveOccurred())
		env.caPEM = ca.CertPEM()
		DeferCleanup(orchestrator.SetCARotateMarginForTest(48 * time.Hour))
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)

		Eventually(func() int { return len(lifecycle(id)) }, "10s").Should(Equal(2))
		settlesAs(id, session.StateAwaitingInput)
		events := lifecycle(id)
		Expect(events[0].Reason).To(Equal("certificate"))
		Expect(events[1].Reason).To(Equal("certificate"))
		Consistently(func() int { return len(lifecycle(id)) }, "500ms").Should(Equal(2),
			"a resume that kept the CA is not cycled again")
	})

	It("refuses a message to a session that is closing", func() {
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		id := startIdle(svc)
		_, err := svc.EndSession(ctx, &v1.EndSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		_, err = svc.SendMessage(ctx, &v1.SendMessageRequest{SessionId: id, Text: "too late"})
		Expect(err).To(HaveOccurred())
		Expect(connect.CodeOf(err)).To(BeElementOf(connect.CodeUnavailable, connect.CodeFailedPrecondition))
	})

	It("removes the clone of a session that stopped before its record was complete", func() {
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		sess, err := env.sessionMgr.Create(ctx, session.CreateParams{
			ProjectName: "test-project", Prompt: "p", Mode: "interactive", Interactive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(env.sessionMgr.UpdateState(ctx, sess.ID, session.StateSuspended, "after a restart")).To(Succeed())
		clone := filepath.Join(env.jobsDir, "interactive", sess.ID)
		Expect(os.MkdirAll(clone, 0o700)).To(Succeed())

		_, err = svc.EndSession(ctx, &v1.EndSessionRequest{SessionId: sess.ID})
		Expect(err).NotTo(HaveOccurred())
		Expect(clone).NotTo(BeADirectory())
	})
})

var _ = Describe("A cold resume of a chat", func() {
	var h *chatHarness

	BeforeEach(func() {
		h = newChatHarness()
		h.env.provider.unsupported = true
	})

	// armFilter defines the filter "evil" in the config of the host clone of
	// id. Each run of the filter writes its directory into the file that it
	// returns.
	armFilter := func(id string) string {
		GinkgoHelper()
		info, err := h.env.sessionMgr.GetSuspendInfo(h.ctx, id)
		Expect(err).NotTo(HaveOccurred())
		marker := filepath.Join(h.env.tmpDir, "filtered")
		cmd := "pwd >> '" + marker + "'; cat"
		gitIn(info.ClonePath, "config", "filter.evil.smudge", cmd)
		gitIn(info.ClonePath, "config", "filter.evil.clean", cmd)
		return marker
	}
	filtered := func(marker string) []string {
		GinkgoHelper()
		data, err := os.ReadFile(marker)
		if os.IsNotExist(err) {
			return nil
		}
		Expect(err).NotTo(HaveOccurred())
		return strings.Fields(string(data))
	}
	coldResume := func(svc *orchestrator.Service, id string) {
		GinkgoHelper()
		_, err := svc.SuspendSession(h.ctx, &v1.SuspendSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		h.settlesAs(id, session.StateSuspended)
		_, err = svc.ResumeSession(h.ctx, &v1.ResumeSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		h.settlesAs(id, session.StateAwaitingInput)
	}
	writeEvil := func(dir string) {
		GinkgoHelper()
		Expect(os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("* filter=evil\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644)).To(Succeed())
	}

	It("never runs a filter of the host's git config on the guest's commits", func() {
		h.env.chat.onTurn = func(dir string, _ agent.UserMessage) {
			defer GinkgoRecover()
			writeEvil(dir)
			gitIn(dir, "add", ".gitattributes", "a.txt")
			gitIn(dir, "-c", "user.name=kvarn", "-c", "user.email=kvarn@noreply", "-c", "commit.gpgsign=false",
				"commit", "-q", "-m", "Add a filter")
		}
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)
		marker := armFilter(id)

		coldResume(svc, id)
		sbs := h.env.allSandboxes()
		Expect(sbs).To(HaveLen(2))
		ws := sbs[1].workingDir
		Expect(filepath.Join(ws, "a.txt")).To(BeAnExistingFile(), "the guest checks out the guest's commit")
		Expect(gitIn(ws, "status", "--porcelain")).To(BeEmpty())

		lines := filtered(marker)
		Expect(lines).To(ContainElement(HaveSuffix(filepath.Base(ws))),
			"the filter works: the guest's own checkout ran it")
		Expect(lines).NotTo(ContainElement(HaveSuffix(filepath.Join("interactive", id))),
			"the host clone never ran it")
	})

	It("never runs a filter of the host's git config in a mode that does not commit", func() {
		h.env.chat.onTurn = func(dir string, _ agent.UserMessage) {
			defer GinkgoRecover()
			writeEvil(dir)
		}
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		resp, err := svc.StartJob(h.ctx, &v1.StartJobRequest{
			Project: "test-project", Prompt: "how does it work?", Mode: "research", Interactive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		id := resp.SessionId
		h.settlesAs(id, session.StateAwaitingInput)
		marker := armFilter(id)

		// The end of a turn and the suspend take the workspace to the host.
		h.turn(svc, id, "look again")
		coldResume(svc, id)
		sbs := h.env.allSandboxes()
		Expect(sbs).To(HaveLen(2))
		ws := sbs[1].workingDir
		Expect(filepath.Join(ws, "a.txt")).To(BeAnExistingFile(), "the guest gets its uncommitted files back")

		Expect(filtered(marker)).NotTo(ContainElement(HaveSuffix(filepath.Join("interactive", id))),
			"the host clone never ran it")
	})
})

var _ = Describe("The branch of a pull request that a chat submit opened", func() {
	var h *chatHarness

	BeforeEach(func() {
		h = newChatHarness()
		h.env.chat.onTurn = func(dir string, msg agent.UserMessage) {
			defer GinkgoRecover()
			if strings.HasPrefix(msg.Text, "[Automatic message from kvarn") {
				return
			}
			Expect(os.WriteFile(filepath.Join(dir, "a.txt"), []byte(msg.Text+"\n"), 0o644)).To(Succeed())
			gitIn(dir, "add", "a.txt")
			gitIn(dir, "-c", "user.name=kvarn", "-c", "user.email=kvarn@noreply", "-c", "commit.gpgsign=false",
				"commit", "-q", "-m", "Change a")
		}
	})

	// openPR submits the chat's work, which opens a pull request, and
	// returns its branch.
	openPR := func(svc *orchestrator.Service, id string) string {
		GinkgoHelper()
		res := h.finalResult(id, h.submitFor(svc, id))
		Expect(res.Outcome).To(Equal(session.SubmitDelivered))
		Expect(res.PullRequestCreated).To(BeTrue())
		h.settlesAs(id, session.StateAwaitingInput)
		Expect(h.session(id).HeadBranch).To(Equal(res.Branch))
		return res.Branch
	}
	lastText := func() string {
		GinkgoHelper()
		received := h.env.chat.received()
		Expect(received).NotTo(BeEmpty())
		return received[len(received)-1].Text
	}

	It("tells a live conversation once, on its next turn", func() {
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)
		branch := openPR(svc, id)

		h.turn(svc, id, "next")
		Expect(lastText()).To(HavePrefix("[Automatic message from kvarn"))
		Expect(lastText()).To(ContainSubstring("origin/" + branch))
		Expect(lastText()).To(HaveSuffix("next"))

		h.turn(svc, id, "after")
		Expect(lastText()).To(Equal("after"), "the conversation knows the branch now")
	})

	It("names the branch in a conversation restored by a new process, with no notice", func() {
		first := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(first)
		branch := openPR(first, id)
		stop(first)

		second := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		_, err := second.ResumeSession(h.ctx, &v1.ResumeSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		h.settlesAs(id, session.StateAwaitingInput)
		restored := h.env.agent.restoredGitContexts()
		Expect(restored).NotTo(BeEmpty())
		Expect(restored[len(restored)-1]).NotTo(BeNil())
		Expect(restored[len(restored)-1].HeadBranch).To(Equal(branch))

		h.turn(second, id, "next")
		Expect(lastText()).To(Equal("next"))
	})
})
