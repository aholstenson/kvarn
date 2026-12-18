package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/sandbox"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
)

// A run whose agent commits its own work in the guest, a chat or a batch
// run, delivers those commits. The host takes them out of the guest as a git
// bundle (syncGuestWork) into the run's clone, where two refs name what the
// guest has:
//
//   - workHeadRef is the guest's HEAD commit.
//   - workWIPRef is a commit on top of it whose tree is the whole worktree,
//     when the worktree has changes that are not committed. It does not exist
//     when the worktree is clean.
//
// The host checks the commits (checkGuestHistory) before a delivery, and the
// delivery pushes them as they are (readyCommits).
const (
	workHeadRef = "refs/kvarn/head"
	workWIPRef  = "refs/kvarn/wip"
	// guestExportHeadRef and guestExportWIPRef are the only refs that a
	// bundle from sandbox.ExportCommits names.
	guestExportHeadRef = "refs/kvarn/export/head"
	guestExportWIPRef  = "refs/kvarn/export/wip"
	// guestImportPrefix holds the refs that a bundle from the guest names,
	// for the time between the fetch and the checks.
	guestImportPrefix = "refs/kvarn/import/"
)

// leftoverCommitTitle is the title of the commit that the host makes of the
// changes that the agent did not commit before a delivery.
const leftoverCommitTitle = "Apply remaining agent changes"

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

// syncGuestWork takes the state of the guest repository into clonePath, the
// host clone of a chat or of a batch run: the guest's new commits come as a
// bundle, which the host checks with fsck before it keeps any object of it,
// and workHeadRef and workWIPRef then name the guest's HEAD and its
// uncommitted changes. When the guest has nothing that the host does not
// have, only the refs move. known gives the commits that the host knows the
// guest can have; the export leaves out what they reach.
//
// The guest's index, HEAD and branches do not change. The commands run on
// the bare runner as the agent's user, so the objects they write stay usable
// by the agent's git. Two calls for one guest repository must not run at the
// same time, because they share the export refs in the guest.
func (s *Service) syncGuestWork(ctx context.Context, sb Sandbox, clonePath string, known func(context.Context) []string) (sandbox.WorkspaceSnapshot, error) {
	snap, err := sandbox.CaptureWorkspace(ctx, bareRunner(sb), sb.GetWorkingDir())
	if err != nil {
		return sandbox.WorkspaceSnapshot{}, err
	}
	if snap.Head == "" {
		return sandbox.WorkspaceSnapshot{}, errors.New("the guest repository has no commit")
	}
	maxBytes, err := s.guestGit.MaxExportBytes()
	if err != nil {
		return sandbox.WorkspaceSnapshot{}, err
	}

	// A sync that failed can leave its import refs. They must not count as
	// what this bundle brought.
	if err := deleteRefs(ctx, clonePath, guestImportPrefix); err != nil {
		return sandbox.WorkspaceSnapshot{}, err
	}

	f, err := os.CreateTemp(filepath.Dir(clonePath), ".sync-*.bundle")
	if err != nil {
		return sandbox.WorkspaceSnapshot{}, fmt.Errorf("prepare the bundle file: %w", err)
	}
	path := f.Name()
	defer os.Remove(path)
	empty, err := exportGuestCommits(ctx, sb, snap, known(ctx), maxBytes, f)
	if cerr := f.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("write the bundle file: %w", cerr)
	}
	if err != nil {
		return sandbox.WorkspaceSnapshot{}, err
	}
	if !empty {
		// The bundle may name only the two refs an export writes, so a guest
		// cannot put any other ref into the clone.
		if err := gitscm.FetchBundle(ctx, clonePath, path, []string{"+refs/kvarn/export/*:" + guestImportPrefix + "*"},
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
		if _, err := gitscm.ResolveRef(ctx, clonePath, sha); err != nil {
			return sandbox.WorkspaceSnapshot{}, fmt.Errorf("the host does not have the guest's commit %s after the transfer", sha)
		}
	}
	if err := verifyGuestSnapshot(ctx, clonePath, snap, known(ctx)); err != nil {
		return sandbox.WorkspaceSnapshot{}, err
	}
	if err := setWorkRefs(ctx, clonePath, snap.Head, snap.WIP); err != nil {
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
//     known (the commits that the run gave the guest or got from it)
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
	if bundled, err := gitscm.ResolveRef(ctx, clonePath, guestImportPrefix+"head"); err == nil {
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
	return fmt.Errorf("the guest's head %s is not a commit of this run", shortSHA(snap.Head))
}

// setWorkRefs points workHeadRef at head and workWIPRef at wip, or removes
// workWIPRef when wip is empty. The refs of the last import go too. All of
// it is one transaction, so the two refs never name different states.
func setWorkRefs(ctx context.Context, clonePath, head, wip string) error {
	var in strings.Builder
	in.WriteString("update " + workHeadRef + " " + head + "\n")
	if wip != "" {
		in.WriteString("update " + workWIPRef + " " + wip + "\n")
	}
	refs, err := gitscm.Run(ctx, gitscm.Cmd{
		Dir:      clonePath,
		Sub:      "for-each-ref",
		Flags:    []string{"--format=%(refname)"},
		Operands: []string{guestImportPrefix, workWIPRef},
	})
	if err != nil {
		return fmt.Errorf("list the chat's refs: %w", err)
	}
	for _, ref := range strings.Split(refs, "\n") {
		if ref = strings.TrimSpace(ref); ref == "" || (ref == workWIPRef && wip != "") {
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

// originTipsIn are the tips of the branches that the git endpoint of the
// run with clonePath serves as origin.
func originTipsIn(ctx context.Context, clonePath string, log *slog.Logger) []string {
	tips, err := namespaceTips(ctx, clonePath)
	if err != nil {
		log.Warn("could not read the branches served to the guest", "error", err)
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

// commitPolicyFor is what the host accepts in the agent's commits: the
// project's trust options from the run's git endpoint, with the configured
// commit author as the only identity unless other identities are allowed.
func commitPolicyFor(behavior forgeconfig.Behavior, remote *gitRemote) gitscm.CommitPolicy {
	p := gitscm.CommitPolicy{
		Identity: gitscm.CommitIdentity{Name: behavior.CommitAuthorName, Email: behavior.CommitAuthorEmail},
	}
	if remote != nil {
		p.AllowSubmoduleChanges = remote.policy.AllowSubmoduleChanges
		p.AllowOtherIdentities = remote.policy.AllowOtherIdentities
	}
	return p
}

// checkGuestCommits checks the commits from head back to from, and wip: the
// uncommitted changes that become a host commit at the delivery. tips are
// the branches that origin serves. They are excluded, so the commits of
// other people that a merge brings in are not checked against the run's
// identity.
func checkGuestCommits(ctx context.Context, clonePath, from, head, wip string, tips []string, policy gitscm.CommitPolicy) ([]gitscm.CommitViolation, error) {
	exclude := append([]string{from}, tips...)
	violations, err := gitscm.CheckCommits(ctx, clonePath, head, exclude, policy)
	if err != nil {
		return nil, fmt.Errorf("check the agent's commits: %w", err)
	}
	if wip != "" {
		// The host commits these changes as the configured author, so only
		// their content is checked.
		wipPolicy := policy
		wipPolicy.AllowOtherIdentities = true
		more, err := gitscm.CheckCommits(ctx, clonePath, wip, []string{head}, wipPolicy)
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

// fixCommitSentence goes after the text of a validation fix of an agent that
// commits.
const fixCommitSentence = "When the fix works, commit it with git."

// historyFixes records which kinds of history problem a delivery already
// gave the agent a fix for. Each kind gets one. regiven records that a chat's
// submit already tried to give the guest a delivered commit again.
type historyFixes struct {
	history, commits, unfinished, regiven bool
}

// unfinishedOperation is a git operation that the agent started in the
// guest and did not finish, as the last sync found it. Nothing is delivered
// while one is in progress: the uncommitted changes would become the host's
// leftover commit, and for a merge that commit would hold all the changes
// of the merged branch as if the agent had made them.
type unfinishedOperation struct {
	op      sandbox.GitOperation
	commits []string
}

// operationOf is the unfinished operation of snap.
func operationOf(snap sandbox.WorkspaceSnapshot) unfinishedOperation {
	return unfinishedOperation{op: snap.Operation, commits: snap.OperationCommits}
}

// inProgress reports whether an operation is in progress.
func (u unfinishedOperation) inProgress() bool {
	return u.op != sandbox.OperationNone
}

// describe names the operation and its commits for the agent and the user,
// for example "a merge of origin/develop (0123456789ab) is not committed".
// A commit that is the tip of a branch that origin serves is named by that
// branch.
func (u unfinishedOperation) describe(ctx context.Context, clonePath string, log *slog.Logger) string {
	branches := map[string]string{}
	if len(u.commits) > 0 {
		tips, err := namespaceTips(ctx, clonePath)
		if err != nil {
			log.Warn("could not read the branches served to the guest", "error", err)
		}
		for b, sha := range tips {
			if cur, ok := branches[sha]; !ok || b < cur {
				branches[sha] = b
			}
		}
	}
	names := make([]string, 0, len(u.commits))
	for _, sha := range u.commits {
		if b, ok := branches[sha]; ok {
			names = append(names, fmt.Sprintf("origin/%s (%s)", b, shortSHA(sha)))
		} else {
			names = append(names, shortSHA(sha))
		}
	}
	of := ""
	if len(names) > 0 {
		of = " of " + strings.Join(names, ", ")
	}
	switch u.op {
	case sandbox.OperationMerge:
		return "a merge" + of + " is not committed"
	case sandbox.OperationCherryPick:
		return "a cherry-pick" + of + " is not finished"
	case sandbox.OperationRevert:
		return "a revert" + of + " is not finished"
	case sandbox.OperationAm:
		return "a git am is not finished"
	default:
		return "a rebase is not finished"
	}
}

// howToFinish tells the agent how to finish or stop the operation.
func (u unfinishedOperation) howToFinish() string {
	switch u.op {
	case sandbox.OperationMerge:
		return "Resolve every conflict and remove the conflict markers, run the build and the tests, stage the files by name " +
			"and commit the merge with `git commit --no-edit`. If you do not want the merge, run `git merge --abort`. " +
			"Do not commit the merged changes as an ordinary commit."
	case sandbox.OperationCherryPick:
		return "Resolve the conflicts, stage the files by name and run `git cherry-pick --continue`, " +
			"or run `git cherry-pick --abort` if you do not want it."
	case sandbox.OperationRevert:
		return "Resolve the conflicts, stage the files by name and run `git revert --continue`, " +
			"or run `git revert --abort` if you do not want it."
	case sandbox.OperationAm:
		return "Resolve the conflicts, stage the files by name and run `git am --continue`, or run `git am --abort`."
	default:
		return "Run `git rebase --abort`, or resolve the conflicts, stage the files by name and run `git rebase --continue`. " +
			"Do not rebase commits that are on origin."
	}
}

// checkGuestHistory checks the agent's history before a delivery: head must
// contain from, the commit that the forge has (the commit the run started
// from, or a chat's last submit), and the new commits must pass the commit
// checks. contains is false when head does not contain from; the commits
// are then not checked.
func checkGuestHistory(ctx context.Context, clonePath, from, head, wip string, tips []string, policy gitscm.CommitPolicy) (contains bool, violations []gitscm.CommitViolation, err error) {
	contains, err = gitscm.IsAncestor(ctx, clonePath, from, head)
	if err != nil {
		return false, nil, fmt.Errorf("compare with the delivered history: %w", err)
	}
	if !contains {
		return false, nil, nil
	}
	violations, err = checkGuestCommits(ctx, clonePath, from, head, wip, tips, policy)
	return true, violations, err
}

// readyCommits is work that the agent committed in the guest, as the host
// has it in a clone after syncGuestWork.
type readyCommits struct {
	// from is the commit that the forge has: the commit the run started
	// from, or a chat's last submit.
	from string
	// head is the guest's HEAD commit, and checkpoint the commit whose tree
	// is the guest's workspace: the WIP commit, or head when it is clean.
	head, checkpoint string
}

// prepare makes repoDir ready for a delivery of the work and fills in what
// req delivers. The agent's own commits are delivered as they are, with one
// host commit on top for the changes that the agent did not commit. Without
// any commits of the agent, the delivery makes one squash commit of the
// workspace from from.
//
// HEAD of repoDir is detached at what the delivery commits onto. The
// delivery commits the checkpoint's tree from objects only
// (gitscm.CommitTree), and repoDir needs no checkout, so no host git config,
// .gitattributes filter, end-of-line conversion or .gitignore rule acts on
// the guest's content.
func (c readyCommits) prepare(ctx context.Context, repoDir string, req *deliveryRequest) error {
	own := c.head != c.from
	tip := c.from
	if own {
		tip = c.head
	}
	if err := gitscm.DetachHead(ctx, repoDir, tip); err != nil {
		return fmt.Errorf("prepare the delivery: %w", err)
	}
	req.sandbox = &commitChanges{repoDir: repoDir, from: c.from, to: c.checkpoint}
	req.ownCommits = own
	req.commitTree = c.checkpoint
	if own && c.checkpoint == c.head {
		onlyMerges, err := gitscm.OnlyMerges(ctx, repoDir, c.from, c.head)
		if err != nil {
			return fmt.Errorf("prepare the delivery: %w", err)
		}
		req.onlyMerges = onlyMerges
	}
	return nil
}

// checkDeliveredTree makes sure that the commit a delivery pushes holds the
// work that passed the checks: its tree must be validatedTree. A
// difference means that something changed the work after the checks, and
// that work must not reach the forge unchecked.
func checkDeliveredTree(ctx context.Context, repoDir, commit, validatedTree string) error {
	tree, err := gitscm.TreeOf(ctx, repoDir, commit)
	if err != nil {
		return fmt.Errorf("read the commit to deliver: %w", err)
	}
	if tree != validatedTree {
		return fmt.Errorf("the commit to deliver (%s) does not hold the work that passed validation (tree %s, want %s)",
			shortSHA(commit), shortSHA(tree), shortSHA(validatedTree))
	}
	return nil
}

// commitChanges is the change between two commits of a delivery clone. The
// delivery commits the tree of the newer commit from objects.
type commitChanges struct {
	repoDir  string
	from, to string
}

func (c *commitChanges) ChangedFiles(ctx context.Context) ([]string, error) {
	return gitscm.ChangedPaths(ctx, c.repoDir, c.from, c.to)
}
