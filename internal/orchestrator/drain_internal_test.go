package orchestrator

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/session"
)

// A dispatch pass reads the backlog first and claims entries after. These
// specs put a drain between the two, which a busy host does when the pass is
// slow.
var _ = Describe("A drain during a dispatch pass", func() {
	It("stops the claims that the pass has not made yet", func() {
		ctx := context.Background()
		store := session.NewMemStore()
		svc := &Service{sessionMgr: session.NewManager(store)}
		d := newDispatcher(svc, DispatchPolicy{})
		svc.dispatcher = d

		now := time.Now()
		Expect(store.CreateSession(ctx, &session.Session{
			ID: "waiting", ProjectName: "alpha", Prompt: "do it", Mode: "review",
			State: session.StatePending, BaseBranch: "main",
			CreatedAt: now, UpdatedAt: now, QueuedAt: now,
		})).To(Succeed())
		candidates, err := svc.sessionMgr.ListPending(ctx, session.PendingQuery{Now: now, Limit: dispatchCandidates})
		Expect(err).NotTo(HaveOccurred())
		Expect(candidates).To(HaveLen(1))

		svc.setDrain(true, "deploying")

		Expect(d.dispatch(ctx, candidates[0])).To(BeFalse())
		got, err := svc.sessionMgr.Get(ctx, "waiting")
		Expect(err).NotTo(HaveOccurred())
		Expect(got.State).To(Equal(session.StatePending))
		Expect(svc.dispatchedCount()).To(BeZero())
	})
})
