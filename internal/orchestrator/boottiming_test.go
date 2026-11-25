package orchestrator_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/boottime"
	"github.com/aholstenson/kvarn/internal/cmd/client"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/session"
)

var _ = Describe("Boot timing on the wire", func() {
	It("carries the kind, the total and each phase with its sequence and time", func() {
		ctx := context.Background()
		mgr := session.NewManager(session.NewMemStore())
		sess, err := mgr.Create(ctx, session.CreateParams{ProjectName: "proj", Prompt: "p", Mode: "auto"})
		Expect(err).NotTo(HaveOccurred())
		Expect(mgr.EmitEvent(ctx, sess.ID, session.BootTimingEvent{
			SessionID: sess.ID,
			Kind:      boottime.KindColdResume,
			Total:     41 * time.Second,
			Phases: []boottime.Phase{
				{Name: boottime.VMCreate, Duration: 9 * time.Second},
				{Name: boottime.Dependencies, Duration: 25 * time.Second},
			},
		})).To(Succeed())

		addr := serveOrchestrator(orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{SessionMgr: mgr}))
		resp, err := client.NewOrchestrator(addr, "").ListSessionEvents(ctx,
			&v1.ListSessionEventsRequest{SessionId: sess.ID})
		Expect(err).NotTo(HaveOccurred())

		var update *v1.SessionUpdate
		for _, u := range resp.Events {
			if u.GetBootTiming() != nil {
				update = u
			}
		}
		Expect(update).NotTo(BeNil())
		Expect(update.Sequence).To(BeNumerically(">", 0))
		Expect(update.Timestamp).NotTo(BeNil())
		bt := update.GetBootTiming()
		Expect(bt.Kind).To(Equal(v1.BootKind_BOOT_KIND_COLD_RESUME))
		Expect(bt.TotalMs).To(Equal(int64(41000)))
		Expect(bt.Phases).To(HaveLen(2))
		Expect(bt.Phases[0].Name).To(Equal("vm_create"))
		Expect(bt.Phases[0].DurationMs).To(Equal(int64(9000)))
		Expect(bt.Phases[1].Name).To(Equal("dependencies"))
		Expect(bt.Phases[1].DurationMs).To(Equal(int64(25000)))
	})
})
