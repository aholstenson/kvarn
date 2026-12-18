package orchestrator_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	stderrors "errors"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/config/credential"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/config/secret"
	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/orchestrator/scheduler"
	projconfig "github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/runner"
	"github.com/aholstenson/kvarn/internal/sandbox"
	"github.com/aholstenson/kvarn/internal/scm"
	"github.com/aholstenson/kvarn/internal/session"
	"github.com/aholstenson/kvarn/internal/vm"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// gitIn runs a git command in dir and fails the spec if it does not succeed.
func gitIn(dir string, args ...string) string {
	GinkgoHelper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// memCredentialStore is an in-memory credential.Store for tests.
type memCredentialStore struct {
	creds map[string]*credential.Credential
}

func (s *memCredentialStore) Get(_ context.Context, name string) (*credential.Credential, error) {
	c, ok := s.creds[name]
	if !ok {
		return nil, fmt.Errorf("credential %q not found", name)
	}
	return c, nil
}

func (s *memCredentialStore) List(_ context.Context) ([]*credential.Credential, error) {
	var out []*credential.Credential
	for _, c := range s.creds {
		out = append(out, c)
	}
	return out, nil
}

func (s *memCredentialStore) Put(_ context.Context, c *credential.Credential) error {
	s.creds[c.Name] = c
	return nil
}

func (s *memCredentialStore) Delete(_ context.Context, name string) error {
	delete(s.creds, name)
	return nil
}

// scriptedAgent emits a fixed sequence of progress events, writes a file to
// the working directory so there are changes to submit, and returns a fixed
// summary.
type scriptedAgent struct {
	title       string
	description string
	fileName    string
	fileBody    string
}

func (a *scriptedAgent) Start(_ context.Context, agentCtx *agent.Context) (agent.Conversation, error) {
	return &scriptedConversation{a: a, agentCtx: agentCtx}, nil
}

type scriptedConversation struct {
	a        *scriptedAgent
	agentCtx *agent.Context
}

func (c *scriptedConversation) Run(_ context.Context, _ string) (string, error) {
	if c.a.fileName != "" {
		path := filepath.Join(c.agentCtx.WorkingDir, c.a.fileName)
		if err := os.WriteFile(path, []byte(c.a.fileBody), 0644); err != nil {
			return "", err
		}
	}
	if c.agentCtx.OnProgress != nil {
		c.agentCtx.OnProgress(agent.ProgressTextMessage{Text: "Planning the change."})
		c.agentCtx.OnProgress(agent.ProgressToolUse{ToolID: "WriteFile", ArgumentsJSON: `{"path":"` + c.a.fileName + `"}`})
		c.agentCtx.OnProgress(agent.ProgressToolResult{ToolID: "WriteFile", Result: "ok"})
		c.agentCtx.OnProgress(agent.ProgressToolUse{ToolID: "Bash", ArgumentsJSON: `{"cmd":"go test"}`})
		c.agentCtx.OnProgress(agent.ProgressToolResult{ToolID: "Bash", Result: "test failure: thing broke", IsError: true})
	}
	return "", nil
}

func (c *scriptedConversation) Summarize(_ context.Context) (*agent.Result, error) {
	return &agent.Result{
		Title:       c.a.title,
		Description: c.a.description,
	}, nil
}

func (c *scriptedConversation) Close() error { return nil }

// localRunnerProxy implements sandbox.RunnerProxy by delegating to a local
// runner.Handler, avoiding the need for a real VM or bridge connection.
type localRunnerProxy struct {
	handler *runner.Handler
}

func (p *localRunnerProxy) Exec(ctx context.Context, req *v1.ExecRequest) (*v1.ExecResponse, error) {
	resp, err := p.handler.Exec(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (p *localRunnerProxy) CreateSession(ctx context.Context, req *v1.CreateSessionRequest) (*v1.CreateSessionResponse, error) {
	resp, err := p.handler.CreateSession(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (p *localRunnerProxy) SessionExec(ctx context.Context, req *v1.SessionExecRequest, onOutput sandbox.OutputCallback) (*v1.SessionExecResponse, error) {
	var runnerCb runner.OutputCallback
	if onOutput != nil {
		runnerCb = runner.OutputCallback(onOutput)
	}
	resp, err := p.handler.SessionExecWithOutput(ctx, req, runnerCb)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (p *localRunnerProxy) CloseSession(ctx context.Context, req *v1.CloseSessionRequest) (*v1.CloseSessionResponse, error) {
	resp, err := p.handler.CloseSession(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (p *localRunnerProxy) UploadFiles(ctx context.Context, req *v1.UploadFilesRequest) (*v1.UploadFilesResponse, error) {
	resp, err := p.handler.UploadFiles(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (p *localRunnerProxy) ReadFile(ctx context.Context, req *v1.ReadFileRequest) (*v1.ReadFileResponse, error) {
	resp, err := p.handler.ReadFile(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (p *localRunnerProxy) EditFile(ctx context.Context, req *v1.EditFileRequest) (*v1.EditFileResponse, error) {
	resp, err := p.handler.EditFile(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (p *localRunnerProxy) WriteFile(ctx context.Context, req *v1.WriteFileRequest) (*v1.WriteFileResponse, error) {
	resp, err := p.handler.WriteFile(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (p *localRunnerProxy) StreamToGuest(_ context.Context, _ string, _ io.Reader, _ int64) error {
	return stderrors.ErrUnsupported
}

func (p *localRunnerProxy) StreamFromGuest(_ context.Context, srcPath string, dest io.Writer) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(dest, f)
	return err
}

// testSandbox implements orchestrator.Sandbox without a real VM.
type testSandbox struct {
	runner         sandbox.RunnerProxy
	shellSessionID string
	workingDir     string
	baseCommit     string
	// gitURL is where the guest of the sandbox reaches a chat's git
	// endpoint. Empty gives the guest no origin: the commands of a test
	// sandbox run on the host, where the gateway of a VM does not exist.
	gitURL string
}

// GitRemoteURL tells the orchestrator where the guest reaches the chat's git
// endpoint.
func (m *testSandbox) GitRemoteURL() string { return m.gitURL }

// newTestSandbox pins the workspace's base commit the way sandbox.Start does,
// so specs measure change against the commit the workspace started at rather
// than against whatever HEAD the run leaves behind.
func newTestSandbox(runner sandbox.RunnerProxy, shellSessionID string, workingDir string) *testSandbox {
	return &testSandbox{
		runner:         runner,
		shellSessionID: shellSessionID,
		workingDir:     workingDir,
		baseCommit:     sandbox.ResolveBaseCommit(context.Background(), runner, workingDir),
	}
}

func (m *testSandbox) GetRunner() sandbox.RunnerProxy    { return m.runner }
func (m *testSandbox) GetShellSessionID() string         { return m.shellSessionID }
func (m *testSandbox) GetWorkingDir() string             { return m.workingDir }
func (m *testSandbox) SaveCache(_ context.Context) error { return nil }
func (m *testSandbox) Close() {
	_ = os.RemoveAll(m.workingDir)
	_ = os.RemoveAll(testScratchDir(m.workingDir))
}

func (m *testSandbox) RunSetup(ctx context.Context, cfg *projconfig.Config, onDone sandbox.OnStepDone, onOutput sandbox.OnOutput) (*sandbox.SetupResult, error) {
	if cfg == nil {
		return &sandbox.SetupResult{}, nil
	}
	return sandbox.RunSetup(ctx, m.runner, cfg, m.shellSessionID, onDone, onOutput)
}

func (m *testSandbox) RunValidation(ctx context.Context, cfg *projconfig.Config, changedFiles []string, judge sandbox.PromptJudge, onDone sandbox.OnStepDone, onOutput sandbox.OnOutput) (*sandbox.ValidationResult, error) {
	if cfg == nil {
		return &sandbox.ValidationResult{RequiredPassed: true}, nil
	}
	return sandbox.RunValidation(ctx, m.runner, cfg, m.shellSessionID, changedFiles, judge, onDone, onOutput)
}

func (m *testSandbox) GetBaseCommit() string { return m.baseCommit }

func (m *testSandbox) ChangedFiles(ctx context.Context) ([]string, error) {
	return sandbox.ChangedFiles(ctx, m.runner, m.workingDir, m.baseCommit)
}

func (m *testSandbox) ExtractChanges(ctx context.Context, destDir string) error {
	return sandbox.ExtractChanges(ctx, m.runner, m.workingDir, destDir, m.baseCommit)
}

func (m *testSandbox) SetBaseCommit(sha string) { m.baseCommit = sha }

func (m *testSandbox) SnapshotWorkspace(ctx context.Context) (string, error) {
	return sandbox.SnapshotWorkspace(ctx, m.runner, m.workingDir)
}

func (m *testSandbox) DiffWorkspace(ctx context.Context, base, tree string, maxBytes int) (sandbox.WorkspaceDiff, error) {
	return sandbox.DiffWorkspace(ctx, m.runner, m.workingDir, base, tree, maxBytes)
}

func (m *testSandbox) WorkspaceMergeBase(ctx context.Context, upstreams []string) (string, error) {
	return sandbox.WorkspaceMergeBase(ctx, m.runner, m.workingDir, upstreams)
}

func (m *testSandbox) ReadWorkspaceFile(ctx context.Context, tree, path string, maxBytes int) (sandbox.TreeFile, error) {
	return sandbox.ReadWorkspaceFile(ctx, m.runner, m.workingDir, tree, path, maxBytes)
}

// ExportCommits does what sandbox.ExportCommits does in a guest, with git on
// the host: the transfer directory of a guest needs root.
func (m *testSandbox) ExportCommits(ctx context.Context, snap sandbox.WorkspaceSnapshot, exclude []string, maxBytes int64, w io.Writer) (bool, error) {
	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = m.workingDir
		out, err := cmd.Output()
		if err != nil {
			var ee *exec.ExitError
			if stderrors.As(err, &ee) {
				return "", fmt.Errorf("git %v: %w: %s", args, err, ee.Stderr)
			}
			return "", err
		}
		return strings.TrimSpace(string(out)), nil
	}
	defer func() {
		_, _ = run("update-ref", "-d", "refs/kvarn/export/head")
		_, _ = run("update-ref", "-d", "refs/kvarn/export/wip")
	}()
	var refs []string
	if snap.Head != "" {
		if _, err := run("update-ref", "refs/kvarn/export/head", snap.Head); err != nil {
			return false, err
		}
		refs = append(refs, "refs/kvarn/export/head")
	}
	if snap.WIP != "" {
		if _, err := run("update-ref", "refs/kvarn/export/wip", snap.WIP); err != nil {
			return false, err
		}
		refs = append(refs, "refs/kvarn/export/wip")
	}
	revs := append(append([]string{}, refs...), "--not", "--remotes=origin")
	for _, sha := range exclude {
		if _, err := run("cat-file", "-e", sha+"^{commit}"); err == nil {
			revs = append(revs, sha)
		}
	}
	count, err := run(append([]string{"rev-list", "--count"}, revs...)...)
	if err != nil {
		return false, err
	}
	if count == "0" {
		return true, nil
	}
	dir, err := os.MkdirTemp("", "export-*")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "export.bundle")
	if _, err := run(append([]string{"bundle", "create", "-q", path}, revs...)...); err != nil {
		return false, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return false, sandbox.ErrBundleTooLarge
	}
	_, err = w.Write(data)
	return false, err
}

// ImportCommits does what sandbox.ImportCommits does in a guest, with git on
// the host.
func (m *testSandbox) ImportCommits(ctx context.Context, bundle io.Reader, _ int64, refspecs []string) error {
	f, err := os.CreateTemp("", "import-*.bundle")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := io.Copy(f, bundle); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", append([]string{"fetch", "--quiet", "--no-tags", f.Name()}, refspecs...)...)
	cmd.Dir = m.workingDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git fetch: %w: %s", err, out)
	}
	return nil
}

// testScratchDir is the scratch directory of the test sandbox on workingDir.
// It sits beside the workspace, as the real one does in the guest.
func testScratchDir(workingDir string) string { return workingDir + ".scratch" }

func (m *testSandbox) ReadScratchFile(ctx context.Context, rel string, maxBytes int) (sandbox.ScratchFile, error) {
	return sandbox.ReadScratchFile(ctx, m.runner, testScratchDir(m.workingDir), rel, maxBytes)
}

// mockSCM records clone calls and performs a real local clone.
// Use the files field to inject additional files into the "cloned" directory.
type mockSCM struct {
	cloneCalls int
	cloneErr   error
	files      map[string][]byte

	mu            sync.Mutex
	lastCloneOpts scm.CloneOpts
	pushCalls     int
	pushErr       error
	// pushErrs are returned by the first pushes, one each, before pushErr
	// applies; a nil entry is a push that succeeds.
	pushErrs     []error
	lastPushOpts pushRecord
	// onPush observes the push while the repository directory still exists;
	// the orchestrator removes it once the delivery finishes.
	onPush func(pushRecord)
	// messages is the commit message per branch, as committed.
	messages map[string]string
	// Tokens as resolved at the moment of each operation, which is how a real
	// SCM reads them.
	lastCloneToken string
	lastPushToken  string
}

func (m *mockSCM) Clone(ctx context.Context, opts scm.CloneOpts) error {
	creds, err := scm.Resolve(ctx, opts.Credentials)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.cloneCalls++
	m.lastCloneOpts = opts
	m.lastCloneToken = creds.APIToken()
	m.mu.Unlock()
	if m.cloneErr != nil {
		return m.cloneErr
	}
	// Just create a file in the destination to simulate a clone.
	if err := os.MkdirAll(opts.Destination, 0755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(opts.Destination, "README.md"), []byte("# Test\n"), 0644); err != nil {
		return err
	}
	// Write any additional injected files.
	for name, content := range m.files {
		path := filepath.Join(opts.Destination, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(path, content, 0644); err != nil {
			return err
		}
	}
	// A real clone is a git repository on the cloned branch, and a run reads
	// the commit it starts from out of it.
	branch := opts.Branch
	if branch == "" {
		branch = "main"
	}
	for _, args := range [][]string{
		{"-c", "init.defaultBranch=" + branch, "init", "-q"},
		{"add", "-A"},
		{"-c", "user.name=Test", "-c", "user.email=test@test.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = opts.Destination
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %v: %w: %s", args, err, out)
		}
	}
	return nil
}

// pushRecord is one push as the mock saw it, with the commit it carried and
// that commit's message.
type pushRecord struct {
	RepoDir   string
	RemoteURL string
	Branch    string
	Commit    string
	Message   string
}

// branchCommit reads the commit of branch in repoDir and its message, or
// empty strings when the branch does not exist there.
func branchCommit(repoDir, branch string) (sha, message string) {
	cmd := exec.Command("git", "log", "-1", "--format=%H%n%B", "refs/heads/"+branch, "--")
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		return "", ""
	}
	sha, message, _ = strings.Cut(strings.TrimRight(string(out), "\n"), "\n")
	return sha, message
}

// mockCommitSHA is the commit the mock reports for a branch.
func mockCommitSHA(branch string) string { return "commit-" + branch }

func (m *mockSCM) Commit(_ context.Context, opts scm.CommitOpts) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.messages == nil {
		m.messages = make(map[string]string)
	}
	m.messages[opts.Branch] = opts.Message
	return mockCommitSHA(opts.Branch), nil
}

func (m *mockSCM) Push(ctx context.Context, opts scm.PushOpts) error {
	creds, err := scm.Resolve(ctx, opts.Credentials)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pushCalls++
	sha, message := branchCommit(opts.RepoDir, opts.Branch)
	if msg, ok := m.messages[opts.Branch]; ok {
		message = msg
	}
	m.lastPushOpts = pushRecord{
		RepoDir:   opts.RepoDir,
		RemoteURL: opts.RemoteURL,
		Branch:    opts.Branch,
		Commit:    sha,
		Message:   message,
	}
	m.lastPushToken = creds.APIToken()
	if m.onPush != nil {
		m.onPush(m.lastPushOpts)
	}
	if len(m.pushErrs) > 0 {
		next := m.pushErrs[0]
		m.pushErrs = m.pushErrs[1:]
		return next
	}
	return m.pushErr
}

// mockForge wraps a mockSCM and records PR creation and comment calls. The
// pullRequests map backs GetPullRequest, keyed by ref.
type mockForge struct {
	scmImpl         scm.SCM
	prCalls         int
	prErr           error
	lastPROpts      forge.CreatePROpts
	commentCalls    int
	commentErr      error
	lastCommentOpts forge.PostCommentOpts
	// credSource, when set, overrides what ResolveCredentials hands back.
	credSource scm.CredentialSource
	// lastPRToken is the token as resolved when the PR was created.
	lastPRToken string

	mu           sync.Mutex
	pullRequests map[string]*forge.PullRequestDetails
	getPRErr     error
	diff         string
	diffErr      error
	getPRCalls   int
	// movedHeadSHA, when set, is reported once getPRCalls passes
	// moveHeadAfterCall — the shape of someone pushing to the branch mid-run.
	// A feedback run reads the pull request twice before it could push: once to
	// validate the submission, once when the dispatcher builds its context
	// pack. Moving the head after both is what puts the change inside the run.
	movedHeadSHA      string
	moveHeadAfterCall int

	updateCalls    int
	updateErr      error
	lastUpdateOpts forge.UpdatePROpts

	// prErrs are returned by the first creates, one each, before prErr
	// applies. prLandsOnErr makes a failed create open the pull request
	// anyway, the way a create whose answer was lost does.
	prErrs       []error
	prLandsOnErr bool
	// opened is the pull request the forge holds for the delivery branch.
	opened    *forge.PullRequest
	findCalls int

	labelCalls int
	labelErr   error
	lastLabels []string

	// commentErrs are returned by the first posts, one each, before
	// commentErr applies. commentLandsOnErr makes a failed post land anyway.
	commentErrs       []error
	commentLandsOnErr bool
	// comments are the bodies the forge holds.
	comments        []string
	hasCommentCalls int
}

// popErr returns the first queued error, or fallback once the queue is empty.
func popErr(queue *[]error, fallback error) error {
	if len(*queue) > 0 {
		next := (*queue)[0]
		*queue = (*queue)[1:]
		return next
	}
	return fallback
}

func (m *mockForge) FindPullRequest(_ context.Context, _ forge.FindPROpts) (*forge.PullRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.findCalls++
	if m.opened == nil {
		return nil, nil
	}
	cp := *m.opened
	return &cp, nil
}

func (m *mockForge) AddLabels(_ context.Context, opts forge.AddLabelsOpts) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.labelCalls++
	m.lastLabels = opts.Labels
	return m.labelErr
}

func (m *mockForge) HasComment(_ context.Context, opts forge.HasCommentOpts) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hasCommentCalls++
	for _, body := range m.comments {
		if strings.Contains(body, opts.Marker) {
			return true, nil
		}
	}
	return false, nil
}

func (m *mockForge) SCM() scm.SCM { return m.scmImpl }

func (m *mockForge) ResolveCloneURL(repo string) (string, error) {
	return repo, nil
}

func (m *mockForge) ResolveCredentials(_ context.Context, config map[string]string) (scm.CredentialSource, error) {
	if m.credSource != nil {
		return m.credSource, nil
	}
	creds := &scm.Credentials{}
	if token := config["token"]; token != "" {
		creds.Token = token
	}
	return scm.StaticCredentials(creds), nil
}

// rotatingCredentials mints a distinct token on every read, standing in for a
// credential that expires and is re-issued — a GitHub App installation token.
// A caller that captured its token once instead of re-reading the source shows
// up as a stale value.
type rotatingCredentials struct {
	mu    sync.Mutex
	reads int
}

func (r *rotatingCredentials) Credentials(context.Context) (*scm.Credentials, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	return &scm.Credentials{Token: fmt.Sprintf("token-%d", r.reads)}, nil
}

func (m *mockForge) CreatePullRequest(ctx context.Context, opts forge.CreatePROpts) (*forge.PullRequest, error) {
	creds, err := scm.Resolve(ctx, opts.Credentials)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prCalls++
	m.lastPROpts = opts
	m.lastPRToken = creds.APIToken()
	pr := &forge.PullRequest{
		URL: "https://github.com/test/repo/pull/1",
		Ref: "1",
	}
	if err := popErr(&m.prErrs, m.prErr); err != nil {
		if m.prLandsOnErr {
			m.opened = pr
		}
		return nil, err
	}
	m.opened = pr
	return pr, nil
}

func (m *mockForge) GetPullRequest(_ context.Context, opts forge.GetPROpts) (*forge.PullRequestDetails, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getPRCalls++
	if m.getPRErr != nil {
		return nil, m.getPRErr
	}
	pr, ok := m.pullRequests[opts.PRRef]
	if !ok {
		return nil, fmt.Errorf("pull request %q not found", opts.PRRef)
	}
	cp := *pr
	if m.movedHeadSHA != "" && m.getPRCalls > m.moveHeadAfterCall {
		cp.HeadSHA = m.movedHeadSHA
	}
	return &cp, nil
}

func (m *mockForge) GetPullRequestDiff(_ context.Context, _ forge.GetPROpts) (string, error) {
	if m.diffErr != nil {
		return "", m.diffErr
	}
	return m.diff, nil
}

func (m *mockForge) PostComment(_ context.Context, opts forge.PostCommentOpts) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commentCalls++
	m.lastCommentOpts = opts
	err := popErr(&m.commentErrs, m.commentErr)
	if err == nil || m.commentLandsOnErr {
		m.comments = append(m.comments, opts.Body)
	}
	return err
}

// UpdatePullRequest records the update and applies it to the stored pull
// request, so a later read sees what a real forge would return.
func (m *mockForge) UpdatePullRequest(_ context.Context, opts forge.UpdatePROpts) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.updateCalls++
	m.lastUpdateOpts = opts
	if m.updateErr != nil {
		return m.updateErr
	}
	if pr, ok := m.pullRequests[opts.PRRef]; ok {
		if opts.Title != nil {
			pr.Title = *opts.Title
		}
		if opts.Body != nil {
			pr.Body = *opts.Body
		}
	}
	return nil
}

// memForgeConfigStore is an in-memory forgeconfig.Store for tests.
type memForgeConfigStore struct {
	configs map[string]*forgeconfig.ForgeConfig
}

func (s *memForgeConfigStore) Get(_ context.Context, name string) (*forgeconfig.ForgeConfig, error) {
	fc, ok := s.configs[name]
	if !ok {
		return nil, fmt.Errorf("forge config %q not found", name)
	}
	return fc, nil
}

func (s *memForgeConfigStore) List(_ context.Context) ([]*forgeconfig.ForgeConfig, error) {
	var result []*forgeconfig.ForgeConfig
	for _, fc := range s.configs {
		result = append(result, fc)
	}
	return result, nil
}

func (s *memForgeConfigStore) Put(_ context.Context, fc *forgeconfig.ForgeConfig) error {
	s.configs[fc.Name] = fc
	return nil
}

func (s *memForgeConfigStore) Delete(_ context.Context, name string) error {
	delete(s.configs, name)
	return nil
}

var _ = Describe("StartJob", func() {
	var (
		client        kvarnv1connect.OrchestratorServiceClient
		server        *http.Server
		mockScm       *mockSCM
		mockForgeInst *mockForge
		sessionMgr    session.Manager
		listener      net.Listener
		bareDir       string
		tmpDir        string
	)

	BeforeEach(func() {
		mockScm = &mockSCM{}
		sessionMgr = session.NewManager(session.NewMemStore())

		var err error
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())

		// Create a bare git repo for the mock project.
		tmpDir, err = os.MkdirTemp("", "startjob-test-*")
		Expect(err).NotTo(HaveOccurred())

		bareDir = filepath.Join(tmpDir, "repo.git")
		cmd := exec.Command("git", "init", "--bare", bareDir)
		Expect(cmd.Run()).To(Succeed())

		workDir := filepath.Join(tmpDir, "work")
		cmd = exec.Command("git", "clone", bareDir, workDir)
		Expect(cmd.Run()).To(Succeed())

		Expect(os.WriteFile(filepath.Join(workDir, "hello.txt"), []byte("hello\n"), 0644)).To(Succeed())

		cmd = exec.Command("git", "add", "hello.txt")
		cmd.Dir = workDir
		Expect(cmd.Run()).To(Succeed())

		cmd = exec.Command("git", "-c", "user.email=test@test.com", "-c", "user.name=Test", "commit", "-m", "initial")
		cmd.Dir = workDir
		Expect(cmd.Run()).To(Succeed())

		cmd = exec.Command("git", "push", "origin", "HEAD")
		cmd.Dir = workDir
		Expect(cmd.Run()).To(Succeed())

		// Set up in-memory project store with one project.
		projStore := &memProjectStore{
			projects: map[string]*project.Project{
				"test-project": {
					Name:          "test-project",
					RepoURL:       bareDir,
					DefaultBranch: "master",
					Forge:         "test-forge",
				},
			},
		}

		// Set up in-memory forge config store.
		forgeConfigStore := &memForgeConfigStore{
			configs: map[string]*forgeconfig.ForgeConfig{
				"test-forge": {
					Name:         "test-forge",
					Type:         "mock",
					BranchPrefix: "kvarn",
				},
			},
		}

		// SandboxFactory copies cloned files into a local workspace dir,
		// creates a runner.Handler, and returns a testSandbox — no VM needed.
		factory := func(_ context.Context, opts sandbox.Opts) (orchestrator.Sandbox, error) {
			// Use a temp directory as the workspace — the configured
			// WorkingDir is a VM path that doesn't exist locally.
			wsDir, err := os.MkdirTemp("", "test-workspace-*")
			if err != nil {
				return nil, err
			}

			// Copy source files into workspace.
			if opts.SourceDir != "" {
				cpCmd := exec.Command("cp", "-a", opts.SourceDir+"/.", wsDir)
				if out, err := cpCmd.CombinedOutput(); err != nil {
					return nil, fmt.Errorf("copy source: %s: %w", out, err)
				}
			}

			// Initialize git repo in workspace so ChangedFiles works.
			if _, err := os.Stat(filepath.Join(wsDir, ".git")); os.IsNotExist(err) {
				Expect(os.MkdirAll(wsDir, 0755)).To(Succeed())
				initCmd := exec.Command("git", "init", wsDir)
				Expect(initCmd.Run()).To(Succeed())
				addCmd := exec.Command("git", "add", ".")
				addCmd.Dir = wsDir
				Expect(addCmd.Run()).To(Succeed())
				commitCmd := exec.Command("git", "-c", "user.email=test@test.com", "-c", "user.name=Test", "commit", "-m", "init")
				commitCmd.Dir = wsDir
				Expect(commitCmd.Run()).To(Succeed())
			}

			h := runner.NewUnprivilegedHandler()
			proxy := &localRunnerProxy{handler: h}

			sessResp, err := proxy.CreateSession(context.Background(), &v1.CreateSessionRequest{
				WorkingDir: wsDir,
			})
			if err != nil {
				return nil, err
			}

			return newTestSandbox(proxy, sessResp.SessionId, wsDir), nil
		}

		mockForgeInst = &mockForge{scmImpl: mockScm}

		svc := orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{
			CreateOpts:       vm.CreateOpts{},
			ProjectStore:     projStore,
			ForgeConfigStore: forgeConfigStore,
			ForgeTypes: map[string]forge.Forge{
				"mock": mockForgeInst,
			},
			SessionMgr:     sessionMgr,
			Agent:          &agent.NoopAgent{},
			SandboxFactory: factory,
		})

		mux := http.NewServeMux()
		orchestratorRPC := connect.NewServer()
		kvarnv1connect.RegisterOrchestratorServiceHandler(orchestratorRPC, svc)
		connecthttp.Mount(mux, orchestratorRPC)

		bridgeRPC := connect.NewServer()
		kvarnv1connect.RegisterBridgeServiceHandler(bridgeRPC, svc.BridgeHandler())
		connecthttp.Mount(mux, bridgeRPC)

		server = &http.Server{Handler: mux}
		go server.Serve(listener)

		client = kvarnv1connect.NewOrchestratorServiceClient(connect.NewClient(connecthttp.NewTransport(
			http.DefaultClient,
			fmt.Sprintf("http://%s", listener.Addr().String()),
			connecthttp.WithReadMaxBytes(0),
		)))
	})

	AfterEach(func() {
		server.Close()
		os.RemoveAll(tmpDir)
	})

	It("starts a job and returns session ID", func() {
		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "fix the bug",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.SessionId).NotTo(BeEmpty())
	})

	It("returns error for unknown project", func() {
		_, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "nonexistent",
			Prompt:  "do something",
		})
		Expect(err).To(HaveOccurred())
	})

	It("transitions session through states to completion", func() {
		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "fix the bug",
		})
		Expect(err).NotTo(HaveOccurred())

		// Poll until the session reaches a terminal state.
		Eventually(func() string {
			sess, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
				SessionId: resp.SessionId,
			})
			if err != nil {
				return ""
			}
			return sess.State
		}).Should(Equal("completed"))
	})

	It("lists sessions", func() {
		_, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "prompt 1",
		})
		Expect(err).NotTo(HaveOccurred())

		listResp, err := client.ListSessions(context.Background(), &v1.ListSessionsRequest{})
		Expect(err).NotTo(HaveOccurred())
		Expect(listResp.Sessions).To(HaveLen(1))
	})

	It("destroys VM after job completes", func() {
		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "fix it",
		})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() string {
			sess, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
				SessionId: resp.SessionId,
			})
			if err != nil {
				return ""
			}
			return sess.State
		}).Should(Equal("completed"))
	})

	It("fails session when SCM clone fails", func() {
		mockScm.cloneErr = fmt.Errorf("clone failed")

		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "fix it",
		})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() string {
			sess, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
				SessionId: resp.SessionId,
			})
			if err != nil {
				return ""
			}
			return sess.State
		}).Should(Equal("failed"))
	})

	It("runs setup steps from config and completes", func() {
		mockScm.files = map[string][]byte{
			"kvarn.yml": []byte("setup:\n  steps:\n    - name: Install\n      run: echo installed\n"),
		}

		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "fix the bug",
		})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() string {
			sess, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
				SessionId: resp.SessionId,
			})
			if err != nil {
				return ""
			}
			return sess.State
		}).Should(Equal("completed"))
	})

	It("fails session when setup step fails", func() {
		mockScm.files = map[string][]byte{
			"kvarn.yml": []byte("setup:\n  steps:\n    - name: Fail step\n      run: exit 1\n"),
		}

		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "fix the bug",
		})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() string {
			sess, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
				SessionId: resp.SessionId,
			})
			if err != nil {
				return ""
			}
			return sess.State
		}).Should(Equal("failed"))
	})

	It("completes when required validation passes", func() {
		mockScm.files = map[string][]byte{
			"kvarn.yml": []byte("validation:\n  required:\n    - name: Tests\n      run: echo pass\n"),
		}

		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "fix the bug",
		})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() string {
			sess, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
				SessionId: resp.SessionId,
			})
			if err != nil {
				return ""
			}
			return sess.State
		}).Should(Equal("completed"))
	})

	It("fails session when required validation fails", func() {
		mockScm.files = map[string][]byte{
			"kvarn.yml": []byte("validation:\n  required:\n    - name: Tests\n      run: exit 1\n"),
		}

		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "fix the bug",
		})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() string {
			sess, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
				SessionId: resp.SessionId,
			})
			if err != nil {
				return ""
			}
			return sess.State
		}).Should(Equal("failed"))
	})

	It("completes when advisory validation fails", func() {
		mockScm.files = map[string][]byte{
			"kvarn.yml": []byte("validation:\n  advisory:\n    - name: Lint\n      run: exit 1\n"),
		}

		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "fix the bug",
		})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() string {
			sess, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
				SessionId: resp.SessionId,
			})
			if err != nil {
				return ""
			}
			return sess.State
		}).Should(Equal("completed"))
	})
})

// memSecretStore is an in-memory secret.Store for tests.
type memSecretStore struct {
	secrets map[string]map[string]*secret.Secret
}

func newMemSecretStore() *memSecretStore {
	return &memSecretStore{secrets: map[string]map[string]*secret.Secret{}}
}

func (m *memSecretStore) Get(_ context.Context, project, name string) (*secret.Secret, error) {
	if proj, ok := m.secrets[project]; ok {
		if s, ok := proj[name]; ok {
			return s, nil
		}
	}
	return nil, fmt.Errorf("secret %q not found for project %q", name, project)
}

func (m *memSecretStore) List(_ context.Context, project string) ([]*secret.Secret, error) {
	var out []*secret.Secret
	for _, s := range m.secrets[project] {
		out = append(out, s)
	}
	return out, nil
}

func (m *memSecretStore) Put(_ context.Context, s *secret.Secret) error {
	if _, ok := m.secrets[s.Project]; !ok {
		m.secrets[s.Project] = map[string]*secret.Secret{}
	}
	m.secrets[s.Project][s.Name] = s
	return nil
}

func (m *memSecretStore) Delete(_ context.Context, project, name string) error {
	if proj, ok := m.secrets[project]; ok {
		delete(proj, name)
	}
	return nil
}

var _ = Describe("StartJob with secrets", func() {
	var (
		client       kvarnv1connect.OrchestratorServiceClient
		server       *http.Server
		mockScm      *mockSCM
		sessionMgr   session.Manager
		listener     net.Listener
		tmpDir       string
		secretStore  *memSecretStore
		capturedOpts atomic.Value // sandbox.Opts
	)

	BeforeEach(func() {
		mockScm = &mockSCM{}
		sessionMgr = session.NewManager(session.NewMemStore())
		secretStore = newMemSecretStore()

		var err error
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())

		tmpDir, err = os.MkdirTemp("", "secrets-test-*")
		Expect(err).NotTo(HaveOccurred())

		projStore := &memProjectStore{
			projects: map[string]*project.Project{
				"test-project": {
					Name:          "test-project",
					RepoURL:       filepath.Join(tmpDir, "repo.git"),
					DefaultBranch: "master",
					Forge:         "test-forge",
				},
			},
		}

		forgeConfigStore := &memForgeConfigStore{
			configs: map[string]*forgeconfig.ForgeConfig{
				"test-forge": {Name: "test-forge", Type: "mock"},
			},
		}

		factory := func(_ context.Context, opts sandbox.Opts) (orchestrator.Sandbox, error) {
			capturedOpts.Store(opts)

			wsDir, err := os.MkdirTemp("", "test-workspace-*")
			if err != nil {
				return nil, err
			}
			if opts.SourceDir != "" {
				cpCmd := exec.Command("cp", "-a", opts.SourceDir+"/.", wsDir)
				if out, err := cpCmd.CombinedOutput(); err != nil {
					return nil, fmt.Errorf("copy source: %s: %w", out, err)
				}
			}
			if _, err := os.Stat(filepath.Join(wsDir, ".git")); os.IsNotExist(err) {
				Expect(exec.Command("git", "init", wsDir).Run()).To(Succeed())
				ac := exec.Command("git", "add", ".")
				ac.Dir = wsDir
				Expect(ac.Run()).To(Succeed())
				cc := exec.Command("git", "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-m", "i")
				cc.Dir = wsDir
				Expect(cc.Run()).To(Succeed())
			}

			h := runner.NewUnprivilegedHandler()
			proxy := &localRunnerProxy{handler: h}
			sessResp, err := proxy.CreateSession(context.Background(), &v1.CreateSessionRequest{WorkingDir: wsDir})
			if err != nil {
				return nil, err
			}
			return newTestSandbox(proxy, sessResp.SessionId, wsDir), nil
		}

		mockForgeInst := &mockForge{scmImpl: mockScm}

		svc := orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{
			CreateOpts:       vm.CreateOpts{},
			ProjectStore:     projStore,
			ForgeConfigStore: forgeConfigStore,
			ForgeTypes: map[string]forge.Forge{
				"mock": mockForgeInst,
			},
			SecretStore:    secretStore,
			SessionMgr:     sessionMgr,
			Agent:          &agent.NoopAgent{},
			SandboxFactory: factory,
		})

		mux := http.NewServeMux()
		orchestratorRPC := connect.NewServer()
		kvarnv1connect.RegisterOrchestratorServiceHandler(orchestratorRPC, svc)
		connecthttp.Mount(mux, orchestratorRPC)
		bridgeRPC := connect.NewServer()
		kvarnv1connect.RegisterBridgeServiceHandler(bridgeRPC, svc.BridgeHandler())
		connecthttp.Mount(mux, bridgeRPC)

		server = &http.Server{Handler: mux}
		go server.Serve(listener)

		client = kvarnv1connect.NewOrchestratorServiceClient(connect.NewClient(connecthttp.NewTransport(
			http.DefaultClient,
			fmt.Sprintf("http://%s", listener.Addr().String()),
			connecthttp.WithReadMaxBytes(0),
		)))
	})

	AfterEach(func() {
		server.Close()
		os.RemoveAll(tmpDir)
	})

	It("injects env and bearer secrets into sandbox opts", func() {
		mockScm.files = map[string][]byte{
			"kvarn.yml": []byte("secrets:\n  - HMAC_SIGN\n  - DOCKERHUB_TOKEN\n"),
		}
		Expect(secretStore.Put(context.Background(), &secret.Secret{
			Project: "test-project", Name: "HMAC_SIGN",
			Type: secret.TypeEnv, Value: "real-hmac-value",
		})).To(Succeed())
		Expect(secretStore.Put(context.Background(), &secret.Secret{
			Project: "test-project", Name: "DOCKERHUB_TOKEN",
			Type: secret.TypeManaged, Value: "real-dockerhub-token",
		})).To(Succeed())

		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "do",
		})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() string {
			s, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
				SessionId: resp.SessionId,
			})
			if err != nil {
				return ""
			}
			return s.State
		}).Should(Equal("completed"))

		raw := capturedOpts.Load()
		Expect(raw).NotTo(BeNil())
		opts := raw.(sandbox.Opts)
		Expect(opts.Secrets).To(HaveKeyWithValue("HMAC_SIGN", "real-hmac-value"))
		Expect(opts.Secrets).To(HaveKey("DOCKERHUB_TOKEN"))
		placeholder := opts.Secrets["DOCKERHUB_TOKEN"]
		Expect(placeholder).To(HavePrefix("kvarn_"))
		Expect(placeholder).NotTo(Equal("real-dockerhub-token"))
		Expect(opts.CreateOpts.Network.SecretInjector).NotTo(BeNil())
	})

	It("fails the job when a declared secret is missing", func() {
		mockScm.files = map[string][]byte{
			"kvarn.yml": []byte("secrets:\n  - MISSING_SECRET\n"),
		}

		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "do",
		})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() string {
			s, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
				SessionId: resp.SessionId,
			})
			if err != nil {
				return ""
			}
			return s.State
		}).Should(Equal("failed"))

		s, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
			SessionId: resp.SessionId,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Error).To(ContainSubstring("MISSING_SECRET"))
	})
})

// memProjectStore is an in-memory project.Store for tests.
type memProjectStore struct {
	projects map[string]*project.Project
}

func (s *memProjectStore) Get(_ context.Context, name string) (*project.Project, error) {
	p, ok := s.projects[name]
	if !ok {
		return nil, fmt.Errorf("project %q not found", name)
	}
	return p, nil
}

func (s *memProjectStore) List(_ context.Context) ([]*project.Project, error) {
	var result []*project.Project
	for _, p := range s.projects {
		result = append(result, p)
	}
	return result, nil
}

func (s *memProjectStore) Put(_ context.Context, p *project.Project) error {
	s.projects[p.Name] = p
	return nil
}

func (s *memProjectStore) Delete(_ context.Context, name string) error {
	delete(s.projects, name)
	return nil
}

var _ = Describe("StartJob submission flow", func() {
	var (
		client        kvarnv1connect.OrchestratorServiceClient
		server        *http.Server
		mockScm       *mockSCM
		mockForgeInst *mockForge
		sessionMgr    session.Manager
		listener      net.Listener
		tmpDir        string
		testAgent     *scriptedAgent
	)

	BeforeEach(func() {
		mockScm = &mockSCM{}
		sessionMgr = session.NewManager(session.NewMemStore())

		var err error
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())

		tmpDir, err = os.MkdirTemp("", "submit-test-*")
		Expect(err).NotTo(HaveOccurred())

		projStore := &memProjectStore{
			projects: map[string]*project.Project{
				"test-project": {
					Name:          "test-project",
					RepoURL:       filepath.Join(tmpDir, "repo.git"),
					DefaultBranch: "master",
					Forge:         "test-forge",
				},
			},
		}

		forgeConfigStore := &memForgeConfigStore{
			configs: map[string]*forgeconfig.ForgeConfig{
				"test-forge": {
					Name:       "test-forge",
					Type:       "mock",
					Credential: "test-cred",
				},
			},
		}

		credStore := &memCredentialStore{
			creds: map[string]*credential.Credential{
				"test-cred": {
					Name:   "test-cred",
					Config: map[string]string{"token": "ghp_fake"},
				},
			},
		}

		factory := func(_ context.Context, opts sandbox.Opts) (orchestrator.Sandbox, error) {
			wsDir, err := os.MkdirTemp("", "test-workspace-*")
			if err != nil {
				return nil, err
			}
			if opts.SourceDir != "" {
				cpCmd := exec.Command("cp", "-a", opts.SourceDir+"/.", wsDir)
				if out, err := cpCmd.CombinedOutput(); err != nil {
					return nil, fmt.Errorf("copy source: %s: %w", out, err)
				}
			}
			if _, err := os.Stat(filepath.Join(wsDir, ".git")); os.IsNotExist(err) {
				Expect(exec.Command("git", "init", wsDir).Run()).To(Succeed())
				Expect(os.WriteFile(filepath.Join(wsDir, "README.md"), []byte("# Test\n"), 0644)).To(Succeed())
				ac := exec.Command("git", "add", ".")
				ac.Dir = wsDir
				Expect(ac.Run()).To(Succeed())
				cc := exec.Command("git", "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-m", "init")
				cc.Dir = wsDir
				Expect(cc.Run()).To(Succeed())
			}

			h := runner.NewUnprivilegedHandler()
			proxy := &localRunnerProxy{handler: h}
			sessResp, err := proxy.CreateSession(context.Background(), &v1.CreateSessionRequest{WorkingDir: wsDir})
			if err != nil {
				return nil, err
			}
			return newTestSandbox(proxy, sessResp.SessionId, wsDir), nil
		}

		mockForgeInst = &mockForge{scmImpl: mockScm}

		// The agent modifies an existing tracked file so `git diff
		// --name-only HEAD` flags it as a change.
		testAgent = &scriptedAgent{
			title:       "Update README greeting",
			description: "Updated the README with a friendly greeting.\n\nThe greeting is intended as a smoke-test for the submission flow.",
			fileName:    "README.md",
			fileBody:    "# Test\n\nhi there\n",
		}

		svc := orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{
			CreateOpts:       vm.CreateOpts{},
			ProjectStore:     projStore,
			CredentialStore:  credStore,
			ForgeConfigStore: forgeConfigStore,
			ForgeTypes: map[string]forge.Forge{
				"mock": mockForgeInst,
			},
			SessionMgr:     sessionMgr,
			Agent:          testAgent,
			SandboxFactory: factory,
		})

		mux := http.NewServeMux()
		orchestratorRPC := connect.NewServer()
		kvarnv1connect.RegisterOrchestratorServiceHandler(orchestratorRPC, svc)
		connecthttp.Mount(mux, orchestratorRPC)
		bridgeRPC := connect.NewServer()
		kvarnv1connect.RegisterBridgeServiceHandler(bridgeRPC, svc.BridgeHandler())
		connecthttp.Mount(mux, bridgeRPC)

		server = &http.Server{Handler: mux}
		go server.Serve(listener)

		client = kvarnv1connect.NewOrchestratorServiceClient(connect.NewClient(connecthttp.NewTransport(
			http.DefaultClient,
			fmt.Sprintf("http://%s", listener.Addr().String()),
			connecthttp.WithReadMaxBytes(0),
		)))
	})

	AfterEach(func() {
		server.Close()
		os.RemoveAll(tmpDir)
	})

	It("submits a PR with commit body == PR body and posts a work-log comment", func() {
		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "Please add a greeting file.",
		})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() string {
			s, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
				SessionId: resp.SessionId,
			})
			if err != nil {
				return ""
			}
			return s.State
		}).Should(Equal("completed"))

		Expect(mockForgeInst.prCalls).To(Equal(1))
		prOpts := mockForgeInst.lastPROpts
		Expect(prOpts.Title).To(Equal(testAgent.title))
		Expect(prOpts.Body).To(Equal(testAgent.description))
		Expect(prOpts.Body).NotTo(ContainSubstring("Automatically generated"))
		Expect(prOpts.Body).NotTo(ContainSubstring("Session:"))

		// The text kvarn wrote is what lets a later follow-up revise it.
		stored, err := sessionMgr.Get(context.Background(), resp.SessionId)
		Expect(err).NotTo(HaveOccurred())
		Expect(stored.PullRequestWritten).To(Equal(&session.PullRequestText{
			Title:       prOpts.Title,
			Body:        prOpts.Body,
			Description: testAgent.description,
		}))

		Expect(mockForgeInst.commentCalls).To(Equal(1))
		commentOpts := mockForgeInst.lastCommentOpts
		Expect(commentOpts.PRRef).To(Equal("1"))
		Expect(commentOpts.Body).To(ContainSubstring("## Task"))
		Expect(commentOpts.Body).To(ContainSubstring("Please add a greeting file."))
		Expect(commentOpts.Body).To(ContainSubstring("Work log"))
		Expect(commentOpts.Body).To(ContainSubstring("Tool: WriteFile"))
		Expect(commentOpts.Body).To(ContainSubstring("Tool failed: Bash"))
		Expect(commentOpts.Body).To(ContainSubstring("test failure: thing broke"))
	})

	It("re-reads credentials at push time instead of reusing the clone's token", func() {
		// A job can run longer than its credentials live — a GitHub App
		// installation token lasts an hour — so the push must authenticate
		// with whatever the source yields then, not with what the clone used.
		rotating := &rotatingCredentials{}
		mockForgeInst.credSource = rotating

		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "Please add a greeting file.",
		})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() string {
			s, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
				SessionId: resp.SessionId,
			})
			if err != nil {
				return ""
			}
			return s.State
		}).Should(Equal("completed"))

		Expect(mockScm.lastCloneToken).NotTo(BeEmpty())
		Expect(mockScm.lastPushToken).NotTo(Equal(mockScm.lastCloneToken))
		Expect(mockForgeInst.lastPRToken).NotTo(Equal(mockScm.lastCloneToken))
	})

	It("fails the session when the forge rejects the push", func() {
		mockScm.pushErr = stderrors.New("! [remote rejected] main -> main (pre-receive hook declined)")

		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "Please add a greeting file.",
		})
		Expect(err).NotTo(HaveOccurred())

		var final *v1.GetSessionResponse
		Eventually(func() string {
			s, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
				SessionId: resp.SessionId,
			})
			if err != nil {
				return ""
			}
			final = s
			return s.State
		}).Should(Equal("failed"))

		Expect(final.Error).To(ContainSubstring("remote rejected"))
		Expect(final.PullRequestUrl).To(BeEmpty())
		Expect(mockForgeInst.prCalls).To(BeZero())
	})

	It("fails the session when the forge refuses to create the pull request", func() {
		mockForgeInst.prErr = &forge.APIError{Op: "create PR", StatusCode: 403, Body: "forge unavailable"}

		resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "Please add a greeting file.",
		})
		Expect(err).NotTo(HaveOccurred())

		var final *v1.GetSessionResponse
		Eventually(func() string {
			s, err := client.GetSession(context.Background(), &v1.GetSessionRequest{
				SessionId: resp.SessionId,
			})
			if err != nil {
				return ""
			}
			final = s
			return s.State
		}).Should(Equal("failed"))

		Expect(final.Error).To(ContainSubstring("forge unavailable"))
		Expect(final.PullRequestUrl).To(BeEmpty())
		Expect(mockScm.pushCalls).To(Equal(1))
	})
})

var _ = Describe("StartJob admission scheduler", func() {
	var (
		client     kvarnv1connect.OrchestratorServiceClient
		server     *http.Server
		sessionMgr session.Manager
		listener   net.Listener
		tmpDir     string
		// release hands out one token per blocked sandbox. Tokens are not
		// addressed to a particular job: which admitted job reaches the
		// factory first is a goroutine race, so the test can only release
		// "one running job", never a named one.
		release chan struct{}
	)

	BeforeEach(func() {
		sessionMgr = session.NewManager(session.NewMemStore())
		release = make(chan struct{}, 3)

		var err error
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())

		tmpDir, err = os.MkdirTemp("", "sched-test-*")
		Expect(err).NotTo(HaveOccurred())

		projStore := &memProjectStore{
			projects: map[string]*project.Project{
				"test-project": {
					Name:          "test-project",
					RepoURL:       filepath.Join(tmpDir, "repo.git"),
					DefaultBranch: "master",
					Forge:         "test-forge",
				},
			},
		}
		forgeConfigStore := &memForgeConfigStore{
			configs: map[string]*forgeconfig.ForgeConfig{
				"test-forge": {Name: "test-forge", Type: "mock"},
			},
		}
		mockForgeInst := &mockForge{scmImpl: &mockSCM{}}

		// Factory: emit ProvisioningEvent, then block for a release token so
		// the slot stays occupied while the test observes admission ordering.
		factory := func(ctx context.Context, opts sandbox.Opts) (orchestrator.Sandbox, error) {
			if opts.OnEvent != nil {
				opts.OnEvent(sandbox.ProvisioningEvent{})
			}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}

			wsDir, err := os.MkdirTemp("", "sched-ws-*")
			if err != nil {
				return nil, err
			}
			if opts.SourceDir != "" {
				cp := exec.Command("cp", "-a", opts.SourceDir+"/.", wsDir)
				if out, err := cp.CombinedOutput(); err != nil {
					return nil, fmt.Errorf("copy source: %s: %w", out, err)
				}
			}
			if _, err := os.Stat(filepath.Join(wsDir, ".git")); os.IsNotExist(err) {
				Expect(exec.Command("git", "init", wsDir).Run()).To(Succeed())
				ac := exec.Command("git", "add", ".")
				ac.Dir = wsDir
				Expect(ac.Run()).To(Succeed())
				cc := exec.Command("git", "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-m", "i")
				cc.Dir = wsDir
				Expect(cc.Run()).To(Succeed())
			}
			h := runner.NewUnprivilegedHandler()
			proxy := &localRunnerProxy{handler: h}
			sessResp, err := proxy.CreateSession(context.Background(), &v1.CreateSessionRequest{WorkingDir: wsDir})
			if err != nil {
				return nil, err
			}
			return newTestSandbox(proxy, sessResp.SessionId, wsDir), nil
		}

		// Pool sized so two jobs of 2 vCPU / 4 GiB / 16 GiB fit (filling the
		// pool exactly) and the third must wait.
		sched := scheduler.New(scheduler.Options{
			Total: scheduler.Capacity{
				CPUMillis: 4000,
				MemBytes:  8 * 1024 * 1024 * 1024,
				DiskBytes: 40 * 1024 * 1024 * 1024,
			},
			CPUOvercommit: 1.0,
		})

		svc := orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{
			CreateOpts:       vm.CreateOpts{},
			ProjectStore:     projStore,
			ForgeConfigStore: forgeConfigStore,
			ForgeTypes:       map[string]forge.Forge{"mock": mockForgeInst},
			SessionMgr:       sessionMgr,
			Agent:            &agent.NoopAgent{},
			SandboxFactory:   factory,
			Scheduler:        sched,
		})

		mux := http.NewServeMux()
		orchestratorRPC := connect.NewServer()
		kvarnv1connect.RegisterOrchestratorServiceHandler(orchestratorRPC, svc)
		connecthttp.Mount(mux, orchestratorRPC)
		bridgeRPC := connect.NewServer()
		kvarnv1connect.RegisterBridgeServiceHandler(bridgeRPC, svc.BridgeHandler())
		connecthttp.Mount(mux, bridgeRPC)
		server = &http.Server{Handler: mux}
		go server.Serve(listener)

		client = kvarnv1connect.NewOrchestratorServiceClient(connect.NewClient(connecthttp.NewTransport(
			http.DefaultClient,
			fmt.Sprintf("http://%s", listener.Addr().String()),
			connecthttp.WithReadMaxBytes(0),
		)))
	})

	AfterEach(func() {
		// Unblock any sandbox still waiting for a token so its goroutine exits.
		close(release)
		server.Close()
		os.RemoveAll(tmpDir)
	})

	stateOf := func(sid string) func() string {
		return func() string {
			s, err := sessionMgr.Get(context.Background(), sid)
			if err != nil {
				return ""
			}
			return string(s.State)
		}
	}

	countInState := func(state string, sids ...string) func() int {
		return func() int {
			n := 0
			for _, sid := range sids {
				if stateOf(sid)() == state {
					n++
				}
			}
			return n
		}
	}

	// oneInState returns the single session sitting in state, failing if there
	// is not exactly one. Callers use it after asserting the count, to name the
	// job the scheduler happened to leave behind.
	oneInState := func(state string, sids ...string) string {
		var found []string
		for _, sid := range sids {
			if stateOf(sid)() == state {
				found = append(found, sid)
			}
		}
		ExpectWithOffset(1, found).To(HaveLen(1), "expected exactly one session in %s", state)
		return found[0]
	}

	// Which two of the three jobs win admission is not the submission order:
	// each dispatched job clones on its own goroutine and reaches the scheduler
	// whenever that finishes, and admission is FIFO on arrival there. So every
	// assertion below is on how many jobs are in a state, never on which.
	It("admits up to capacity, queues the rest, and admits queued jobs as slots free", func() {
		ids := make([]string, 3)
		for i := 0; i < 3; i++ {
			resp, err := client.StartJob(context.Background(), &v1.StartJobRequest{
				Project: "test-project",
				Prompt:  fmt.Sprintf("job %d", i),
			})
			Expect(err).NotTo(HaveOccurred())
			ids[i] = resp.SessionId
		}

		// Two of the three fill the pool and reach provisioning; the third
		// stays queued for want of capacity.
		Eventually(countInState("provisioning", ids...)).Should(Equal(2))
		Eventually(countInState("queued", ids...)).Should(Equal(1))
		Consistently(countInState("queued", ids...), 200*time.Millisecond).Should(Equal(1))

		waiting := oneInState("queued", ids...)
		sess, err := sessionMgr.Get(context.Background(), waiting)
		Expect(err).NotTo(HaveOccurred())
		Expect(sess.Message).To(ContainSubstring("Position 1"))
		Expect(sess.Message).To(ContainSubstring("2 vCPU"))

		// Hand out one token: exactly one admitted job completes and releases
		// its lease, which lets the waiting job in.
		release <- struct{}{}
		Eventually(countInState("completed", ids...)).Should(Equal(1))
		Eventually(stateOf(waiting)).ShouldNot(Equal("queued"))

		// Let the rest run to completion so the test cleans up.
		release <- struct{}{}
		release <- struct{}{}
		Eventually(countInState("completed", ids...)).Should(Equal(3))
	})
})
