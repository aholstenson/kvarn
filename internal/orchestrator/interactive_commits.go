package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/sandbox"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
)

// A chat keeps the guest's own git history, in every mode. At the end of each
// turn the host takes the guest's new commits as a git bundle into the
// chat's clone. Two refs there name what the guest has:
//
//   - chatHeadRef is the guest's HEAD commit.
//   - chatWIPRef is a commit on top of it whose tree is the whole worktree,
//     when the worktree has changes that are not committed. It does not exist
//     when the worktree is clean.
//
// The run's checkpoint is the WIP commit, or the head when there is none, so
// its tree is always the guest's workspace. The clone's HEAD names the commit
// that the newest cold boot shipped into its VM, and a cold resume moves it
// to the head before it ships the clone again. The clone's index and
// worktree stay at the checkout of the first boot: the host never checks out
// a guest's commit, and nothing reads them.
const (
	chatHeadRef = "refs/kvarn/head"
	chatWIPRef  = "refs/kvarn/wip"
	// storedHeadRef and storedWIPRef name the head and the WIP commit that
	// the stored conversation names. A sync moves chatHeadRef and chatWIPRef
	// before the conversation is stored, so without these refs the commits
	// that the stored conversation names would have no ref between the two
	// writes, and a git gc could delete them. They move only after the
	// conversation is stored.
	storedHeadRef = "refs/kvarn/stored/head"
	storedWIPRef  = "refs/kvarn/stored/wip"
	// guestExportHeadRef and guestExportWIPRef are the only refs that a
	// bundle from sandbox.ExportCommits names.
	guestExportHeadRef = "refs/kvarn/export/head"
	guestExportWIPRef  = "refs/kvarn/export/wip"
	// chatImportPrefix holds the refs that a bundle from the guest names,
	// for the time between the fetch and the checks.
	chatImportPrefix = "refs/kvarn/import/"
	// chatAdoptRef names, while a bundle for the guest is written, a commit
	// that the host made from the guest's worktree.
	chatAdoptRef = "refs/kvarn/adopt"
	// guestAdoptedRef is where the guest gets that commit. It is under
	// refs/remotes, so the agent sees it as a commit from outside, and not
	// under refs/remotes/origin, so a `git fetch --prune origin` keeps it.
	guestAdoptedRef = "refs/remotes/kvarn/submitted"
)

// leftoverCommitTitle is the title of the commit that the host makes of the
// changes that the agent did not commit before a submit.
const leftoverCommitTitle = "Apply remaining agent changes"

// guestStatusTimeout bounds the git status that a commit reminder shows, in
// seconds.
const guestStatusTimeout = 30

// guestCommitMover is a sandbox that moves commits between the host and its
// guest repository itself. A test sandbox is one: its guest commands run on
// the host, where the guest's transfer directory does not exist.
type guestCommitMover interface {
	ExportCommits(ctx context.Context, snap sandbox.WorkspaceSnapshot, exclude []string, maxBytes int64, w io.Writer) (bool, error)
	ImportCommits(ctx context.Context, bundle io.Reader, size int64, refspecs []string) error
}

// exportGuestCommits writes the guest's commits that exclude does not reach
// to w as a bundle. See sandbox.ExportCommits.
func exportGuestCommits(ctx context.Context, sb Sandbox, snap sandbox.WorkspaceSnapshot, exclude []string, maxBytes int64, w io.Writer) (bool, error) {
	if m, ok := sb.(guestCommitMover); ok {
		return m.ExportCommits(ctx, snap, exclude, maxBytes, w)
	}
	return sandbox.ExportCommits(ctx, bareRunner(sb), sb.GetWorkingDir(), snap, exclude, maxBytes, w)
}

// importGuestCommits fetches refspecs from a bundle into the guest
// repository. See sandbox.ImportCommits.
func importGuestCommits(ctx context.Context, sb Sandbox, bundle io.Reader, size int64, refspecs []string) error {
	if m, ok := sb.(guestCommitMover); ok {
		return m.ImportCommits(ctx, bundle, size, refspecs)
	}
	return sandbox.ImportCommits(ctx, bareRunner(sb), sb.GetWorkingDir(), bundle, size, refspecs)
}

// syncsGit reports whether the chat's agent commits its own work with git: a
// chat in a mode that writes changes. Every chat syncs the guest's git state
// at the end of a turn; this decides the agent's git context and what a
// submit checks and delivers.
func (r *interactiveRun) syncsGit() bool {
	return r.mode != nil && r.mode.WritesChanges()
}

// syncWorkspace takes the state of the guest repository into the chat's
// clone: the guest's new commits come as a bundle, which the host checks
// with fsck before it keeps any object of it, and chatHeadRef and chatWIPRef
// then name the guest's HEAD and its uncommitted changes. When the guest has
// nothing that the host does not have, only the refs move.
//
// The guest's index, HEAD and branches do not change. The commands run on
// the bare runner as the agent's user, so the objects they write stay usable
// by the agent's git.
func (r *interactiveRun) syncWorkspace(ctx context.Context, sb Sandbox) (sandbox.WorkspaceSnapshot, error) {
	// Two exports of one guest repository must not run at the same time,
	// because they share the export refs in the guest.
	r.syncMu.Lock()
	defer r.syncMu.Unlock()

	snap, err := sandbox.CaptureWorkspace(ctx, bareRunner(sb), sb.GetWorkingDir())
	if err != nil {
		return sandbox.WorkspaceSnapshot{}, err
	}
	if snap.Head == "" {
		return sandbox.WorkspaceSnapshot{}, errors.New("the guest repository has no commit")
	}
	maxBytes, err := r.s.guestGit.MaxExportBytes()
	if err != nil {
		return sandbox.WorkspaceSnapshot{}, err
	}

	// A sync that failed can leave its import refs. They must not count as
	// what this bundle brought.
	if err := deleteRefs(ctx, r.clonePath, chatImportPrefix); err != nil {
		return sandbox.WorkspaceSnapshot{}, err
	}

	f, err := os.CreateTemp(filepath.Dir(r.clonePath), ".sync-*.bundle")
	if err != nil {
		return sandbox.WorkspaceSnapshot{}, fmt.Errorf("prepare the bundle file: %w", err)
	}
	path := f.Name()
	defer os.Remove(path)
	empty, err := exportGuestCommits(ctx, sb, snap, r.guestKnownCommits(ctx), maxBytes, f)
	if cerr := f.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("write the bundle file: %w", cerr)
	}
	if err != nil {
		return sandbox.WorkspaceSnapshot{}, err
	}
	if !empty {
		// The bundle may name only the two refs an export writes, so a guest
		// cannot put any other ref into the clone.
		if err := gitscm.FetchBundle(ctx, r.clonePath, path, []string{"+refs/kvarn/export/*:" + chatImportPrefix + "*"},
			gitscm.AllowRefs(guestExportHeadRef, guestExportWIPRef)); err != nil {
			return sandbox.WorkspaceSnapshot{}, err
		}
	}
	// The bundle leaves out a commit the host has already, so the result is
	// checked in the clone and not in the bundle.
	for _, sha := range []string{snap.Head, snap.WIP} {
		if sha == "" {
			continue
		}
		if _, err := gitscm.ResolveRef(ctx, r.clonePath, sha); err != nil {
			return sandbox.WorkspaceSnapshot{}, fmt.Errorf("the host does not have the guest's commit %s after the transfer", sha)
		}
	}
	if err := verifyGuestSnapshot(ctx, r.clonePath, snap, r.guestKnownCommits(ctx)); err != nil {
		return sandbox.WorkspaceSnapshot{}, err
	}
	if err := setChatRefs(ctx, r.clonePath, snap.Head, snap.WIP); err != nil {
		return sandbox.WorkspaceSnapshot{}, err
	}
	return snap, nil
}

// verifyGuestSnapshot checks what the guest says its workspace is, after
// the transfer put the commits into clonePath. The guest is not trusted, and
// the host keeps its claim as the chat's head and pushes it later:
//
//   - The WIP commit must have exactly one parent, the head, because the
//     host commits its tree on top of the head.
//   - The head must be the head that the bundle brought, or a commit that
//     known (the commits that this chat gave the guest or got from it)
//     reaches. Else a guest could name any other commit that the clone
//     happens to hold, such as a branch that it may not see.
func verifyGuestSnapshot(ctx context.Context, clonePath string, snap sandbox.WorkspaceSnapshot, known []string) error {
	if snap.WIP != "" {
		out, err := gitscm.Run(ctx, gitscm.Cmd{
			Dir:      clonePath,
			Sub:      "rev-list",
			Flags:    []string{"--parents", "-n", "1"},
			Operands: []string{snap.WIP},
		})
		if err != nil {
			return fmt.Errorf("read the parents of the guest's uncommitted changes: %w", err)
		}
		if fields := strings.Fields(out); len(fields) != 2 || fields[1] != snap.Head {
			return fmt.Errorf("the guest's commit of uncommitted changes %s does not have the head %s as its only parent", shortSHA(snap.WIP), shortSHA(snap.Head))
		}
	}
	if bundled, err := gitscm.ResolveRef(ctx, clonePath, chatImportPrefix+"head"); err == nil {
		if bundled != snap.Head {
			return fmt.Errorf("the guest's bundle names the head %s, but the guest said %s", shortSHA(bundled), shortSHA(snap.Head))
		}
		return nil
	}
	for _, sha := range known {
		if ok, err := gitscm.IsAncestor(ctx, clonePath, snap.Head, sha); err == nil && ok {
			return nil
		}
	}
	return fmt.Errorf("the guest's head %s is not a commit of this chat", shortSHA(snap.Head))
}

// setChatRefs points chatHeadRef at head and chatWIPRef at wip, or removes
// chatWIPRef when wip is empty. The refs of the last import go too. All of
// it is one transaction, so the two refs never name different states.
func setChatRefs(ctx context.Context, clonePath, head, wip string) error {
	var in strings.Builder
	in.WriteString("update " + chatHeadRef + " " + head + "\n")
	if wip != "" {
		in.WriteString("update " + chatWIPRef + " " + wip + "\n")
	}
	refs, err := gitscm.Run(ctx, gitscm.Cmd{
		Dir:      clonePath,
		Sub:      "for-each-ref",
		Flags:    []string{"--format=%(refname)"},
		Operands: []string{chatImportPrefix, chatWIPRef},
	})
	if err != nil {
		return fmt.Errorf("list the chat's refs: %w", err)
	}
	for _, ref := range strings.Split(refs, "\n") {
		if ref = strings.TrimSpace(ref); ref == "" || (ref == chatWIPRef && wip != "") {
			continue
		}
		in.WriteString("delete " + ref + "\n")
	}
	if _, err := gitscm.Run(ctx, gitscm.Cmd{
		Dir:   clonePath,
		Sub:   "update-ref",
		Flags: []string{"--stdin"},
		Stdin: in.String(),
	}); err != nil {
		return fmt.Errorf("record the guest's head: %w", err)
	}
	return nil
}

// setStoredRefs points storedHeadRef at head and storedWIPRef at wip, or
// removes storedWIPRef when wip is empty, in one transaction.
func setStoredRefs(ctx context.Context, clonePath, head, wip string) error {
	in := "update " + storedHeadRef + " " + head + "\n"
	if wip != "" {
		in += "update " + storedWIPRef + " " + wip + "\n"
	} else {
		in += "delete " + storedWIPRef + "\n"
	}
	if _, err := gitscm.Run(ctx, gitscm.Cmd{Dir: clonePath, Sub: "update-ref", Flags: []string{"--stdin"}, Stdin: in}); err != nil {
		return fmt.Errorf("record the stored head: %w", err)
	}
	return nil
}

// deleteRefs deletes every ref under prefix in clonePath.
func deleteRefs(ctx context.Context, clonePath, prefix string) error {
	refs, err := gitscm.Run(ctx, gitscm.Cmd{
		Dir:      clonePath,
		Sub:      "for-each-ref",
		Flags:    []string{"--format=%(refname)"},
		Operands: []string{prefix},
	})
	if err != nil {
		return fmt.Errorf("list the refs under %s: %w", prefix, err)
	}
	var in strings.Builder
	for _, ref := range strings.Split(refs, "\n") {
		if ref = strings.TrimSpace(ref); ref != "" {
			in.WriteString("delete " + ref + "\n")
		}
	}
	if in.Len() == 0 {
		return nil
	}
	if _, err := gitscm.Run(ctx, gitscm.Cmd{Dir: clonePath, Sub: "update-ref", Flags: []string{"--stdin"}, Stdin: in.String()}); err != nil {
		return fmt.Errorf("delete the refs under %s: %w", prefix, err)
	}
	return nil
}

// guestKnownCommits are the commits that the host knows the guest can have:
// the guest's last known head, the commits the host gave it or delivered,
// the base commit and the branches its git endpoint serves. An export leaves
// out every commit that they reach. One that the guest does not have is
// dropped in the guest.
func (r *interactiveRun) guestKnownCommits(ctx context.Context) []string {
	r.mu.Lock()
	candidates := []string{r.head, r.baseCommit}
	r.mu.Unlock()
	for _, ref := range []string{chatHeadRef, submittedRef, submittingRef} {
		if sha, err := gitscm.ResolveRef(ctx, r.clonePath, ref); err == nil {
			candidates = append(candidates, sha)
		}
	}
	candidates = append(candidates, r.originTips(ctx)...)
	return uniqueCommits(candidates)
}

// originTips are the tips of the branches that the chat's git endpoint
// serves as origin.
func (r *interactiveRun) originTips(ctx context.Context) []string {
	tips, err := namespaceTips(ctx, r.clonePath)
	if err != nil {
		r.log.Warn("could not read the branches served to the guest", "error", err)
		return nil
	}
	out := make([]string, 0, len(tips))
	for _, sha := range tips {
		out = append(out, sha)
	}
	return out
}

// uniqueCommits drops empty and repeated entries and keeps the order.
func uniqueCommits(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, sha := range in {
		if sha != "" && !seen[sha] {
			seen[sha] = true
			out = append(out, sha)
		}
	}
	return out
}

// legacyHead is the head of a chat whose stored state names none: the last
// submitted commit, else the base commit. Its checkpoints were flat commits
// that held the workspace, and the guest made no commits of its own.
func (r *interactiveRun) legacyHead(ctx context.Context) string {
	if sha, err := gitscm.ResolveRef(ctx, r.clonePath, submittedRef); err == nil {
		return sha
	}
	return r.baseCommit
}

// currentHead returns the guest's head and its WIP commit, or "" for the WIP
// when the workspace is clean.
func (r *interactiveRun) currentHead() (head, wip string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.checkpoint != r.head {
		wip = r.checkpoint
	}
	return r.head, wip
}

// adoptHostCommit puts a commit that the host made from the guest's worktree
// into the guest's history: a submit's squash commit, or its commit of the
// changes that the agent left. The commit goes into the guest as a bundle,
// and the guest's branch moves onto it. Its tree is the guest's worktree, so
// the worktree does not change and nothing is left to commit. The result is
// stored at once, so a cold resume also starts from the commit.
func (r *interactiveRun) adoptHostCommit(ctx context.Context, sb Sandbox, commit string) error {
	if err := r.giveCommit(ctx, sb, commit); err != nil {
		return err
	}
	return r.adoptGivenCommit(ctx, sb, commit)
}

// adoptGivenCommit moves the guest's branch onto commit, which the guest has
// already, and stores the result. See adoptHostCommit.
func (r *interactiveRun) adoptGivenCommit(ctx context.Context, sb Sandbox, commit string) error {
	if err := sandbox.AdoptCommit(ctx, bareRunner(sb), sb.GetWorkingDir(), commit); err != nil {
		return err
	}
	if err := setChatRefs(ctx, r.clonePath, commit, ""); err != nil {
		return err
	}
	r.mu.Lock()
	r.head, r.checkpoint = commit, commit
	r.mu.Unlock()
	if _, err := r.persist(ctx, "kvarn: checkpoint after submit"); err != nil {
		return fmt.Errorf("store the adopted commit: %w", err)
	}
	return nil
}

// giveBackDelivered handles a delivered commit that is not in the history
// of the guest's head because the guest never got it: the adoption after
// that submit failed. The guest gets the commit again. When the guest's
// workspace still has the tree of that commit, the guest also adopts it, and
// it reports true. Otherwise the agent can now merge it. A guest that has the
// commit gets nothing, because its agent rewrote the history.
func (r *interactiveRun) giveBackDelivered(ctx context.Context, sb Sandbox, commit string) (bool, error) {
	resp, err := bareRunner(sb).Exec(ctx, &v1.ExecRequest{
		Command:        "git",
		Args:           []string{"cat-file", "-e", commit + "^{commit}"},
		WorkingDir:     sb.GetWorkingDir(),
		TimeoutSeconds: guestStatusTimeout,
	})
	if err != nil {
		return false, fmt.Errorf("look for the commit in the guest: %w", err)
	}
	if resp.ExitCode == 0 {
		return false, nil
	}
	if resp.TimedOut {
		return false, errors.New("the guest did not answer whether it has the commit")
	}
	if err := r.giveCommit(ctx, sb, commit); err != nil {
		return false, err
	}
	workTree, err := gitscm.TreeOf(ctx, r.clonePath, r.currentCheckpoint())
	if err != nil {
		return false, err
	}
	commitTree, err := gitscm.TreeOf(ctx, r.clonePath, commit)
	if err != nil {
		return false, err
	}
	if workTree != commitTree {
		return false, nil
	}
	if err := r.adoptGivenCommit(ctx, sb, commit); err != nil {
		return false, err
	}
	return true, nil
}

// giveCommit copies a commit of the chat's clone into the guest repository
// as guestAdoptedRef.
func (r *interactiveRun) giveCommit(ctx context.Context, sb Sandbox, commit string) error {
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	dir, err := os.MkdirTemp(filepath.Dir(r.clonePath), ".adopt-")
	if err != nil {
		return fmt.Errorf("prepare the bundle file: %w", err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "adopt.bundle")
	var exclude []string
	for _, sha := range r.guestKnownCommits(ctx) {
		if sha != commit {
			exclude = append(exclude, sha)
		}
	}
	if err := gitscm.CreateBundle(ctx, r.clonePath, path, chatAdoptRef, commit, exclude); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("read the bundle file: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("read the bundle file: %w", err)
	}
	return importGuestCommits(ctx, sb, f, fi.Size(), []string{"+" + chatAdoptRef + ":" + guestAdoptedRef})
}

// guestStatus returns the short git status of the guest's workspace, for a
// commit reminder. When the guest does not answer, it lists the paths that
// the uncommitted changes touch, from the host clone.
func (r *interactiveRun) guestStatus(ctx context.Context, sb Sandbox) string {
	resp, err := bareRunner(sb).Exec(ctx, &v1.ExecRequest{
		Command:        "git",
		Args:           []string{"--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=normal"},
		WorkingDir:     sb.GetWorkingDir(),
		TimeoutSeconds: guestStatusTimeout,
		MaxOutputBytes: 64 << 10,
	})
	if err == nil && resp.ExitCode == 0 && !resp.TimedOut && strings.TrimSpace(resp.Stdout) != "" {
		return strings.TrimRight(resp.Stdout, "\n")
	}
	head, wip := r.currentHead()
	if wip == "" {
		return ""
	}
	paths, err := gitscm.ChangedPaths(ctx, r.clonePath, head, wip)
	if err != nil {
		return ""
	}
	return strings.Join(paths, "\n")
}

// commitPolicy is what the host accepts in the agent's commits: the
// project's trust options, with the configured commit author as the only
// identity unless other identities are allowed.
func (r *interactiveRun) commitPolicy() gitscm.CommitPolicy {
	p := gitscm.CommitPolicy{
		Identity: gitscm.CommitIdentity{Name: r.prBehavior.CommitAuthorName, Email: r.prBehavior.CommitAuthorEmail},
	}
	if r.git != nil {
		p.AllowSubmoduleChanges = r.git.policy.AllowSubmoduleChanges
		p.AllowOtherIdentities = r.git.policy.AllowOtherIdentities
	}
	return p
}

// checkAgentCommits checks the commits that the agent made since from, and
// the uncommitted changes that become a host commit at the submit. The
// branches that origin serves are excluded, so the commits of other people
// that a merge brings in are not checked against the chat's identity.
func (r *interactiveRun) checkAgentCommits(ctx context.Context, from string) ([]gitscm.CommitViolation, error) {
	head, wip := r.currentHead()
	exclude := append([]string{from}, r.originTips(ctx)...)
	policy := r.commitPolicy()
	violations, err := gitscm.CheckCommits(ctx, r.clonePath, head, exclude, policy)
	if err != nil {
		return nil, fmt.Errorf("check the agent's commits: %w", err)
	}
	if wip != "" {
		// The host commits these changes as the configured author, so only
		// their content is checked.
		wipPolicy := policy
		wipPolicy.AllowOtherIdentities = true
		more, err := gitscm.CheckCommits(ctx, r.clonePath, wip, []string{head}, wipPolicy)
		if err != nil {
			return nil, fmt.Errorf("check the uncommitted changes: %w", err)
		}
		for _, v := range more {
			v.Subject = "uncommitted changes"
			violations = append(violations, v)
		}
	}
	return violations, nil
}

// describeViolations lists violations one per line, for the agent and for
// the user.
func describeViolations(violations []gitscm.CommitViolation) string {
	var sb strings.Builder
	for _, v := range violations {
		fmt.Fprintf(&sb, "- %s %q: %s\n", shortSHA(v.Commit), v.Subject, v.Reason)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// shortSHA is the first 12 characters of a commit SHA.
func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// headBranchNotice tells an agent that commits that its chat has a pull
// request now, so the commits on that branch must not change.
func headBranchNotice(branch string) string {
	return fmt.Sprintf("[Automatic message from kvarn, not from the user. The submit opened a pull request from the branch %[1]s. "+
		"Run `git fetch origin` to see it as origin/%[1]s. Never amend, rebase, reset or otherwise rewrite the commits that are on origin/%[1]s: "+
		"the pull request holds them, and kvarn refuses a history that does not contain them.]", branch)
}

// rewrittenHistoryMessage asks the agent to put back a delivered commit
// that is no longer in the history of its HEAD.
func rewrittenHistoryMessage(missing string) string {
	return fmt.Sprintf("[Automatic message from kvarn, not from the user. The submit is stopped: the commit %s, which kvarn delivered before, "+
		"is no longer in the history of HEAD. The pull request holds that commit, so your history must contain it. "+
		"Put it back with git, for example with `git merge %s`, and keep your newer work. "+
		"Do not use force options, and do not amend, rebase or reset commits that are on origin. "+
		"Then end the turn with one short line about what you did.]", missing, missing)
}

// violationsMessage asks the agent to fix commits that the host refuses.
func violationsMessage(violations []gitscm.CommitViolation) string {
	return "[Automatic message from kvarn, not from the user. The submit is stopped: kvarn refuses these commits:\n\n" +
		describeViolations(violations) +
		"\n\nFix them with git. Change only commits that are not on origin yet: the listed commits and the commits after them. " +
		"Commits that are on origin must not change. Do not change user.name or user.email. " +
		"Then end the turn with one short line about what you did.]"
}

// fixCommitSentence goes after the text of a validation fix turn of an agent
// that commits.
const fixCommitSentence = "When the fix works, commit it with git."
