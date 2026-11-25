package orchestrator_test

import (
	"context"

	"connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/cmd/client"
	"github.com/aholstenson/kvarn/internal/config/apikey"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/orchestrator/auth"
	"github.com/aholstenson/kvarn/internal/session"
)

var _ = Describe("RaiseSessionBudget", func() {
	var (
		ctx                  context.Context
		addr, token          string
		chat, other, notChat string
	)

	BeforeEach(func() {
		ctx = context.Background()
		keys := &memAPIKeyStore{keys: map[string]*apikey.APIKey{}}
		token = addKey(keys, "scoped", "allowed-project")
		mgr := session.NewManager(session.NewMemStore())
		create := func(project string, interactive bool) string {
			s, err := mgr.Create(ctx, session.CreateParams{
				ProjectName: project, Prompt: "p", Mode: "auto", Interactive: interactive,
			})
			Expect(err).NotTo(HaveOccurred())
			return s.ID
		}
		chat = create("allowed-project", true)
		other = create("other-project", true)
		notChat = create("allowed-project", false)
		addr = serveOrchestrator(orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{
			SessionMgr: mgr, APIKeyStore: keys, AuthEnabled: true,
		}), auth.NewInterceptor(keys))
	})

	raise := func(tok, id string) error {
		_, err := client.NewOrchestrator(addr, tok).RaiseSessionBudget(ctx,
			&v1.RaiseSessionBudgetRequest{SessionId: id, MaxUsd: 40})
		return err
	}

	It("authorizes like the other interactive session RPCs", func() {
		Expect(connect.CodeOf(raise("", chat))).To(Equal(connect.CodeUnauthenticated))
		Expect(connect.CodeOf(raise(token, other))).To(Equal(connect.CodePermissionDenied))
		Expect(connect.CodeOf(raise(token, "missing"))).To(Equal(connect.CodeNotFound))
		Expect(connect.CodeOf(raise(token, notChat))).To(Equal(connect.CodeFailedPrecondition))
	})

	It("answers an authorized call as not supported yet", func() {
		Expect(connect.CodeOf(raise(token, chat))).To(Equal(connect.CodeUnimplemented))
	})
})

var _ = Describe("Budget events on the wire", func() {
	It("carries every budget event kind and the budget turn outcome", func() {
		ctx := context.Background()
		mgr := session.NewManager(session.NewMemStore())
		sess, err := mgr.Create(ctx, session.CreateParams{
			ProjectName: "proj", Prompt: "p", Mode: "auto", Interactive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		id := sess.ID
		for _, ev := range []session.Event{
			session.BudgetEvent{
				SessionID: id, Kind: session.BudgetTurnCapReached, SpentUSD: 9, LimitUSD: 20,
				CeilingUSD: 80, TurnSpentUSD: 5.5, TurnLimitUSD: 5, Turn: 2,
			},
			session.TurnEvent{SessionID: id, Phase: session.TurnEnded, Turn: 2, Outcome: session.TurnOutcomeBudget},
			session.BudgetEvent{SessionID: id, Kind: session.BudgetReached, SpentUSD: 20.1, LimitUSD: 20, CeilingUSD: 80, Turn: 3},
		} {
			Expect(mgr.EmitEvent(ctx, id, ev)).To(Succeed())
		}
		Expect(mgr.RaiseBudget(ctx, id, session.BudgetRaise{
			MaxUSD: 40, PreviousUSD: 20, SpentUSD: 20.1, CeilingUSD: 80, KeyID: "key-1",
		})).To(Succeed())

		addr := serveOrchestrator(orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{SessionMgr: mgr}))
		resp, err := client.NewOrchestrator(addr, "").ListSessionEvents(ctx,
			&v1.ListSessionEventsRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Events).To(HaveLen(4))

		turnCap := resp.Events[0].GetBudget()
		Expect(turnCap.Kind).To(Equal(v1.BudgetEventKind_BUDGET_EVENT_KIND_TURN_CAP_REACHED))
		Expect(turnCap.TurnSpentUsd).To(Equal(5.5))
		Expect(turnCap.TurnLimitUsd).To(Equal(5.0))
		Expect(turnCap.Turn).To(Equal(int32(2)))

		Expect(resp.Events[1].GetTurn().Outcome).To(Equal(v1.TurnOutcome_TURN_OUTCOME_BUDGET_REACHED))

		reached := resp.Events[2].GetBudget()
		Expect(reached.Kind).To(Equal(v1.BudgetEventKind_BUDGET_EVENT_KIND_REACHED))
		Expect(reached.SpentUsd).To(Equal(20.1))
		Expect(reached.LimitUsd).To(Equal(20.0))
		Expect(reached.CeilingUsd).To(Equal(80.0))

		raised := resp.Events[3].GetBudget()
		Expect(raised.Kind).To(Equal(v1.BudgetEventKind_BUDGET_EVENT_KIND_RAISED))
		Expect(raised.LimitUsd).To(Equal(40.0))
		Expect(raised.PreviousLimitUsd).To(Equal(20.0))
		Expect(raised.RaisedByKeyId).To(Equal("key-1"))
	})
})
