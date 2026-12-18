package orchestrator

import (
	"context"

	"github.com/aholstenson/kvarn/internal/agent"
)

// chatHeadBranch reads the head branch of the chat's pull request from the
// session record, as submitBase does, or "" when the chat has none yet.
func (r *interactiveRun) chatHeadBranch(ctx context.Context) (string, error) {
	sess, err := r.s.sessionMgr.Get(ctx, r.id)
	if err != nil {
		return "", err
	}
	if sess.PRRef != "" && sess.HeadBranch != "" {
		return sess.HeadBranch, nil
	}
	if r.spec.pr != nil {
		return r.spec.pr.headBranch, nil
	}
	return "", nil
}

// headBranchNews returns the head branch of the chat's pull request from the
// session record, for an agent that commits, or "" when there is none or it
// cannot be read. The caller compares it with convHeadBranch: a submit can
// open a pull request after the conversation started, and the agent must
// then learn the branch whose commits it must not rewrite. The record is
// durable, so no news is lost when the process stops: a conversation that is
// restored gets the branch in its system prompt and needs no notice.
func (r *interactiveRun) headBranchNews() string {
	if !r.syncsGit() {
		return ""
	}
	branch, err := r.chatHeadBranch(r.termCtx)
	if err != nil {
		r.log.Warn("could not read the chat's head branch", "error", err)
		return ""
	}
	return branch
}

// initGitRemote makes the chat's git endpoint. The clone path must be final.
func (r *interactiveRun) initGitRemote() {
	r.git = r.s.newGitRemote(r.ctx, r.spec, r.clonePath, r.chatHeadBranch, r.log)
}

// gitWork describes the chat's branches to an agent that commits, or is nil
// when the chat's mode does not write changes.
func (r *interactiveRun) gitWork() *agent.GitWork {
	if r.mode == nil || !r.mode.WritesChanges() {
		return nil
	}
	head, err := r.chatHeadBranch(r.termCtx)
	if err != nil {
		r.log.Warn("could not read the chat's head branch", "error", err)
	}
	return &agent.GitWork{
		BaseBranch:    r.spec.baseBranch,
		HeadBranch:    head,
		RecentCommits: recentSubjects(r.termCtx, r.clonePath, r.spec.baseBranch, r.baseCommit, r.log),
	}
}
