package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/sandbox"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
)

// A chat keeps the guest's own git history, in every mode. At the end of each
// turn the host takes the guest's new commits into the chat's clone (see
// syncGuestWork), and workHeadRef and workWIPRef name what the guest has.
//
// The run's checkpoint is the WIP commit, or the head when there is none, so
// its tree is always the guest's workspace. The clone's HEAD names the commit
// that the newest cold boot shipped into its VM, and a cold resume moves it
// to the head before it ships the clone again. The clone's index and
// worktree stay at the checkout of the first boot: the host never checks out
// a guest's commit, and nothing reads them.
const (
	// storedHeadRef and storedWIPRef name the head and the WIP commit that
	// the stored conversation names. A sync moves workHeadRef and workWIPRef
	// before the conversation is stored, so without these refs the commits
	// that the stored conversation names would have no ref between the two
	// writes, and a git gc could delete them. They move only after the
	// conversation is stored.
	storedHeadRef = "refs/kvarn/stored/head"
	storedWIPRef  = "refs/kvarn/stored/wip"
	// chatAdoptRef names, while a bundle for the guest is written, a commit
	// that the host made from the guest's worktree.
	chatAdoptRef = "refs/kvarn/adopt"
	// guestAdoptedRef is where the guest gets that commit. It is under
	// refs/remotes, so the agent sees it as a commit from outside, and not
	// under refs/remotes/origin, so a `git fetch --prune origin` keeps it.
	guestAdoptedRef = "refs/remotes/kvarn/submitted"
)

// guestStatusTimeout bounds the git status that a commit reminder shows, in
// seconds.
const guestStatusTimeout = 30

// syncsGit reports whether the chat's agent commits its own work with git: a
// chat in a mode that writes changes. Every chat syncs the guest's git state
// at the end of a turn; this decides the agent's git context and what a
// submit checks and delivers.
func (r *interactiveRun) syncsGit() bool {
	return r.mode != nil && r.mode.WritesChanges()
}

// syncWorkspace takes the state of the guest repository into the chat's
// clone. See syncGuestWork.
func (r *interactiveRun) syncWorkspace(ctx context.Context, sb Sandbox) (sandbox.WorkspaceSnapshot, error) {
	// Two exports of one guest repository must not run at the same time,
	// because they share the export refs in the guest.
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	snap, err := r.s.syncGuestWork(ctx, sb, r.clonePath, r.guestKnownCommits)
	if err != nil {
		return snap, err
	}
	r.mu.Lock()
	r.operation = operationOf(snap)
	r.mu.Unlock()
	return snap, nil
}

// currentOperation returns the git operation that the last sync found in
// progress in the guest.
func (r *interactiveRun) currentOperation() unfinishedOperation {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.operation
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

// guestKnownCommits are the commits that the host knows the guest can have:
// the guest's last known head, the commits the host gave it or delivered,
// the base commit and the branches its git endpoint serves. An export leaves
// out every commit that they reach. One that the guest does not have is
// dropped in the guest.
func (r *interactiveRun) guestKnownCommits(ctx context.Context) []string {
	r.mu.Lock()
	candidates := []string{r.head, r.baseCommit}
	r.mu.Unlock()
	for _, ref := range []string{workHeadRef, submittedRef, submittingRef} {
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
	return originTipsIn(ctx, r.clonePath, r.log)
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
	if err := setWorkRefs(ctx, r.clonePath, commit, ""); err != nil {
		return err
	}
	r.mu.Lock()
	r.head, r.checkpoint = commit, commit
	r.mu.Unlock()
	if _, err := r.persist(ctx); err != nil {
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

// checkAgentCommits checks the commits that the agent made since from, and
// the uncommitted changes that become a host commit at the submit. See
// checkGuestCommits.
func (r *interactiveRun) checkAgentCommits(ctx context.Context, from string) ([]gitscm.CommitViolation, error) {
	head, wip := r.currentHead()
	return checkGuestCommits(ctx, r.clonePath, from, head, wip, r.originTips(ctx), commitPolicyFor(r.prBehavior, r.git))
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

// unfinishedMessage asks the agent to finish or stop a git operation that
// is in progress. what is the operation's description.
func unfinishedMessage(what string, u unfinishedOperation) string {
	return "[Automatic message from kvarn, not from the user. The submit is stopped: in your workspace " + what + ". " +
		u.howToFinish() + " Then end the turn with one short line about what you did.]"
}

// violationsMessage asks the agent to fix commits that the host refuses.
func violationsMessage(violations []gitscm.CommitViolation) string {
	return "[Automatic message from kvarn, not from the user. The submit is stopped: kvarn refuses these commits:\n\n" +
		describeViolations(violations) +
		"\n\nFix them with git. Change only commits that are not on origin yet: the listed commits and the commits after them. " +
		"Commits that are on origin must not change. Do not change user.name or user.email. " +
		"Then end the turn with one short line about what you did.]"
}
