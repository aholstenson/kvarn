package orchestrator

import (
	"context"
	"fmt"

	"connectrpc.com/connect/v2"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/agent/cost"
	"github.com/aholstenson/kvarn/internal/config/limits"
	"github.com/aholstenson/kvarn/internal/observability/reqid"
	"github.com/aholstenson/kvarn/internal/session"
)

// RaiseSessionBudget sets the session total of an interactive session. The
// caller is authorized like every other interactive session RPC before the
// request is looked at further.
//
// The new total goes to the live run first and to the store after, so a
// message sent as soon as this returns finds the raised budget. A session
// without a run in this process, such as a suspended one after a restart,
// only has the total stored; its run reads it when it is restored.
//
// A value below the current total is accepted while it is above the spend:
// a client can lower the budget of a session as well as raise it.
func (s *Service) RaiseSessionBudget(ctx context.Context, req *v1.RaiseSessionBudgetRequest) (*v1.RaiseSessionBudgetResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceRaiseSessionBudgetProcedure
	sess, err := s.interactiveSession(ctx, req.SessionId, procedure)
	if err != nil {
		return nil, err
	}
	if sess.State.IsTerminal() {
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s has already finished (%s)", sess.ID, sess.State)
	}

	// A restore reads the stored total once, so no restore may run between
	// the look for a live run and the write to the store.
	s.restoreMu.Lock()
	defer s.restoreMu.Unlock()
	s.budgetMu.Lock()
	defer s.budgetMu.Unlock()

	// Read again: an earlier raise may have changed the total since.
	sess, err = s.sessionMgr.Get(ctx, sess.ID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}

	run := s.interactiveRunFor(sess.ID)
	var tracker *cost.Tracker
	var lim limits.Interactive
	if run != nil {
		run.mu.Lock()
		tracker = run.tracker
		if tracker != nil {
			lim = run.costLimits
		}
		run.mu.Unlock()
	}

	var current, spent float64
	if tracker != nil {
		current, spent = tracker.Limit().MaxUSD, tracker.Snapshot().TotalUSD
	} else {
		lim, err = s.sessionBudget(ctx, sess)
		if err != nil {
			return nil, err
		}
		current, spent = lim.MaxCostUSD, sess.Cost.TotalUSD
	}
	ceiling := lim.MaxCostCeilingUSD
	if err := limits.ValidateRaise(req.MaxUsd, spent, ceiling); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}

	turn := 0
	if run != nil {
		run.mu.Lock()
		if run.tracker == nil {
			run.pendingMaxUSD = req.MaxUsd
		}
		run.mu.Unlock()
		if tracker != nil {
			tracker.SetMaxUSD(req.MaxUsd)
		}
		turn = run.currentTurn()
	}

	err = s.sessionMgr.RaiseBudget(ctx, sess.ID, session.BudgetRaise{
		MaxUSD:      req.MaxUsd,
		PreviousUSD: current,
		SpentUSD:    spent,
		CeilingUSD:  ceiling,
		Turn:        turn,
		KeyID:       callerKeyID(ctx),
	})
	if err != nil {
		// The store keeps the old total, so the live run goes back to it too.
		if tracker != nil {
			tracker.SetMaxUSD(current)
		}
		if run != nil {
			run.mu.Lock()
			if run.pendingMaxUSD == req.MaxUsd {
				run.pendingMaxUSD = 0
			}
			run.mu.Unlock()
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("record the budget: %w", err).Error()).WithCause(err)
	}
	reqid.LoggerFrom(ctx).Info("chat budget changed", "session_id", sess.ID,
		"previous_usd", current, "max_usd", req.MaxUsd, "spent_usd", spent)
	return &v1.RaiseSessionBudgetResponse{MaxUsd: req.MaxUsd, CeilingUsd: ceiling, SpentUsd: spent}, nil
}

// sessionBudget resolves the budget of a session that has no ready run in
// this process: the configured limits with the stored raise in place.
func (s *Service) sessionBudget(ctx context.Context, sess *session.Session) (limits.Interactive, error) {
	if s.projectStore == nil {
		return limits.Interactive{}, connect.NewError(connect.CodeUnimplemented, "projects not configured")
	}
	proj, err := s.projectStore.Get(ctx, sess.ProjectName)
	if err != nil {
		return limits.Interactive{}, connect.Errorf(connect.CodeFailedPrecondition,
			"load project %q: %v", sess.ProjectName, err)
	}
	lim := limits.ResolveInteractive(proj, s.loadUserDefaults(ctx, reqid.LoggerFrom(ctx)), sess.Mode)
	if sess.BudgetMaxUSD > 0 {
		lim.MaxCostUSD = sess.BudgetMaxUSD
	}
	return lim, nil
}

// budgetEventToUpdate converts a BudgetEvent into its wire form.
func budgetEventToUpdate(e session.BudgetEvent) *v1.SessionUpdate {
	return &v1.SessionUpdate{
		SessionId: e.SessionID,
		Event: &v1.SessionUpdate_Budget{
			Budget: &v1.BudgetEvent{
				Kind:             budgetKindToProto(e.Kind),
				SpentUsd:         e.SpentUSD,
				LimitUsd:         e.LimitUSD,
				PreviousLimitUsd: e.PreviousLimitUSD,
				CeilingUsd:       e.CeilingUSD,
				TurnSpentUsd:     e.TurnSpentUSD,
				TurnLimitUsd:     e.TurnLimitUSD,
				Turn:             int32(e.Turn),
				RaisedByKeyId:    e.KeyID,
			},
		},
	}
}

func budgetKindToProto(k session.BudgetEventKind) v1.BudgetEventKind {
	switch k {
	case session.BudgetReached:
		return v1.BudgetEventKind_BUDGET_EVENT_KIND_REACHED
	case session.BudgetRaised:
		return v1.BudgetEventKind_BUDGET_EVENT_KIND_RAISED
	case session.BudgetTurnCapReached:
		return v1.BudgetEventKind_BUDGET_EVENT_KIND_TURN_CAP_REACHED
	default:
		return v1.BudgetEventKind_BUDGET_EVENT_KIND_UNSPECIFIED
	}
}
