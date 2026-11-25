package session_test

import (
	"context"
	"fmt"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/attachment"
	"github.com/aholstenson/kvarn/internal/session"
)

// drainClosed reads from ch until it is closed or the timeout elapses,
// returning everything collected. The second return is true if the channel
// closed within the timeout.
func drainClosed(ch <-chan session.WatchEvent, timeout time.Duration) ([]session.WatchEvent, bool) {
	var out []session.WatchEvent
	deadline := time.After(timeout)
	for {
		select {
		case we, ok := <-ch:
			if !ok {
				return out, true
			}
			out = append(out, we)
		case <-deadline:
			return out, false
		}
	}
}

// sessionIDOf reports the session an event belongs to, limited to the kinds the
// tests emit. It lets a watcher's stream be checked for cross-session leakage.
func sessionIDOf(e session.Event) string {
	switch ev := e.(type) {
	case session.StateChangeEvent:
		if ev.Session == nil {
			return ""
		}
		return ev.Session.ID
	case session.AgentMessageEvent:
		return ev.SessionID
	case session.ConsoleOutputEvent:
		return ev.SessionID
	default:
		return ""
	}
}

// durableSeqs extracts the non-zero (durable) sequence numbers in order.
func durableSeqs(events []session.WatchEvent) []int64 {
	var seqs []int64
	for _, we := range events {
		if we.Seq != 0 {
			seqs = append(seqs, we.Seq)
		}
	}
	return seqs
}

var _ = Describe("Manager", func() {
	var (
		mgr session.Manager
		ctx context.Context
	)

	BeforeEach(func() {
		mgr = session.NewManager(session.NewMemStore())
		ctx = context.Background()
	})

	It("creates a session with pending state", func() {
		sess, err := mgr.Create(ctx, session.CreateParams{ProjectName: "my-project", Prompt: "do something", Mode: "auto"})
		Expect(err).NotTo(HaveOccurred())
		Expect(sess.ID).NotTo(BeEmpty())
		Expect(sess.ProjectName).To(Equal("my-project"))
		Expect(sess.State).To(Equal(session.StatePending))
	})

	It("describes each attachment from its content and stores the bytes", func() {
		data := []byte("the specification")
		sess, err := mgr.Create(ctx, session.CreateParams{
			ProjectName: "proj",
			Prompt:      "do something",
			Mode:        "auto",
			Attachments: []attachment.File{{
				Name:      "spec.md",
				MediaType: "text/plain; charset=utf-8",
				Delivery:  attachment.DeliveryVM,
				Data:      data,
			}},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(sess.Attachments).To(Equal([]session.Attachment{{
			Name:      "spec.md",
			MediaType: "text/plain; charset=utf-8",
			Size:      int64(len(data)),
			SHA256:    attachment.Digest(data),
			Delivery:  attachment.DeliveryVM,
		}}))

		content, err := mgr.AttachmentData(ctx, attachment.Digest(data))
		Expect(err).NotTo(HaveOccurred())
		Expect(content).To(Equal(data))
	})

	It("gets and lists sessions", func() {
		a, err := mgr.Create(ctx, session.CreateParams{ProjectName: "a", Prompt: "p1", Mode: "auto"})
		Expect(err).NotTo(HaveOccurred())
		_, err = mgr.Create(ctx, session.CreateParams{ProjectName: "b", Prompt: "p2", Mode: "auto"})
		Expect(err).NotTo(HaveOccurred())

		got, err := mgr.Get(ctx, a.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.ID).To(Equal(a.ID))

		all, err := mgr.List(ctx, session.SessionFilter{})
		Expect(err).NotTo(HaveOccurred())
		Expect(all).To(HaveLen(2))
	})

	It("updates state and fails sessions", func() {
		sess, err := mgr.Create(ctx, session.CreateParams{ProjectName: "proj", Prompt: "prompt", Mode: "auto"})
		Expect(err).NotTo(HaveOccurred())

		Expect(mgr.UpdateState(ctx, sess.ID, session.StateCloning, "Cloning")).To(Succeed())
		got, err := mgr.Get(ctx, sess.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.State).To(Equal(session.StateCloning))
		Expect(got.Message).To(Equal("Cloning"))

		Expect(mgr.Fail(ctx, sess.ID, fmt.Errorf("boom"))).To(Succeed())
		got, err = mgr.Get(ctx, sess.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.State).To(Equal(session.StateFailed))
		Expect(got.Error).To(Equal("boom"))
	})

	It("persists the pull request identity via SetPullRequest", func() {
		sess, err := mgr.Create(ctx, session.CreateParams{ProjectName: "proj", Prompt: "prompt", Mode: "auto"})
		Expect(err).NotTo(HaveOccurred())

		Expect(mgr.SetPullRequest(ctx, sess.ID, "https://example.com/pr/7", "7", "feature/x")).To(Succeed())
		got, err := mgr.Get(ctx, sess.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.PullRequestURL).To(Equal("https://example.com/pr/7"))
		Expect(got.PRRef).To(Equal("7"))
		Expect(got.HeadBranch).To(Equal("feature/x"))
	})

	It("times every event it hands out, live and replayed", func() {
		sess, err := mgr.Create(ctx, session.CreateParams{ProjectName: "proj", Prompt: "prompt", Mode: "auto"})
		Expect(err).NotTo(HaveOccurred())

		ch, err := mgr.Watch(ctx, sess.ID, 0)
		Expect(err).NotTo(HaveOccurred())

		// A durable event is timed by the store, an ephemeral one by the
		// broadcast; a watcher must be able to measure between them either way.
		Expect(mgr.EmitEvent(ctx, sess.ID, session.AgentTurnEvent{
			SessionID: sess.ID, Phase: session.AgentTurnStarted, Step: 1,
		})).To(Succeed())
		Expect(mgr.EmitEvent(ctx, sess.ID, session.AgentTurnEvent{
			SessionID: sess.ID, Phase: session.AgentTurnResponding, Step: 1,
		})).To(Succeed())

		started := <-ch
		Expect(started.Seq).To(BeNumerically(">", 0))
		Expect(started.At).NotTo(BeZero())
		responding := <-ch
		Expect(responding.Seq).To(BeZero())
		Expect(responding.At).NotTo(BeZero())

		// Only the durable half is in history, and it kept its time.
		events, err := mgr.ListEvents(ctx, sess.ID, 0, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(events).To(HaveLen(1))
		Expect(events[0].Event).To(Equal(session.AgentTurnEvent{
			SessionID: sess.ID, Phase: session.AgentTurnStarted, Step: 1,
		}))
		Expect(events[0].At).To(BeTemporally("==", started.At))
	})

	It("returns error for unknown session", func() {
		_, err := mgr.Get(ctx, "nope")
		Expect(err).To(HaveOccurred())
		_, err = mgr.Watch(ctx, "nope", 0)
		Expect(err).To(HaveOccurred())
	})

	Describe("Watch", func() {
		It("replays history from seq 0 then streams live with no gap or dup", func() {
			sess, err := mgr.Create(ctx, session.CreateParams{ProjectName: "proj", Prompt: "prompt", Mode: "auto"})
			Expect(err).NotTo(HaveOccurred())

			// Pre-Watch durable history.
			Expect(mgr.UpdateState(ctx, sess.ID, session.StateCloning, "1")).To(Succeed())
			Expect(mgr.UpdateState(ctx, sess.ID, session.StateRunning, "2")).To(Succeed())

			watchCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			ch, err := mgr.Watch(watchCtx, sess.ID, 0)
			Expect(err).NotTo(HaveOccurred())

			// Live durable events after Watch.
			Expect(mgr.EmitEvent(ctx, sess.ID, session.AgentMessageEvent{SessionID: sess.ID, Text: "hi"})).To(Succeed())
			Expect(mgr.UpdateState(ctx, sess.ID, session.StateCompleted, "done")).To(Succeed())

			events, closed := drainClosed(ch, 2*time.Second)
			Expect(closed).To(BeTrue())
			seqs := durableSeqs(events)
			// Contiguous 1..N starting at 1.
			Expect(seqs).NotTo(BeEmpty())
			for i, s := range seqs {
				Expect(s).To(Equal(int64(i + 1)))
			}
		})

		It("resumes from a cursor, skipping events <= fromSeq", func() {
			sess, err := mgr.Create(ctx, session.CreateParams{ProjectName: "proj", Prompt: "prompt", Mode: "auto"})
			Expect(err).NotTo(HaveOccurred())
			Expect(mgr.UpdateState(ctx, sess.ID, session.StateCloning, "1")).To(Succeed())
			Expect(mgr.UpdateState(ctx, sess.ID, session.StateRunning, "2")).To(Succeed())
			Expect(mgr.UpdateState(ctx, sess.ID, session.StateCompleted, "3")).To(Succeed())

			ch, err := mgr.Watch(ctx, sess.ID, 2)
			Expect(err).NotTo(HaveOccurred())
			events, closed := drainClosed(ch, 2*time.Second)
			Expect(closed).To(BeTrue())
			seqs := durableSeqs(events)
			Expect(seqs).To(Equal([]int64{3}))
		})

		It("returns history then closes for an already-terminal session", func() {
			sess, err := mgr.Create(ctx, session.CreateParams{ProjectName: "proj", Prompt: "prompt", Mode: "auto"})
			Expect(err).NotTo(HaveOccurred())
			Expect(mgr.UpdateState(ctx, sess.ID, session.StateCompleted, "done")).To(Succeed())

			ch, err := mgr.Watch(ctx, sess.ID, 0)
			Expect(err).NotTo(HaveOccurred())
			events, closed := drainClosed(ch, 2*time.Second)
			Expect(closed).To(BeTrue())
			Expect(durableSeqs(events)).To(Equal([]int64{1}))
			last := events[len(events)-1].Event.(session.StateChangeEvent)
			Expect(last.Session.State).To(Equal(session.StateCompleted))
		})

		It("delivers ephemeral events live with seq 0 and never replays them", func() {
			sess, err := mgr.Create(ctx, session.CreateParams{ProjectName: "proj", Prompt: "prompt", Mode: "auto"})
			Expect(err).NotTo(HaveOccurred())

			ch, err := mgr.Watch(ctx, sess.ID, 0)
			Expect(err).NotTo(HaveOccurred())

			Expect(mgr.EmitEvent(ctx, sess.ID, session.ConsoleOutputEvent{SessionID: sess.ID, Output: "log"})).To(Succeed())

			var got session.WatchEvent
			Eventually(ch).Should(Receive(&got))
			Expect(got.Seq).To(Equal(int64(0)))
			_, ok := got.Event.(session.ConsoleOutputEvent)
			Expect(ok).To(BeTrue())

			// Ephemeral events are not in the durable log.
			polled, err := mgr.ListEvents(ctx, sess.ID, 0, 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(polled).To(BeEmpty())
		})

		It("disconnects a lagging subscriber and recovers the gap on re-Watch", func() {
			sess, err := mgr.Create(ctx, session.CreateParams{ProjectName: "proj", Prompt: "prompt", Mode: "auto"})
			Expect(err).NotTo(HaveOccurred())

			ch, err := mgr.Watch(ctx, sess.ID, 0)
			Expect(err).NotTo(HaveOccurred())

			// Flood durable events without reading; the subscriber should be
			// disconnected once it falls too far behind.
			const n = 300
			for i := 0; i < n; i++ {
				Expect(mgr.EmitEvent(ctx, sess.ID, session.AgentMessageEvent{SessionID: sess.ID, Text: "x"})).To(Succeed())
			}
			Expect(mgr.UpdateState(ctx, sess.ID, session.StateCompleted, "done")).To(Succeed())

			first, closed := drainClosed(ch, 2*time.Second)
			Expect(closed).To(BeTrue())
			firstSeqs := durableSeqs(first)
			Expect(len(firstSeqs)).To(BeNumerically("<", n+1), "lagging watcher should be cut short")

			// Reconnect from the last seen seq and replay the gap to terminal.
			var lastSeen int64
			if len(firstSeqs) > 0 {
				lastSeen = firstSeqs[len(firstSeqs)-1]
			}
			ch2, err := mgr.Watch(ctx, sess.ID, lastSeen)
			Expect(err).NotTo(HaveOccurred())
			second, closed2 := drainClosed(ch2, 3*time.Second)
			Expect(closed2).To(BeTrue())
			secondSeqs := durableSeqs(second)
			Expect(secondSeqs).NotTo(BeEmpty())
			// No gap: first delivered seq is exactly lastSeen+1, contiguous to the end.
			Expect(secondSeqs[0]).To(Equal(lastSeen + 1))
			for i := 1; i < len(secondSeqs); i++ {
				Expect(secondSeqs[i]).To(Equal(secondSeqs[i-1] + 1))
			}
			Expect(secondSeqs[len(secondSeqs)-1]).To(Equal(int64(n + 1)))
		})

		It("delivers strictly increasing contiguous seqs when watching during an append burst", func() {
			sess, err := mgr.Create(ctx, session.CreateParams{ProjectName: "proj", Prompt: "prompt", Mode: "auto"})
			Expect(err).NotTo(HaveOccurred())

			ch, err := mgr.Watch(ctx, sess.ID, 0)
			Expect(err).NotTo(HaveOccurred())

			// The burst stays under the disconnect-on-lag threshold. A producer
			// that outruns the feeder past it is entitled to cut this watcher
			// off — the test above covers that path and the gap-free reconnect
			// it hands the client — and here that would end the stream early
			// depending only on how the two goroutines were scheduled.
			const n = session.MaxPending / 2
			go func() {
				defer GinkgoRecover()
				for i := 0; i < n; i++ {
					Expect(mgr.EmitEvent(ctx, sess.ID, session.AgentMessageEvent{SessionID: sess.ID, Text: "x"})).To(Succeed())
				}
				Expect(mgr.UpdateState(ctx, sess.ID, session.StateCompleted, "done")).To(Succeed())
			}()

			events, closed := drainClosed(ch, 5*time.Second)
			Expect(closed).To(BeTrue())
			seqs := durableSeqs(events)
			Expect(seqs).NotTo(BeEmpty())
			Expect(seqs[0]).To(Equal(int64(1)))
			for i := 1; i < len(seqs); i++ {
				Expect(seqs[i]).To(Equal(seqs[i-1] + 1))
			}
			Expect(seqs[len(seqs)-1]).To(Equal(int64(n + 1)))
		})

		It("keeps each session's seqs contiguous while sessions append concurrently", func() {
			// Sequencing is serialized per session rather than globally, so this
			// covers what that split has to preserve: concurrent sessions must
			// not interleave into each other's numbering or delivery order, and
			// the live-only path running alongside must not disturb either.
			const (
				sessionCount = 8
				perSession   = 20
			)

			ids := make([]string, 0, sessionCount)
			channels := make([]<-chan session.WatchEvent, 0, sessionCount)
			for i := 0; i < sessionCount; i++ {
				sess, err := mgr.Create(ctx, session.CreateParams{ProjectName: "proj", Prompt: "p", Mode: "auto"})
				Expect(err).NotTo(HaveOccurred())
				ch, err := mgr.Watch(ctx, sess.ID, 0)
				Expect(err).NotTo(HaveOccurred())
				ids = append(ids, sess.ID)
				channels = append(channels, ch)
			}

			var wg sync.WaitGroup
			for _, id := range ids {
				wg.Add(1)
				go func(id string) {
					defer GinkgoRecover()
					defer wg.Done()
					for i := 0; i < perSession; i++ {
						Expect(mgr.EmitEvent(ctx, id, session.ConsoleOutputEvent{SessionID: id, Output: "log"})).To(Succeed())
						Expect(mgr.EmitEvent(ctx, id, session.AgentMessageEvent{SessionID: id, Text: "x"})).To(Succeed())
					}
					Expect(mgr.UpdateState(ctx, id, session.StateCompleted, "done")).To(Succeed())
				}(id)
			}
			wg.Wait()

			for i, ch := range channels {
				events, closed := drainClosed(ch, 5*time.Second)
				Expect(closed).To(BeTrue(), "watcher for session %s should close on terminal state", ids[i])
				seqs := durableSeqs(events)
				Expect(seqs).NotTo(BeEmpty())
				Expect(seqs[0]).To(Equal(int64(1)))
				for j := 1; j < len(seqs); j++ {
					Expect(seqs[j]).To(Equal(seqs[j-1] + 1))
				}
				// Every durable event for this session and nothing from another.
				Expect(seqs[len(seqs)-1]).To(Equal(int64(perSession + 1)))
				for _, we := range events {
					Expect(sessionIDOf(we.Event)).To(Equal(ids[i]))
				}
			}
		})

		It("stays attached to an interactive session across suspend and resume", func() {
			sess, err := mgr.Create(ctx, session.CreateParams{
				ProjectName: "proj", Prompt: "p", Mode: "auto", Interactive: true,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(sess.Interactive).To(BeTrue())

			watchCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			ch, err := mgr.Watch(watchCtx, sess.ID, 0)
			Expect(err).NotTo(HaveOccurred())

			for _, st := range []session.State{
				session.StateRunning, session.StateAwaitingInput, session.StateSuspending,
				session.StateSuspended, session.StateResuming, session.StateAwaitingInput,
			} {
				Expect(mgr.UpdateState(ctx, sess.ID, st, "")).To(Succeed())
			}
			Expect(mgr.EmitEvent(ctx, sess.ID, session.LifecycleEvent{
				SessionID: sess.ID, Phase: session.LifecycleResumed, Method: session.LifecycleMemorySnapshot,
			})).To(Succeed())

			// All seven events arrive and the channel stays open.
			var got []session.WatchEvent
			Eventually(func() int {
				for {
					select {
					case we, ok := <-ch:
						Expect(ok).To(BeTrue(), "the watch must not close on a non-terminal state")
						got = append(got, we)
					default:
						return len(got)
					}
				}
			}, 2*time.Second).Should(Equal(7))
			Consistently(ch, 100*time.Millisecond).ShouldNot(BeClosed())

			Expect(mgr.UpdateState(ctx, sess.ID, session.StateCompleted, "closed")).To(Succeed())
			_, closed := drainClosed(ch, 2*time.Second)
			Expect(closed).To(BeTrue())
		})
	})

	Describe("AddUserMessage", func() {
		It("records, stores attachments, broadcasts, and deduplicates by key", func() {
			sess, err := mgr.Create(ctx, session.CreateParams{
				ProjectName: "proj", Prompt: "p", Mode: "auto", Interactive: true,
			})
			Expect(err).NotTo(HaveOccurred())

			watchCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			ch, err := mgr.Watch(watchCtx, sess.ID, 0)
			Expect(err).NotTo(HaveOccurred())

			msg := session.UserMessage{
				Text:           "add a test",
				Attachments:    []attachment.File{{Name: "spec.txt", MediaType: "text/plain", Data: []byte("spec")}},
				KeyID:          "key-1",
				IdempotencyKey: "m1",
			}
			seq, dup, err := mgr.AddUserMessage(ctx, sess.ID, msg)
			Expect(err).NotTo(HaveOccurred())
			Expect(dup).To(BeFalse())
			Expect(seq).To(Equal(int64(1)))

			var we session.WatchEvent
			Eventually(ch).Should(Receive(&we))
			Expect(we.Seq).To(Equal(int64(1)))
			ev, ok := we.Event.(session.UserMessageEvent)
			Expect(ok).To(BeTrue())
			Expect(ev.Text).To(Equal("add a test"))
			Expect(ev.KeyID).To(Equal("key-1"))
			Expect(ev.IdempotencyKey).To(Equal("m1"))
			Expect(ev.Attachments).To(HaveLen(1))
			Expect(ev.Attachments[0].Data).To(BeNil(), "watchers get descriptions, not content")
			Expect(ev.Attachments[0].Size).To(Equal(int64(4)))

			data, err := mgr.AttachmentData(ctx, ev.Attachments[0].SHA256)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(data)).To(Equal("spec"))

			seq, dup, err = mgr.AddUserMessage(ctx, sess.ID, msg)
			Expect(err).NotTo(HaveOccurred())
			Expect(dup).To(BeTrue())
			Expect(seq).To(Equal(int64(1)))
			Consistently(ch, 100*time.Millisecond).ShouldNot(Receive())

			history, err := mgr.ListEvents(ctx, sess.ID, 0, 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(history).To(HaveLen(1))
			Expect(history[0].Event.(session.UserMessageEvent).Attachments[0].Name).To(Equal("spec.txt"))
		})
	})

	It("stores the transcript and suspend info through the manager", func() {
		sess, err := mgr.Create(ctx, session.CreateParams{ProjectName: "proj", Prompt: "p", Mode: "auto", Interactive: true})
		Expect(err).NotTo(HaveOccurred())

		Expect(mgr.PutTranscript(ctx, sess.ID, []byte(`[]`))).To(Succeed())
		got, err := mgr.GetTranscript(ctx, sess.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal(`[]`))

		Expect(mgr.SaveSuspendInfo(ctx, &session.SuspendInfo{SessionID: sess.ID, CheckpointCommit: "c1"})).To(Succeed())
		info, err := mgr.GetSuspendInfo(ctx, sess.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.CheckpointCommit).To(Equal("c1"))
		Expect(mgr.DeleteSuspendInfo(ctx, sess.ID)).To(Succeed())
		_, err = mgr.GetSuspendInfo(ctx, sess.ID)
		Expect(err).To(MatchError(session.ErrSuspendInfoNotFound))
	})

	It("raises the budget: stores the new total, then records and broadcasts the event", func() {
		sess, err := mgr.Create(ctx, session.CreateParams{ProjectName: "proj", Prompt: "p", Mode: "auto", Interactive: true})
		Expect(err).NotTo(HaveOccurred())
		ch, err := mgr.Watch(ctx, sess.ID, 0)
		Expect(err).NotTo(HaveOccurred())

		Expect(mgr.RaiseBudget(ctx, sess.ID, session.BudgetRaise{
			MaxUSD: 40, PreviousUSD: 20, SpentUSD: 20.5, CeilingUSD: 80, KeyID: "key-1",
		})).To(Succeed())

		got, err := mgr.Get(ctx, sess.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.BudgetMaxUSD).To(Equal(40.0))

		want := session.BudgetEvent{
			SessionID: sess.ID, Kind: session.BudgetRaised, SpentUSD: 20.5,
			LimitUSD: 40, PreviousLimitUSD: 20, CeilingUSD: 80, KeyID: "key-1",
		}
		var live session.WatchEvent
		Eventually(ch).Should(Receive(&live))
		Expect(live.Event).To(Equal(want))
		Expect(live.Seq).To(BeNumerically(">", 0))

		history, err := mgr.ListEvents(ctx, sess.ID, 0, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(history).To(HaveLen(1))
		Expect(history[0].Event).To(Equal(want))
	})

	It("records nothing when the session to raise does not exist", func() {
		Expect(mgr.RaiseBudget(ctx, "ghost", session.BudgetRaise{MaxUSD: 10})).To(HaveOccurred())
	})

	It("knows the interactive states and keeps them out of the terminal and restartable sets", func() {
		for _, st := range []session.State{
			session.StateAwaitingInput, session.StateSuspending,
			session.StateSuspended, session.StateResuming,
		} {
			parsed, err := session.ParseState(string(st))
			Expect(err).NotTo(HaveOccurred())
			Expect(parsed).To(Equal(st))
			Expect(session.States()).To(ContainElement(st))
			Expect(st.IsTerminal()).To(BeFalse())
			Expect(st.IsRestartable()).To(BeFalse())
		}
	})
})
