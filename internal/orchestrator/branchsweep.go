package orchestrator

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"

	"github.com/aholstenson/kvarn/internal/forge"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
)

var (
	// branchSweepFirstDelay is the wait before the first sweep after
	// startup. The sweep talks to every forge with a stale branch, which is
	// not work a starting host should do before it serves requests.
	branchSweepFirstDelay = time.Minute
	// branchSweepInterval is the wait between sweeps. Records are days old
	// before they are due, so an hour late costs nothing.
	branchSweepInterval = time.Hour
	// branchSweepTimeout bounds the work on one record, so one forge that
	// does not answer cannot hold up the records of the others.
	branchSweepTimeout = 2 * time.Minute
)

// recordAbandonedBranch stores the branch of a delivery that ended without a
// pull request after its push, so the sweep can delete the branch from the
// forge later. The record does not depend on the session or its clone,
// because the branch stays on the forge after both are gone.
//
// A delivery onto an existing pull request leaves nothing behind: its branch
// belongs to that pull request. A pull request that was opened but never
// recorded, because the answer to the create was lost, keeps its branch too:
// the sweep looks for it before it deletes.
func (s *Service) recordAbandonedBranch(plan *deliveryPlan, res attemptResult) {
	if res != attemptFailed && res != attemptCancelled {
		return
	}
	push := plan.Push
	if push == nil || !plan.Progress.Pushed || push.PRRef != "" || plan.Progress.PRRef != "" {
		return
	}
	if s.sessionMgr == nil {
		return
	}
	err := s.sessionMgr.SaveAbandonedBranch(context.Background(), &session.AbandonedBranch{
		Project:   plan.Project,
		Branch:    push.Branch,
		SessionID: plan.SessionID,
		Commit:    push.Commit,
	})
	if err != nil {
		slog.Warn("could not record the branch the delivery left on the forge; it stays there",
			"session_id", plan.SessionID, "project", plan.Project, "branch", push.Branch, "error", err)
	}
}

// startBranchSweep starts the loop that deletes abandoned branches older than
// retention from the forge, for the life of the service. A retention of zero
// or less turns the sweep off; the records are kept for when it is on again.
func (s *Service) startBranchSweep(retention time.Duration) {
	if retention <= 0 || s.sessionMgr == nil {
		return
	}
	go func() {
		wait := branchSweepFirstDelay
		for {
			timer := time.NewTimer(wait)
			select {
			case <-s.shutdownCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			s.sweepAbandonedBranches(s.shutdownCtx, time.Now().Add(-retention))
			wait = branchSweepInterval
		}
	}()
}

// sweepAbandonedBranches settles every record abandoned before cutoff.
func (s *Service) sweepAbandonedBranches(ctx context.Context, cutoff time.Time) {
	rows, err := s.sessionMgr.ListAbandonedBranches(ctx, cutoff)
	if err != nil {
		slog.Warn("could not list abandoned branches", "error", err)
		return
	}
	for _, b := range rows {
		if ctx.Err() != nil {
			return
		}
		rctx, cancel := context.WithTimeout(ctx, branchSweepTimeout)
		keep := s.collectAbandonedBranch(rctx, b)
		cancel()
		if keep || ctx.Err() != nil {
			continue
		}
		if err := s.sessionMgr.DeleteAbandonedBranch(context.Background(), b.Project, b.Branch); err != nil {
			slog.Warn("could not remove the abandoned branch record", "project", b.Project, "branch", b.Branch, "error", err)
		}
	}
}

// collectAbandonedBranch deletes one abandoned branch from the forge when
// that is safe, and reports whether the record must stay for the next sweep.
//
// Only a failure that a later sweep can get past keeps the record. Every
// other outcome removes it, also the ones that keep the branch: a branch
// that moved or that a pull request uses belongs to a person now, and a
// project or forge that does not resolve will not resolve on its own.
func (s *Service) collectAbandonedBranch(ctx context.Context, b *session.AbandonedBranch) (keepRecord bool) {
	log := slog.With("project", b.Project, "branch", b.Branch, "session_id", b.SessionID)
	if s.projectStore == nil {
		log.Warn("keeping the abandoned branch on the forge: there is no project store")
		return false
	}
	proj, err := s.projectStore.Get(ctx, b.Project)
	if err != nil {
		log.Warn("keeping the abandoned branch on the forge: the project no longer resolves", "error", err)
		return false
	}
	fr, err := s.resolveForge(ctx, proj)
	if err != nil {
		if reachFailure(err) {
			log.Warn("could not resolve the forge for an abandoned branch; trying again later", "error", err)
			return true
		}
		log.Warn("keeping the abandoned branch on the forge: the forge no longer resolves", "error", err)
		return false
	}
	if fr.impl == nil {
		log.Warn("keeping the abandoned branch on the forge: the project has no forge")
		return false
	}

	inUse, err := s.branchHasOpenPullRequest(ctx, fr, b.Branch)
	switch {
	case err != nil && forge.IsTransient(err):
		log.Warn("could not look for a pull request of an abandoned branch; trying again later", "error", err)
		return true
	case err != nil:
		log.Warn("keeping the abandoned branch on the forge: cannot tell whether a pull request uses it", "error", err)
		return false
	case inUse:
		log.Info("keeping the abandoned branch on the forge: an open pull request uses it")
		return false
	}

	result, err := gitscm.DeleteRemoteBranch(ctx, gitscm.DeleteRemoteBranchOpts{
		RemoteURL:   fr.cloneURL,
		Branch:      b.Branch,
		Commit:      b.Commit,
		Credentials: fr.creds,
	})
	if err != nil {
		if gitscm.IsTransientPushError(err) {
			log.Warn("could not delete the abandoned branch; trying again later", "error", err)
			return true
		}
		log.Warn("keeping the abandoned branch on the forge: the forge refused the delete", "error", err)
		return false
	}
	switch result {
	case gitscm.RemoteBranchDeleted:
		log.Info("deleted an abandoned branch from the forge", "commit", b.Commit, "abandoned_at", b.AbandonedAt)
	case gitscm.RemoteBranchGone:
		log.Info("the abandoned branch is already gone from the forge")
	case gitscm.RemoteBranchMoved:
		log.Info("keeping the abandoned branch on the forge: somebody pushed to it", "commit", b.Commit)
	}
	return false
}

// branchHasOpenPullRequest reports whether an open pull request has branch as
// its head. A forge that has no pull requests at all answers no.
func (s *Service) branchHasOpenPullRequest(ctx context.Context, fr *resolvedForge, branch string) (bool, error) {
	pr, err := fr.impl.FindPullRequest(ctx, forge.FindPROpts{
		RepoURL:     fr.cloneURL,
		HeadBranch:  branch,
		Credentials: fr.creds,
	})
	if errors.Is(err, errors.ErrUnsupported) {
		return false, nil
	}
	if err != nil || pr == nil {
		return false, err
	}
	details, err := fr.impl.GetPullRequest(ctx, forge.GetPROpts{
		RepoURL:     fr.cloneURL,
		PRRef:       pr.Ref,
		Credentials: fr.creds,
	})
	if err != nil {
		return false, err
	}
	return details.State == "open", nil
}

// reachFailure reports whether err is a failure to reach a forge, or a forge
// that answered that it cannot serve now. Resolving a forge also reads
// configuration, and an error from that is not repaired by waiting, so
// forge.IsTransient alone, which takes every unknown error as transient, is
// too wide here.
func reachFailure(err error) bool {
	var apiErr *forge.APIError
	var netErr net.Error
	if !errors.As(err, &apiErr) && !errors.As(err, &netErr) {
		return false
	}
	return forge.IsTransient(err)
}
