package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/config/trust"
	"github.com/aholstenson/kvarn/internal/gitserve"
	"github.com/aholstenson/kvarn/internal/logging"
	"github.com/aholstenson/kvarn/internal/sandbox"
	"github.com/aholstenson/kvarn/internal/scm"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/scm/mirror"
)

// The git endpoint of a run serves the run's host clone as the guest's
// "origin". A chat has one, and so has a batch run whose agent commits.
// Upload-pack advertises only the refs under
// refs/namespaces/<originNamespace>/, so the guest sees
// refs/namespaces/origin/refs/heads/<branch> of the clone as the branch
// <branch>, and never the run's own refs (HEAD, refs/kvarn/...).
const (
	originNamespace = "origin"
	originRefPrefix = "refs/namespaces/" + originNamespace + "/refs/heads/"
)

// gitRefreshInterval is how long the result of a refresh stays fresh. git
// asks for the refs at the start of every fetch, pull, ls-remote and remote
// update, and an agent often runs several of them one after the other. In
// this interval they all get the refs of the last refresh, with no request
// to the forge, and a branch that a person pushed is still visible to the
// guest some seconds later. A failure that a guest's request got is kept
// for the same time, so a guest cannot make the host ask a forge that is
// down as fast as it sends requests. A failure of a refresh that the host
// starts (populate) is not kept, because it is not a guest's request, and
// the guest's first fetch must ask the forge again.
var gitRefreshInterval = 10 * time.Second

// gitRefreshTimeout bounds one refresh. A fetch of the whole history of
// a large branch from the forge, without a mirror, can take minutes.
const gitRefreshTimeout = 10 * time.Minute

// guestFetchTimeout bounds the first `git fetch origin` in a new
// guest, in seconds.
const guestFetchTimeout = 600

// guestFetchRetryDelay is how long configureGuestRemote waits before it
// tries the guest's first fetch again. The git endpoint keeps the failure of
// a guest's request for gitRefreshInterval, so a retry within that time
// would get the same failure without a new request to the forge.
var guestFetchRetryDelay = func() time.Duration { return gitRefreshInterval + time.Second }

// recentCommitCount is how many commit subjects an agent that commits gets
// as a sample of the repository's commit style.
const recentCommitCount = 15

// gitRemote is the git endpoint of one run. The run makes it once and
// keeps it for its life, so that every VM of a chat, across suspends and
// resumes, gets the same handler and the same refresh state.
type gitRemote struct {
	s    *Service
	proj *project.Project
	// ctx is the run's context. A refresh runs on it and not on the context
	// of the request that started it, because other requests can wait for
	// the same refresh.
	ctx       context.Context
	clonePath string
	// baseBranch is the branch the run merges from.
	baseBranch string
	// branch is the branch the run's clone was made from: the base branch,
	// or the head branch of the pull request the run continues.
	branch string
	// headBranch reads the head branch of the run's pull request, or ""
	// when the run has none yet. It is read again for each refresh, because
	// a chat's submit can open a pull request at any time.
	headBranch func(ctx context.Context) (string, error)
	policy     trust.GuestGit
	log        *slog.Logger
	handler    http.Handler

	sf singleflight.Group
	mu sync.Mutex
	// last is when the newest refresh ended, and lastErr its error.
	last    time.Time
	lastErr error
	// succeeded is set once a refresh of this process succeeded.
	succeeded bool
	now       func() time.Time
}

// newGitRemote makes the git endpoint of a run that keeps its work in
// clonePath. The policy comes from the run's project over the host's
// [guest_git] section.
func (s *Service) newGitRemote(ctx context.Context, spec jobSpec, clonePath string, headBranch func(context.Context) (string, error), log *slog.Logger) *gitRemote {
	branch := spec.baseBranch
	if spec.pr != nil {
		branch = spec.pr.headBranch
	}
	g := &gitRemote{
		s:          s,
		proj:       spec.proj,
		ctx:        ctx,
		clonePath:  clonePath,
		baseBranch: spec.baseBranch,
		branch:     branch,
		headBranch: headBranch,
		policy:     trust.ResolveGuestGit(spec.proj, s.guestGit),
		log:        log.With("component", "git_remote"),
		now:        time.Now,
	}
	g.handler = gitserve.NewHandler(gitserve.Options{
		RepoDir:   clonePath,
		Namespace: originNamespace,
		Refresh:   g.Refresh,
		Log:       g.log,
	})
	return g
}

// Handler serves the run's clone to git in the guest, read only.
func (g *gitRemote) Handler() http.Handler {
	if g == nil {
		return nil
	}
	return g.handler
}

// Refresh brings the branches the guest may see up to date with the forge.
// The git endpoint calls it for each request of the guest. Concurrent calls
// share one refresh, and a call within gitRefreshInterval of the end of a
// refresh gets that refresh's result and does not ask the forge. The refs
// that a failed refresh leaves are still served by the next request that
// does not fail.
func (g *gitRemote) Refresh(ctx context.Context) error {
	return g.refreshShared(ctx, true)
}

// refreshShared runs or joins a refresh. keepFailure says whether a failure
// is kept for gitRefreshInterval: true for a guest's request, false for a
// refresh that the host starts. A refresh that does not keep a failure also
// does not use a kept one; it asks the forge again.
func (g *gitRemote) refreshShared(ctx context.Context, keepFailure bool) error {
	ch := g.sf.DoChan("refresh", func() (any, error) {
		g.mu.Lock()
		last, lastErr := g.last, g.lastErr
		g.mu.Unlock()
		fresh := !last.IsZero() && g.now().Sub(last) < gitRefreshInterval
		if fresh && (keepFailure || lastErr == nil) {
			return nil, lastErr
		}
		rctx, cancel := context.WithTimeout(g.ctx, gitRefreshTimeout)
		defer cancel()
		start := time.Now()
		err := g.refresh(rctx)
		// A refresh that the run's end stopped says nothing about the forge,
		// so it is not kept.
		if g.ctx.Err() == nil && (err == nil || keepFailure) {
			g.mu.Lock()
			g.last, g.lastErr = g.now(), err
			g.succeeded = g.succeeded || err == nil
			g.mu.Unlock()
		}
		if err != nil {
			return nil, err
		}
		g.log.Debug("git remote refreshed", "duration", logging.Elapsed(start))
		return nil, nil
	})
	select {
	case res := <-ch:
		return res.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// refresh does one refresh: read the branch tips on the forge, fetch the
// allowed branches that moved into the namespace, remove the ones that are
// gone, and make sure the clone holds the merge base of the run's work and
// its base branch.
func (g *gitRemote) refresh(ctx context.Context) error {
	fr, err := g.s.resolveForge(ctx, g.proj)
	if err != nil {
		return fmt.Errorf("resolve the forge: %w", err)
	}
	head := ""
	if g.headBranch != nil {
		if head, err = g.headBranch(ctx); err != nil {
			return fmt.Errorf("read the head branch: %w", err)
		}
	}

	var patterns []string
	if !g.policy.AllowAllBranches {
		for _, b := range g.allowedBranches(head) {
			patterns = append(patterns, "refs/heads/"+b)
		}
	}
	remote, err := lsRemoteHeads(ctx, fr.cloneURL, fr.creds, patterns)
	if err != nil {
		return err
	}
	want := remote
	if !g.policy.AllowAllBranches {
		want = map[string]string{}
		for _, b := range g.allowedBranches(head) {
			if sha, ok := remote[b]; ok {
				want[b] = sha
			}
		}
	}

	current, err := namespaceTips(ctx, g.clonePath)
	if err != nil {
		return err
	}
	moved := map[string]string{}
	for b, sha := range want {
		if current[b] != sha {
			moved[b] = sha
		}
	}
	if len(moved) > 0 {
		if err := g.fetch(ctx, fr, moved); err != nil {
			return err
		}
	}
	var gone []string
	for b := range current {
		if _, ok := want[b]; !ok {
			gone = append(gone, b)
		}
	}
	if err := deleteNamespaceRefs(ctx, g.clonePath, gone); err != nil {
		return err
	}
	if len(moved) > 0 || len(gone) > 0 {
		g.log.Info("git remote updated", "fetched", len(moved), "removed", len(gone))
	}
	g.mu.Lock()
	first := !g.succeeded
	g.mu.Unlock()

	if _, ok := want[g.baseBranch]; !ok {
		return &gitserve.PublicError{
			Message: fmt.Sprintf("kvarn: the base branch %q does not exist on the forge, so origin/%s cannot be served.",
				g.baseBranch, g.baseBranch),
			Err: fmt.Errorf("base branch %s not found on the forge", g.baseBranch),
		}
	}
	// A merge base that a refresh found stays, so only a moved branch or the
	// first refresh of this process needs the check.
	if first || len(moved) > 0 {
		g.ensureMergeBase(ctx, fr, want, head)
	}
	return nil
}

// allowedBranches are the branches the guest sees without AllowAllBranches:
// the base branch, the pull request's head branch and the project's default
// branch.
func (g *gitRemote) allowedBranches(head string) []string {
	seen := map[string]bool{}
	var out []string
	for _, b := range []string{g.baseBranch, head, g.proj.DefaultBranch} {
		if b != "" && !seen[b] {
			seen[b] = true
			out = append(out, b)
		}
	}
	return out
}

// fetch brings branches into the namespace of the clone: out of the mirror
// when the host has one, else straight from the forge.
func (g *gitRemote) fetch(ctx context.Context, fr *resolvedForge, tips map[string]string) error {
	start := time.Now()
	if g.s.repoMirror != nil {
		ref := mirror.Ref{
			Project:     g.proj.Name,
			URL:         fr.cloneURL,
			Credentials: fr.creds,
			Depth:       g.s.mirrorDepth(g.proj, resolveCloneDepth(g.proj), g.log),
		}
		if err := g.s.repoMirror.FetchBranchesInto(ctx, ref, tips, g.clonePath, originRefPrefix); err != nil {
			return fmt.Errorf("fetch branches through the mirror: %w", err)
		}
	} else if err := fetchBranchesFrom(ctx, g.clonePath, fr.cloneURL, fr.creds, tips); err != nil {
		return err
	}
	g.log.Debug("fetched branches for the guest", "branches", len(tips),
		"mirror", g.s.repoMirror != nil, "duration", logging.Elapsed(start))
	return nil
}

// ensureMergeBase makes sure the clone holds a common ancestor of the run's
// work and the base branch, so that `git merge origin/<base>` in the guest
// can find one. The clone is shallow, and the point where the branches parted
// can lie deeper than its depth. A failure is logged only: the refs are
// still correct, and the agent can still read and fetch them.
func (g *gitRemote) ensureMergeBase(ctx context.Context, fr *resolvedForge, tips map[string]string, head string) {
	base := originRefPrefix + g.baseBranch
	work := g.workRef(ctx)
	ok, err := gitscm.HasMergeBase(ctx, g.clonePath, work, base)
	if err != nil {
		g.log.Warn("could not check the merge base of the work and its base branch", "error", err)
		return
	}
	if ok {
		return
	}
	// The refs are named as the source has them. Each one's history is
	// completed, and the run's history is on one of them.
	var refs []string
	for _, b := range []string{g.baseBranch, g.branch, head} {
		if _, present := tips[b]; present && b != "" && !containsString(refs, "refs/heads/"+b) {
			refs = append(refs, "refs/heads/"+b)
		}
	}
	if g.s.repoMirror != nil {
		ref := mirror.Ref{Project: g.proj.Name, URL: fr.cloneURL, Credentials: fr.creds}
		err = g.s.repoMirror.UnshallowFrom(ctx, ref, g.clonePath, refs)
	} else {
		err = gitscm.Unshallow(ctx, gitscm.UnshallowOpts{
			RepoDir:     g.clonePath,
			Source:      fr.cloneURL,
			Credentials: fr.creds,
			Refs:        refs,
		})
	}
	if err != nil {
		g.log.Warn("could not complete the history to reach the merge base", "error", err)
		return
	}
	if ok, err = gitscm.HasMergeBase(ctx, g.clonePath, work, base); err == nil && !ok {
		g.log.Warn("the work and its base branch have no common ancestor", "base_branch", g.baseBranch)
	}
}

// workRef names the run's work in the clone: the guest's head as the host
// last took it, else the clone's HEAD, which is the commit the run started
// from until the host first takes the guest's work.
func (g *gitRemote) workRef(ctx context.Context) string {
	if _, err := gitscm.ResolveRef(ctx, g.clonePath, workHeadRef); err == nil {
		return workHeadRef
	}
	return "HEAD"
}

// populate runs the first refresh, before the first VM boots: the transfer
// then ships the branches in the clone, and the guest's first fetch only
// gets what changed since. A failure is logged only, because the guest
// fetches again. The failure is not kept, so that fetch asks the forge
// again and does not get this failure.
func (g *gitRemote) populate(ctx context.Context) {
	if g == nil {
		return
	}
	if err := g.refreshShared(ctx, false); err != nil {
		g.log.Warn("could not get the branches for the guest before the boot", "error", err)
	}
}

// lsRemoteHeads reads the branch tips on the forge. patterns limit the
// answer to those refs; nil reads every branch.
func lsRemoteHeads(ctx context.Context, url string, creds scm.CredentialSource, patterns []string) (map[string]string, error) {
	auth, err := gitscm.ResolveAuth(ctx, url, creds)
	if err != nil {
		return nil, fmt.Errorf("configure auth: %w", err)
	}
	defer auth.Close()
	out, err := gitscm.Run(ctx, gitscm.Cmd{
		Config:   auth.Config,
		Env:      auth.Env,
		Sub:      "ls-remote",
		Flags:    []string{"--heads"},
		Operands: append([]string{url}, patterns...),
	})
	if err != nil {
		return nil, fmt.Errorf("read the branches on the forge: %w", err)
	}
	tips := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if b, ok := strings.CutPrefix(fields[1], "refs/heads/"); ok {
			tips[b] = fields[0]
		}
	}
	return tips, nil
}

// namespaceTips returns the branches in the namespace of the clone.
func namespaceTips(ctx context.Context, clonePath string) (map[string]string, error) {
	out, err := gitscm.Run(ctx, gitscm.Cmd{
		Dir:      clonePath,
		Sub:      "for-each-ref",
		Flags:    []string{"--format=%(objectname) %(refname)"},
		Operands: []string{originRefPrefix},
	})
	if err != nil {
		return nil, fmt.Errorf("list the branches served to the guest: %w", err)
	}
	tips := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		sha, name, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if b, ok := strings.CutPrefix(name, originRefPrefix); ok {
			tips[b] = sha
		}
	}
	return tips, nil
}

// deleteNamespaceRefs removes branches from the namespace of the clone.
func deleteNamespaceRefs(ctx context.Context, clonePath string, branches []string) error {
	if len(branches) == 0 {
		return nil
	}
	var in strings.Builder
	for _, b := range branches {
		in.WriteString("delete " + originRefPrefix + b + "\n")
	}
	if _, err := gitscm.Run(ctx, gitscm.Cmd{
		Dir:   clonePath,
		Sub:   "update-ref",
		Flags: []string{"--stdin"},
		Stdin: in.String(),
	}); err != nil {
		return fmt.Errorf("remove branches that the forge does not have: %w", err)
	}
	return nil
}

// gitFetchChunk is the largest number of refspecs one fetch gets, so a
// repository with thousands of branches stays below the command line limit.
const gitFetchChunk = 256

// fetchBranchesFrom fetches branches straight from the forge into the
// namespace of the clone.
func fetchBranchesFrom(ctx context.Context, clonePath, url string, creds scm.CredentialSource, tips map[string]string) error {
	branches := make([]string, 0, len(tips))
	for b := range tips {
		branches = append(branches, b)
	}
	sort.Strings(branches)
	auth, err := gitscm.ResolveAuth(ctx, url, creds)
	if err != nil {
		return fmt.Errorf("configure auth: %w", err)
	}
	defer auth.Close()
	for start := 0; start < len(branches); start += gitFetchChunk {
		operands := []string{url}
		for _, b := range branches[start:min(start+gitFetchChunk, len(branches))] {
			operands = append(operands, "+refs/heads/"+b+":"+originRefPrefix+b)
		}
		if _, err := gitscm.Run(ctx, gitscm.Cmd{
			Dir:      clonePath,
			Config:   auth.Config,
			Env:      auth.Env,
			Sub:      "fetch",
			Flags:    []string{"--no-tags"},
			Operands: operands,
		}); err != nil {
			return fmt.Errorf("fetch branches from the forge: %w", err)
		}
	}
	return nil
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// guestGitURL is the URL at which git in the guest reaches the run's git
// endpoint. A sandbox can name another URL: a test sandbox runs its guest
// commands on the host, where the gateway address of a VM does not exist.
// An empty URL means that the sandbox has no endpoint.
func guestGitURL(sb Sandbox) string {
	if u, ok := sb.(interface{ GitRemoteURL() string }); ok {
		return u.GitRemoteURL()
	}
	return sandbox.GitRemoteURL()
}

// configureGuestRemote points the guest's origin at the run's git endpoint
// and fetches from it once, so origin/<base> exists before the agent starts.
// It runs after the checkout of a new VM; a VM resumed from a memory snapshot
// keeps the configuration it had. A failed fetch is tried one more time after
// guestFetchRetryDelay, because a mode such as resolve-conflicts needs
// origin/<base> and a forge error is often short. A failure after that is
// logged only: the run still works, and the agent can fetch later.
func configureGuestRemote(ctx context.Context, sb Sandbox, log *slog.Logger) {
	url := guestGitURL(sb)
	runner := bareRunner(sb)
	if url == "" || runner == nil {
		return
	}
	dir := sb.GetWorkingDir()
	if err := sandbox.ConfigureRemote(ctx, runner, dir, url); err != nil {
		log.Warn("could not point the guest's origin at the git endpoint", "error", err)
		return
	}
	for attempt := 1; ; attempt++ {
		err := guestFetch(ctx, runner, dir, log)
		if err == nil {
			return
		}
		if attempt == 2 {
			log.Warn("the guest's first fetch from origin failed", "error", err, "attempts", attempt)
			return
		}
		log.Info("the guest's first fetch from origin failed; trying again", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(guestFetchRetryDelay()):
		}
	}
}

// guestFetch runs `git fetch origin` in the guest repository in dir.
func guestFetch(ctx context.Context, runner sandbox.RunnerProxy, dir string, log *slog.Logger) error {
	start := time.Now()
	// The plain Exec of the bare runner runs as the agent's user, so the
	// objects and refs the fetch writes belong to that user.
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:        "git",
		Args:           []string{"fetch", "--quiet", "--no-tags", "origin"},
		WorkingDir:     dir,
		TimeoutSeconds: guestFetchTimeout,
	})
	if err != nil {
		return err
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("exit code %d: %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	log.Debug("the guest fetched from origin", "duration", logging.Elapsed(start))
	return nil
}

// recentSubjects reads the subjects of recent commits as a sample of the
// repository's commit style: from the base branch as the guest sees it,
// else from fallback, the commit the run started from. A failure gives none.
func recentSubjects(ctx context.Context, clonePath, baseBranch, fallback string, log *slog.Logger) []string {
	ref := originRefPrefix + baseBranch
	if _, err := gitscm.ResolveRef(ctx, clonePath, ref); err != nil {
		ref = fallback
	}
	if ref == "" {
		return nil
	}
	subjects, err := gitscm.RecentSubjects(ctx, clonePath, ref, recentCommitCount)
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Warn("could not read recent commits for the commit style", "error", err)
	}
	return subjects
}
