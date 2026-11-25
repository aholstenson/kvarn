package orchestrator

import (
	"context"

	"connectrpc.com/connect/v2"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/session"
)

// RaiseSessionBudget sets the session total of an interactive session. The
// caller is authorized like every other interactive session RPC before the
// request is looked at further.
func (s *Service) RaiseSessionBudget(ctx context.Context, req *v1.RaiseSessionBudgetRequest) (*v1.RaiseSessionBudgetResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceRaiseSessionBudgetProcedure
	if _, err := s.interactiveSession(ctx, req.SessionId, procedure); err != nil {
		return nil, err
	}
	// The checks above run first, so a caller learns about a missing session
	// or a missing permission before it learns about the missing feature.
	return nil, connect.Errorf(connect.CodeUnimplemented, "%s: not supported yet", procedure)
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
