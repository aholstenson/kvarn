package session_test

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/agent/cost"
	"github.com/aholstenson/kvarn/internal/attachment"
	"github.com/aholstenson/kvarn/internal/session"
	sqlitestore "github.com/aholstenson/kvarn/internal/session/sqlite"
)

// makeSession builds a Session with deterministic timestamps for store tests.
func makeSession(id, project string, state session.State, createdAt time.Time) *session.Session {
	return &session.Session{
		ID:          id,
		ProjectName: project,
		Prompt:      "do " + id,
		Mode:        "auto",
		State:       state,
		CreatedAt:   createdAt,
		UpdatedAt:   createdAt,
		// Production creates a session straight into the backlog, so its queue
		// age starts with it.
		QueuedAt: createdAt,
	}
}

// idsOf reduces a session slice to its ids, for order assertions.
func idsOf(sessions []*session.Session) []string {
	out := make([]string, len(sessions))
	for i, s := range sessions {
		out[i] = s.ID
	}
	return out
}

// DescribeStore runs the shared Store conformance suite against the store the
// factory produces. Run against both memStore and the SQLite store.
func DescribeStore(name string, newStore func() session.Store) bool {
	return Describe("Store conformance: "+name, func() {
		var (
			store session.Store
			ctx   context.Context
			base  time.Time
		)

		BeforeEach(func() {
			store = newStore()
			ctx = context.Background()
			base = time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC)
			DeferCleanup(func() { Expect(store.Close()).To(Succeed()) })
		})

		It("round-trips a session including cost JSON and PR URL", func() {
			s := makeSession("s1", "proj", session.StateRunning, base)
			s.Cost = cost.Report{
				InputTokens:  10,
				OutputTokens: 20,
				TotalUSD:     1.5,
				PerModel: map[string]cost.ModelCost{
					"anthropic/opus": {ModelID: "opus", InputTokens: 10, OutputTokens: 20, TotalUSD: 1.5},
				},
			}
			Expect(store.CreateSession(ctx, s)).To(Succeed())

			s.PullRequestURL = "https://example.com/pr/1"
			s.State = session.StateCompleted
			Expect(store.UpdateSession(ctx, s)).To(Succeed())

			got, err := store.GetSession(ctx, "s1")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.ProjectName).To(Equal("proj"))
			Expect(got.State).To(Equal(session.StateCompleted))
			Expect(got.PullRequestURL).To(Equal("https://example.com/pr/1"))
			Expect(got.Cost.TotalUSD).To(Equal(1.5))
			Expect(got.Cost.PerModel).To(HaveKey("anthropic/opus"))
			Expect(got.Cost.PerModel["anthropic/opus"].OutputTokens).To(Equal(int64(20)))
			Expect(got.CreatedAt.Equal(base)).To(BeTrue())
		})

		It("round-trips the inline mode definition and the run's result", func() {
			s := makeSession("s1", "proj", session.StatePending, base)
			s.Mode = "audit"
			s.ModeSpecJSON = `{"name":"audit","extends":"review","deliver":["pr-comment"]}`
			Expect(store.CreateSession(ctx, s)).To(Succeed())

			got, err := store.GetSession(ctx, "s1")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Mode).To(Equal("audit"))
			Expect(got.ModeSpecJSON).To(Equal(s.ModeSpecJSON))
			Expect(got.Result).To(BeEmpty(), "no result until the agent produces one")

			// The definition is set once at submission, so an ordinary update
			// leaves it alone while the result it writes lands.
			got.Result = "Approve with comments."
			got.State = session.StateCompleted
			Expect(store.UpdateSession(ctx, got)).To(Succeed())

			reread, err := store.GetSession(ctx, "s1")
			Expect(err).NotTo(HaveOccurred())
			Expect(reread.Result).To(Equal("Approve with comments."))
			Expect(reread.ModeSpecJSON).To(Equal(s.ModeSpecJSON))
		})

		It("round-trips the validation steps a submission added and keeps them across updates", func() {
			s := makeSession("s1", "proj", session.StatePending, base)
			s.ValidationJSON = `{"required":[{"name":"Acceptance","prompt":"Check the export works."}]}`
			Expect(store.CreateSession(ctx, s)).To(Succeed())

			got, err := store.GetSession(ctx, "s1")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.ValidationJSON).To(Equal(s.ValidationJSON))

			got.ValidationJSON = ""
			got.State = session.StateCompleted
			Expect(store.UpdateSession(ctx, got)).To(Succeed())

			reread, err := store.GetSession(ctx, "s1")
			Expect(err).NotTo(HaveOccurred())
			Expect(reread.ValidationJSON).To(Equal(s.ValidationJSON))
		})

		It("leaves the mode definition empty for a session that named a mode", func() {
			s := makeSession("s1", "proj", session.StatePending, base)
			Expect(store.CreateSession(ctx, s)).To(Succeed())

			got, err := store.GetSession(ctx, "s1")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.ModeSpecJSON).To(BeEmpty())
		})

		Describe("idempotency keys", func() {
			It("round-trips the key and finds the session by it", func() {
				s := makeSession("s1", "proj", session.StatePending, base)
				s.IdempotencyKey = "req-1"
				Expect(store.CreateSession(ctx, s)).To(Succeed())

				got, err := store.GetSession(ctx, "s1")
				Expect(err).NotTo(HaveOccurred())
				Expect(got.IdempotencyKey).To(Equal("req-1"))

				found, err := store.FindByIdempotencyKey(ctx, "proj", "req-1")
				Expect(err).NotTo(HaveOccurred())
				Expect(found).NotTo(BeNil())
				Expect(found.ID).To(Equal("s1"))
			})

			It("reports no session for an unclaimed or empty key", func() {
				s := makeSession("s1", "proj", session.StatePending, base)
				s.IdempotencyKey = "req-1"
				Expect(store.CreateSession(ctx, s)).To(Succeed())

				found, err := store.FindByIdempotencyKey(ctx, "proj", "req-2")
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeNil())

				// A keyless session claims nothing, so the empty key must never
				// resolve to one of them.
				plain := makeSession("s2", "proj", session.StatePending, base)
				Expect(store.CreateSession(ctx, plain)).To(Succeed())
				found, err = store.FindByIdempotencyKey(ctx, "proj", "")
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeNil())
			})

			It("rejects a second session claiming the same key in one project", func() {
				first := makeSession("s1", "proj", session.StatePending, base)
				first.IdempotencyKey = "req-1"
				Expect(store.CreateSession(ctx, first)).To(Succeed())

				second := makeSession("s2", "proj", session.StatePending, base)
				second.IdempotencyKey = "req-1"
				Expect(store.CreateSession(ctx, second)).To(MatchError(session.ErrIdempotencyConflict))
			})

			It("scopes keys to a project", func() {
				first := makeSession("s1", "proj", session.StatePending, base)
				first.IdempotencyKey = "req-1"
				Expect(store.CreateSession(ctx, first)).To(Succeed())

				other := makeSession("s2", "other", session.StatePending, base)
				other.IdempotencyKey = "req-1"
				Expect(store.CreateSession(ctx, other)).To(Succeed())

				found, err := store.FindByIdempotencyKey(ctx, "other", "req-1")
				Expect(err).NotTo(HaveOccurred())
				Expect(found.ID).To(Equal("s2"))
			})

			It("lets keyless sessions coexist", func() {
				for _, id := range []string{"s1", "s2"} {
					Expect(store.CreateSession(ctx, makeSession(id, "proj", session.StatePending, base))).To(Succeed())
				}
			})
		})

		It("round-trips the pull request fields", func() {
			s := makeSession("s1", "proj", session.StateRunning, base)
			s.PRRef = "42"
			s.HeadBranch = "kvarn/add-a-helper"
			s.BaseBranch = "main"
			s.ParentSessionID = "parent-1"
			Expect(store.CreateSession(ctx, s)).To(Succeed())

			got, err := store.GetSession(ctx, "s1")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.PRRef).To(Equal("42"))
			Expect(got.HeadBranch).To(Equal("kvarn/add-a-helper"))
			Expect(got.BaseBranch).To(Equal("main"))
			Expect(got.ParentSessionID).To(Equal("parent-1"))

			// A fresh job learns its PR at submission time, so the update path
			// has to persist these too.
			s.PRRef = "43"
			s.HeadBranch = "kvarn/renamed"
			Expect(store.UpdateSession(ctx, s)).To(Succeed())
			got, err = store.GetSession(ctx, "s1")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.PRRef).To(Equal("43"))
			Expect(got.HeadBranch).To(Equal("kvarn/renamed"))
		})

		It("records the pull request text a session wrote through an update", func() {
			s := makeSession("s1", "proj", session.StateRunning, base)
			Expect(store.CreateSession(ctx, s)).To(Succeed())

			got, err := store.GetSession(ctx, "s1")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.PullRequestWritten).To(BeNil())

			written := session.PullRequestText{
				Title:       "Add a helper",
				Body:        "Adds a helper.\n\n---\nfooter",
				Description: "Adds a helper.",
			}
			s.PullRequestWritten = &written
			Expect(store.UpdateSession(ctx, s)).To(Succeed())

			got, err = store.GetSession(ctx, "s1")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.PullRequestWritten).To(Equal(&written))

			// The record has to survive the state updates that follow it, or a
			// run that finishes after writing would lose its claim on the PR.
			got.State = session.StateCompleted
			Expect(store.UpdateSession(ctx, got)).To(Succeed())
			got, err = store.GetSession(ctx, "s1")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.PullRequestWritten).To(Equal(&written))
		})

		It("round-trips the continuation marker", func() {
			cont := makeSession("cont", "proj", session.StatePending, base)
			cont.PRRef = "42"
			cont.Continuation = true
			Expect(store.CreateSession(ctx, cont)).To(Succeed())

			// A fresh job that has opened its pull request carries a PR ref too,
			// so the marker is what tells the two apart once both have one.
			fresh := makeSession("fresh", "proj", session.StatePending, base)
			fresh.PRRef = "43"
			Expect(store.CreateSession(ctx, fresh)).To(Succeed())

			got, err := store.GetSession(ctx, "cont")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Continuation).To(BeTrue())

			got, err = store.GetSession(ctx, "fresh")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Continuation).To(BeFalse())
		})

		It("filters by PR ref, alone and combined with active-only", func() {
			onPR := makeSession("on-pr", "proj", session.StateCompleted, base.Add(1*time.Minute))
			onPR.PRRef = "42"
			running := makeSession("running", "proj", session.StateRunning, base.Add(2*time.Minute))
			running.PRRef = "42"
			otherPR := makeSession("other-pr", "proj", session.StateRunning, base.Add(3*time.Minute))
			otherPR.PRRef = "43"
			noPR := makeSession("no-pr", "proj", session.StateRunning, base.Add(4*time.Minute))
			for _, s := range []*session.Session{onPR, running, otherPR, noPR} {
				Expect(store.CreateSession(ctx, s)).To(Succeed())
			}

			got, err := store.ListSessions(ctx, session.SessionFilter{Project: "proj", PRRef: "42"})
			Expect(err).NotTo(HaveOccurred())
			ids := []string{}
			for _, s := range got {
				ids = append(ids, s.ID)
			}
			Expect(ids).To(Equal([]string{"running", "on-pr"})) // newest first

			active, err := store.ListSessions(ctx, session.SessionFilter{
				Project: "proj", PRRef: "42", ActiveOnly: true,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(active).To(HaveLen(1))
			Expect(active[0].ID).To(Equal("running"))

			// An empty PRRef filter matches every session, including those
			// with no pull request.
			all, err := store.ListSessions(ctx, session.SessionFilter{Project: "proj"})
			Expect(err).NotTo(HaveOccurred())
			Expect(all).To(HaveLen(4))
		})

		It("filters by state, mode and creation time", func() {
			pending := makeSession("pending", "proj", session.StatePending, base.Add(1*time.Minute))
			running := makeSession("running", "proj", session.StateRunning, base.Add(2*time.Minute))
			failed := makeSession("failed", "proj", session.StateFailed, base.Add(3*time.Minute))
			failed.Mode = "feedback"
			for _, s := range []*session.Session{pending, running, failed} {
				Expect(store.CreateSession(ctx, s)).To(Succeed())
			}

			byState, err := store.ListSessions(ctx, session.SessionFilter{
				States: []session.State{session.StatePending, session.StateFailed},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(idsOf(byState)).To(Equal([]string{"failed", "pending"})) // newest first

			// States and ActiveOnly are ANDed rather than one overriding the
			// other, so a terminal state named explicitly still drops out.
			activeOfThose, err := store.ListSessions(ctx, session.SessionFilter{
				States:     []session.State{session.StatePending, session.StateFailed},
				ActiveOnly: true,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(idsOf(activeOfThose)).To(Equal([]string{"pending"}))

			byMode, err := store.ListSessions(ctx, session.SessionFilter{Mode: "feedback"})
			Expect(err).NotTo(HaveOccurred())
			Expect(idsOf(byMode)).To(Equal([]string{"failed"}))

			// Strictly after: the session created exactly at the bound is out.
			since, err := store.ListSessions(ctx, session.SessionFilter{
				CreatedAfter: base.Add(2 * time.Minute),
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(idsOf(since)).To(Equal([]string{"failed"}))
		})

		Describe("metadata", func() {
			It("round-trips the annotations a submission carried", func() {
				s := makeSession("s1", "proj", session.StateRunning, base)
				s.Metadata = map[string]string{
					"source":     "slack",
					"channel":    "C123/ops",
					"request.id": "req-7",
					"empty":      "",
				}
				Expect(store.CreateSession(ctx, s)).To(Succeed())

				got, err := store.GetSession(ctx, "s1")
				Expect(err).NotTo(HaveOccurred())
				Expect(got.Metadata).To(Equal(s.Metadata))
			})

			It("reads back as nil for a session that carried none", func() {
				Expect(store.CreateSession(ctx, makeSession("s1", "proj", session.StateRunning, base))).To(Succeed())

				got, err := store.GetSession(ctx, "s1")
				Expect(err).NotTo(HaveOccurred())
				Expect(got.Metadata).To(BeNil())
			})

			It("survives a state update, which never rewrites it", func() {
				s := makeSession("s1", "proj", session.StatePending, base)
				s.Metadata = map[string]string{"source": "slack"}
				Expect(store.CreateSession(ctx, s)).To(Succeed())

				// A caller holding a stale copy cannot blank the record by
				// updating something else on it.
				s.Metadata = nil
				s.State = session.StateCompleted
				Expect(store.UpdateSession(ctx, s)).To(Succeed())

				got, err := store.GetSession(ctx, "s1")
				Expect(err).NotTo(HaveOccurred())
				Expect(got.Metadata).To(Equal(map[string]string{"source": "slack"}))
			})

			It("filters on every pair, matching exactly", func() {
				slack := makeSession("slack", "proj", session.StateRunning, base.Add(1*time.Minute))
				slack.Metadata = map[string]string{"source": "slack", "team": "ops"}
				jira := makeSession("jira", "proj", session.StateRunning, base.Add(2*time.Minute))
				jira.Metadata = map[string]string{"source": "jira", "team": "ops"}
				bare := makeSession("bare", "proj", session.StateRunning, base.Add(3*time.Minute))
				for _, s := range []*session.Session{slack, jira, bare} {
					Expect(store.CreateSession(ctx, s)).To(Succeed())
				}

				one, err := store.ListSessions(ctx, session.SessionFilter{
					Metadata: map[string]string{"team": "ops"},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(idsOf(one)).To(Equal([]string{"jira", "slack"})) // newest first

				// Pairs are ANDed, not ORed.
				both, err := store.ListSessions(ctx, session.SessionFilter{
					Metadata: map[string]string{"team": "ops", "source": "slack"},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(idsOf(both)).To(Equal([]string{"slack"}))

				// A value is matched whole; no prefix or substring semantics.
				partial, err := store.ListSessions(ctx, session.SessionFilter{
					Metadata: map[string]string{"source": "sla"},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(partial).To(BeEmpty())

				// An empty filter constrains nothing.
				all, err := store.ListSessions(ctx, session.SessionFilter{
					Metadata: map[string]string{},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(all).To(HaveLen(3))
			})

			It("combines with the other filters rather than replacing them", func() {
				running := makeSession("running", "proj", session.StateRunning, base.Add(1*time.Minute))
				running.Metadata = map[string]string{"source": "slack"}
				done := makeSession("done", "proj", session.StateCompleted, base.Add(2*time.Minute))
				done.Metadata = map[string]string{"source": "slack"}
				other := makeSession("other", "elsewhere", session.StateRunning, base.Add(3*time.Minute))
				other.Metadata = map[string]string{"source": "slack"}
				for _, s := range []*session.Session{running, done, other} {
					Expect(store.CreateSession(ctx, s)).To(Succeed())
				}

				got, err := store.ListSessions(ctx, session.SessionFilter{
					Project:    "proj",
					ActiveOnly: true,
					Metadata:   map[string]string{"source": "slack"},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(idsOf(got)).To(Equal([]string{"running"}))
			})

			It("excludes sessions carrying a disqualifying key, whatever its value", func() {
				marked := makeSession("marked", "proj", session.StateRunning, base.Add(1*time.Minute))
				marked.Metadata = map[string]string{"kvarn.preview": "pv-1"}
				blank := makeSession("blank", "proj", session.StateRunning, base.Add(2*time.Minute))
				blank.Metadata = map[string]string{"kvarn.preview": ""}
				job := makeSession("job", "proj", session.StateRunning, base.Add(3*time.Minute))
				job.Metadata = map[string]string{"source": "slack"}
				bare := makeSession("bare", "proj", session.StateRunning, base.Add(4*time.Minute))
				for _, s := range []*session.Session{marked, blank, job, bare} {
					Expect(store.CreateSession(ctx, s)).To(Succeed())
				}

				got, err := store.ListSessions(ctx, session.SessionFilter{
					WithoutMetadataKeys: []string{"kvarn.preview"},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(idsOf(got)).To(Equal([]string{"bare", "job"})) // newest first

				// Keys are ORed: carrying any one of them disqualifies a session.
				either, err := store.ListSessions(ctx, session.SessionFilter{
					WithoutMetadataKeys: []string{"kvarn.preview", "source"},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(idsOf(either)).To(Equal([]string{"bare"}))

				// An empty exclusion list constrains nothing.
				all, err := store.ListSessions(ctx, session.SessionFilter{
					WithoutMetadataKeys: []string{},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(all).To(HaveLen(4))
			})
		})

		Describe("attachments", func() {
			withAttachment := func(s *session.Session, name string, data []byte) *session.Session {
				s.Attachments = append(s.Attachments, session.Attachment{
					Name:      name,
					MediaType: "text/plain; charset=utf-8",
					Size:      int64(len(data)),
					SHA256:    attachment.Digest(data),
					Delivery:  attachment.DeliveryVM,
					Data:      data,
				})
				return s
			}

			It("round-trips the description and keeps the content apart", func() {
				data := []byte("spec contents")
				s := withAttachment(makeSession("s1", "proj", session.StatePending, base), "spec.md", data)
				Expect(store.CreateSession(ctx, s)).To(Succeed())

				got, err := store.GetSession(ctx, "s1")
				Expect(err).NotTo(HaveOccurred())
				Expect(got.Attachments).To(HaveLen(1))
				Expect(got.Attachments[0].Name).To(Equal("spec.md"))
				Expect(got.Attachments[0].MediaType).To(Equal("text/plain; charset=utf-8"))
				Expect(got.Attachments[0].Size).To(Equal(int64(len(data))))
				Expect(got.Attachments[0].SHA256).To(Equal(attachment.Digest(data)))
				Expect(got.Attachments[0].Delivery).To(Equal(attachment.DeliveryVM))
				// A read never carries the bytes.
				Expect(got.Attachments[0].Data).To(BeNil())

				listed, err := store.ListSessions(ctx, session.SessionFilter{})
				Expect(err).NotTo(HaveOccurred())
				Expect(listed).To(HaveLen(1))
				Expect(listed[0].Attachments).To(HaveLen(1))
				Expect(listed[0].Attachments[0].Data).To(BeNil())

				content, err := store.AttachmentData(ctx, attachment.Digest(data))
				Expect(err).NotTo(HaveOccurred())
				Expect(content).To(Equal(data))
			})

			It("reads back as nil for a session that carried none", func() {
				Expect(store.CreateSession(ctx, makeSession("s1", "proj", session.StatePending, base))).To(Succeed())

				got, err := store.GetSession(ctx, "s1")
				Expect(err).NotTo(HaveOccurred())
				Expect(got.Attachments).To(BeNil())
			})

			It("stores an empty file", func() {
				s := withAttachment(makeSession("s1", "proj", session.StatePending, base), "empty.txt", nil)
				Expect(store.CreateSession(ctx, s)).To(Succeed())

				content, err := store.AttachmentData(ctx, attachment.Digest(nil))
				Expect(err).NotTo(HaveOccurred())
				Expect(content).To(BeEmpty())
			})

			It("reports content no session stored as not found", func() {
				_, err := store.AttachmentData(ctx, attachment.Digest([]byte("never stored")))
				Expect(err).To(MatchError(session.ErrAttachmentNotFound))
			})

			It("stores nothing for a session the idempotency key refuses", func() {
				first := makeSession("s1", "proj", session.StatePending, base)
				first.IdempotencyKey = "k"
				Expect(store.CreateSession(ctx, first)).To(Succeed())

				data := []byte("only on the refused session")
				second := withAttachment(makeSession("s2", "proj", session.StatePending, base), "a.txt", data)
				second.IdempotencyKey = "k"
				Expect(store.CreateSession(ctx, second)).To(MatchError(session.ErrIdempotencyConflict))

				_, err := store.AttachmentData(ctx, attachment.Digest(data))
				Expect(err).To(MatchError(session.ErrAttachmentNotFound))
			})

			It("prunes content with the last session that names it", func() {
				shared := []byte("sent to both jobs")
				own := []byte("sent to the old job only")
				old := makeSession("old", "p", session.StateCompleted, base.Add(-48*time.Hour))
				withAttachment(old, "shared.txt", shared)
				withAttachment(old, "own.txt", own)
				young := withAttachment(makeSession("young", "p", session.StateCompleted, base), "shared.txt", shared)
				Expect(store.CreateSession(ctx, old)).To(Succeed())
				Expect(store.CreateSession(ctx, young)).To(Succeed())

				n, err := store.PruneTerminalBefore(ctx, base.Add(-24*time.Hour))
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(Equal(1))

				_, err = store.AttachmentData(ctx, attachment.Digest(own))
				Expect(err).To(MatchError(session.ErrAttachmentNotFound))
				content, err := store.AttachmentData(ctx, attachment.Digest(shared))
				Expect(err).NotTo(HaveOccurred())
				Expect(content).To(Equal(shared))

				n, err = store.PruneTerminalBefore(ctx, base.Add(time.Hour))
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(Equal(1))
				_, err = store.AttachmentData(ctx, attachment.Digest(shared))
				Expect(err).To(MatchError(session.ErrAttachmentNotFound))
			})
		})

		It("returns not-found for an unknown session", func() {
			_, err := store.GetSession(ctx, "missing")
			Expect(err).To(MatchError(ContainSubstring("not found")))
		})

		It("assigns per-session monotonic seqs with independent counters", func() {
			a := makeSession("a", "p", session.StateRunning, base)
			b := makeSession("b", "p", session.StateRunning, base)
			Expect(store.CreateSession(ctx, a)).To(Succeed())
			Expect(store.CreateSession(ctx, b)).To(Succeed())

			for i := 1; i <= 3; i++ {
				ev, err := store.AppendEvent(ctx, "a", "agent_message", []byte(fmt.Sprintf(`{"n":%d}`, i)))
				Expect(err).NotTo(HaveOccurred())
				Expect(ev.Seq).To(Equal(int64(i)))
			}
			ev, err := store.AppendEvent(ctx, "b", "agent_message", []byte(`{}`))
			Expect(err).NotTo(HaveOccurred())
			Expect(ev.Seq).To(Equal(int64(1)))

			maxA, err := store.MaxSeq(ctx, "a")
			Expect(err).NotTo(HaveOccurred())
			Expect(maxA).To(Equal(int64(3)))
			maxB, err := store.MaxSeq(ctx, "b")
			Expect(err).NotTo(HaveOccurred())
			Expect(maxB).To(Equal(int64(1)))
		})

		It("lists events in seq order, honoring afterSeq and limit", func() {
			s := makeSession("s", "p", session.StateRunning, base)
			Expect(store.CreateSession(ctx, s)).To(Succeed())
			for i := 1; i <= 5; i++ {
				_, err := store.AppendEvent(ctx, "s", "agent_message", []byte(fmt.Sprintf(`{"n":%d}`, i)))
				Expect(err).NotTo(HaveOccurred())
			}

			all, err := store.ListEvents(ctx, "s", 0, 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(all).To(HaveLen(5))
			for i, ev := range all {
				Expect(ev.Seq).To(Equal(int64(i + 1)))
			}

			after, err := store.ListEvents(ctx, "s", 2, 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(after).To(HaveLen(3))
			Expect(after[0].Seq).To(Equal(int64(3)))

			limited, err := store.ListEvents(ctx, "s", 0, 2)
			Expect(err).NotTo(HaveOccurred())
			Expect(limited).To(HaveLen(2))
			Expect(limited[1].Seq).To(Equal(int64(2)))
		})

		It("filters by project, active-only, limit and cursor", func() {
			// created_at ascending; listing is created_at DESC, id DESC.
			s1 := makeSession("id1", "alpha", session.StateCompleted, base.Add(1*time.Minute))
			s2 := makeSession("id2", "beta", session.StateRunning, base.Add(2*time.Minute))
			s3 := makeSession("id3", "alpha", session.StateRunning, base.Add(3*time.Minute))
			for _, s := range []*session.Session{s1, s2, s3} {
				Expect(store.CreateSession(ctx, s)).To(Succeed())
			}

			byProject, err := store.ListSessions(ctx, session.SessionFilter{Project: "alpha"})
			Expect(err).NotTo(HaveOccurred())
			Expect(byProject).To(HaveLen(2))
			Expect(byProject[0].ID).To(Equal("id3")) // newest first

			active, err := store.ListSessions(ctx, session.SessionFilter{ActiveOnly: true})
			Expect(err).NotTo(HaveOccurred())
			ids := []string{}
			for _, s := range active {
				ids = append(ids, s.ID)
			}
			Expect(ids).To(ConsistOf("id2", "id3"))

			page1, err := store.ListSessions(ctx, session.SessionFilter{Limit: 2})
			Expect(err).NotTo(HaveOccurred())
			Expect(page1).To(HaveLen(2))
			Expect(page1[0].ID).To(Equal("id3"))
			Expect(page1[1].ID).To(Equal("id2"))

			last := page1[len(page1)-1]
			page2, err := store.ListSessions(ctx, session.SessionFilter{
				Limit:          2,
				AfterCreatedAt: last.CreatedAt,
				AfterID:        last.ID,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(page2).To(HaveLen(1))
			Expect(page2[0].ID).To(Equal("id1"))
		})

		It("requeues restartable sessions and fails the rest, appending state_change to each", func() {
			cloning := makeSession("cloning", "p", session.StateCloning, base)
			running := makeSession("run", "p", session.StateRunning, base)
			submitting := makeSession("submit", "p", session.StateSubmitting, base)
			done := makeSession("done", "p", session.StateCompleted, base)
			for _, s := range []*session.Session{cloning, running, submitting, done} {
				Expect(store.CreateSession(ctx, s)).To(Succeed())
			}

			res, err := store.ReconcileStartup(ctx, session.ReconcileOpts{
				RequeueMessage: "requeued", FailError: "orchestrator restarted",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Requeued).To(ConsistOf("cloning"))
			// A run that had spent budget, and one that may already have pushed
			// a branch, are both too late to start over.
			Expect(res.Failed).To(ConsistOf("run", "submit"))

			back, err := store.GetSession(ctx, "cloning")
			Expect(err).NotTo(HaveOccurred())
			Expect(back.State).To(Equal(session.StatePending))
			Expect(back.Attempts).To(Equal(1))
			Expect(back.Error).To(BeEmpty())
			Expect(back.QueuedAt).To(BeTemporally(">", base))

			failed, err := store.GetSession(ctx, "run")
			Expect(err).NotTo(HaveOccurred())
			Expect(failed.State).To(Equal(session.StateFailed))
			Expect(failed.Error).To(Equal("orchestrator restarted"))

			for _, id := range []string{"cloning", "run", "submit"} {
				evs, err := store.ListEvents(ctx, id, 0, 0)
				Expect(err).NotTo(HaveOccurred())
				Expect(evs).To(HaveLen(1))
				Expect(evs[0].Kind).To(Equal("state_change"))
			}

			// The terminal session is untouched, and the requeued one is now
			// pending so a second pass leaves it in the backlog rather than
			// charging it another attempt.
			res2, err := store.ReconcileStartup(ctx, session.ReconcileOpts{FailError: "again"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res2.Requeued).To(BeEmpty())
			Expect(res2.Failed).To(BeEmpty())

			doneEvs, err := store.ListEvents(ctx, "done", 0, 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(doneEvs).To(BeEmpty())
		})

		It("fails a restartable session that has used up its attempts", func() {
			s := makeSession("looper", "p", session.StateSetup, base)
			s.Attempts = 3
			Expect(store.CreateSession(ctx, s)).To(Succeed())

			res, err := store.ReconcileStartup(ctx, session.ReconcileOpts{
				MaxAttempts: 3, FailError: "orchestrator restarted",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Requeued).To(BeEmpty())
			Expect(res.Failed).To(ConsistOf("looper"))

			got, err := store.GetSession(ctx, "looper")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.State).To(Equal(session.StateFailed))
			Expect(got.Error).To(ContainSubstring("gave up after 3 attempts"))
		})

		It("carries spend into a requeued run so a retry cannot recharge the cap", func() {
			s := makeSession("spent", "p", session.StateSetup, base)
			s.Cost = cost.Report{InputTokens: 100, TotalUSD: 2.5}
			Expect(store.CreateSession(ctx, s)).To(Succeed())

			_, err := store.ReconcileStartup(ctx, session.ReconcileOpts{RequeueMessage: "requeued"})
			Expect(err).NotTo(HaveOccurred())

			got, err := store.GetSession(ctx, "spent")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.State).To(Equal(session.StatePending))
			Expect(got.Cost.TotalUSD).To(Equal(2.5))
		})

		Describe("backlog", func() {
			// queued builds a pending session that entered the backlog at the
			// given time with the given priority.
			queued := func(id string, project string, priority int, at time.Time) *session.Session {
				s := makeSession(id, project, session.StatePending, at)
				s.Priority = priority
				s.QueuedAt = at
				return s
			}

			It("counts and lists only pending sessions", func() {
				Expect(store.CreateSession(ctx, queued("a", "p", 0, base))).To(Succeed())
				Expect(store.CreateSession(ctx, makeSession("b", "p", session.StateRunning, base))).To(Succeed())

				n, err := store.CountPending(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(Equal(1))

				got, err := store.ListPending(ctx, session.PendingQuery{Now: base})
				Expect(err).NotTo(HaveOccurred())
				Expect(idsOf(got)).To(Equal([]string{"a"}))
			})

			It("orders by priority first and arrival second", func() {
				Expect(store.CreateSession(ctx, queued("old-low", "p", 0, base))).To(Succeed())
				Expect(store.CreateSession(ctx, queued("new-high", "p", 5, base.Add(time.Minute)))).To(Succeed())
				Expect(store.CreateSession(ctx, queued("old-high", "p", 5, base))).To(Succeed())

				got, err := store.ListPending(ctx, session.PendingQuery{Now: base.Add(time.Minute)})
				Expect(err).NotTo(HaveOccurred())
				Expect(idsOf(got)).To(Equal([]string{"old-high", "new-high", "old-low"}))
			})

			It("ages a waiting entry up to, but never past, the highest priority queued", func() {
				Expect(store.CreateSession(ctx, queued("waiting", "p", 0, base))).To(Succeed())
				Expect(store.CreateSession(ctx, queued("important", "p", 2, base.Add(time.Hour)))).To(Succeed())

				q := session.PendingQuery{Now: base.Add(time.Hour), AgeStep: 10 * time.Minute}
				got, err := store.ListPending(ctx, q)
				Expect(err).NotTo(HaveOccurred())
				// Six age steps would put it at 6, but the clamp holds it at 2
				// and the tie falls to arrival — which the waiting entry wins.
				Expect(idsOf(got)).To(Equal([]string{"waiting", "important"}))
			})

			It("honours the limit", func() {
				for i := range 3 {
					Expect(store.CreateSession(ctx, queued(fmt.Sprintf("s%d", i), "p", 0, base.Add(time.Duration(i)*time.Second)))).To(Succeed())
				}
				got, err := store.ListPending(ctx, session.PendingQuery{Now: base, Limit: 2})
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(HaveLen(2))
			})

			It("reorders a pending entry and refuses one that has been dispatched", func() {
				Expect(store.CreateSession(ctx, queued("waiting", "p", 1, base))).To(Succeed())
				Expect(store.CreateSession(ctx, queued("ahead", "p", 5, base))).To(Succeed())

				previous, ok, err := store.UpdatePendingPriority(ctx, "waiting", 9)
				Expect(err).NotTo(HaveOccurred())
				Expect(ok).To(BeTrue())
				Expect(previous).To(Equal(1))

				got, err := store.ListPending(ctx, session.PendingQuery{Now: base})
				Expect(err).NotTo(HaveOccurred())
				Expect(idsOf(got)).To(Equal([]string{"waiting", "ahead"}))

				// Once claimed the value orders nothing, so the write is
				// refused rather than silently applied.
				claimed, _, err := store.TransitionPending(ctx, "ahead", session.PendingTransition{
					State: session.StateQueued,
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(claimed).To(BeTrue())

				_, ok, err = store.UpdatePendingPriority(ctx, "ahead", 100)
				Expect(err).NotTo(HaveOccurred())
				Expect(ok).To(BeFalse())

				after, err := store.GetSession(ctx, "ahead")
				Expect(err).NotTo(HaveOccurred())
				Expect(after.Priority).To(Equal(5))
			})

			It("lets exactly one caller transition a pending session", func() {
				Expect(store.CreateSession(ctx, queued("race", "p", 0, base))).To(Succeed())

				won, ev, err := store.TransitionPending(ctx, "race", session.PendingTransition{
					State: session.StateQueued, Message: "dispatched",
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(won).To(BeTrue())
				Expect(ev.Kind).To(Equal("state_change"))
				Expect(ev.Seq).To(Equal(int64(1)))

				// The loser is told it lost rather than handed an error.
				won2, _, err := store.TransitionPending(ctx, "race", session.PendingTransition{
					State: session.StateCancelled, Message: "too late",
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(won2).To(BeFalse())

				got, err := store.GetSession(ctx, "race")
				Expect(err).NotTo(HaveOccurred())
				Expect(got.State).To(Equal(session.StateQueued))
				Expect(got.Message).To(Equal("dispatched"))
			})

			It("reports a miss for a session that was never pending", func() {
				Expect(store.CreateSession(ctx, makeSession("busy", "p", session.StateRunning, base))).To(Succeed())
				won, _, err := store.TransitionPending(ctx, "busy", session.PendingTransition{State: session.StateCancelled})
				Expect(err).NotTo(HaveOccurred())
				Expect(won).To(BeFalse())
			})

			Describe("RequeueRun", func() {
				It("returns a run in a restartable state to the backlog", func() {
					Expect(store.CreateSession(ctx,
						makeSession("cloning", "p", session.StateCloning, base))).To(Succeed())

					ok, ev, err := store.RequeueRun(ctx, "cloning", session.RequeueOpts{
						Message: "host draining",
					})
					Expect(err).NotTo(HaveOccurred())
					Expect(ok).To(BeTrue())
					Expect(ev.Kind).To(Equal("state_change"))

					got, err := store.GetSession(ctx, "cloning")
					Expect(err).NotTo(HaveOccurred())
					Expect(got.State).To(Equal(session.StatePending))
					Expect(got.Message).To(Equal("host draining"))
					// The wait restarts: the entry is measured from when it
					// re-entered the backlog, not from the original submission.
					Expect(got.QueuedAt).To(BeTemporally(">", base))
					Expect(got.Attempts).To(Equal(1))
				})

				// A run that reached StateRunning has spent against its cost
				// cap and holds agent work, so a drain may not silently re-run
				// it however the caller asked.
				DescribeTable("refuses a run that is past the restartable states",
					func(state session.State) {
						Expect(store.CreateSession(ctx, makeSession("id", "p", state, base))).To(Succeed())
						ok, _, err := store.RequeueRun(ctx, "id", session.RequeueOpts{})
						Expect(err).NotTo(HaveOccurred())
						Expect(ok).To(BeFalse())

						got, err := store.GetSession(ctx, "id")
						Expect(err).NotTo(HaveOccurred())
						Expect(got.State).To(Equal(state))
					},
					Entry("running", session.StateRunning),
					Entry("validating", session.StateValidating),
					Entry("submitting", session.StateSubmitting),
					Entry("completed", session.StateCompleted),
					Entry("failed", session.StateFailed),
					// Already in the backlog: there is nothing to send back,
					// and requeueing would charge it an attempt it never spent.
					Entry("pending", session.StatePending),
				)

				It("refuses a run that has used up its attempts", func() {
					sess := makeSession("spent", "p", session.StateSetup, base)
					sess.Attempts = 3
					Expect(store.CreateSession(ctx, sess)).To(Succeed())

					ok, _, err := store.RequeueRun(ctx, "spent", session.RequeueOpts{MaxAttempts: 3})
					Expect(err).NotTo(HaveOccurred())
					Expect(ok).To(BeFalse())

					got, err := store.GetSession(ctx, "spent")
					Expect(err).NotTo(HaveOccurred())
					Expect(got.State).To(Equal(session.StateSetup))
				})

				It("requeues below the attempt cap", func() {
					sess := makeSession("room", "p", session.StateSetup, base)
					sess.Attempts = 1
					Expect(store.CreateSession(ctx, sess)).To(Succeed())

					ok, _, err := store.RequeueRun(ctx, "room", session.RequeueOpts{MaxAttempts: 3})
					Expect(err).NotTo(HaveOccurred())
					Expect(ok).To(BeTrue())

					got, err := store.GetSession(ctx, "room")
					Expect(err).NotTo(HaveOccurred())
					Expect(got.Attempts).To(Equal(2))
				})

				It("clears a previous error so the entry does not look failed", func() {
					sess := makeSession("dirty", "p", session.StateQueued, base)
					sess.Error = "an earlier attempt failed"
					Expect(store.CreateSession(ctx, sess)).To(Succeed())

					ok, _, err := store.RequeueRun(ctx, "dirty", session.RequeueOpts{Message: "drained"})
					Expect(err).NotTo(HaveOccurred())
					Expect(ok).To(BeTrue())

					got, err := store.GetSession(ctx, "dirty")
					Expect(err).NotTo(HaveOccurred())
					Expect(got.Error).To(BeEmpty())
				})
			})

			It("expires entries queued before the cutoff and leaves the rest", func() {
				Expect(store.CreateSession(ctx, queued("stale", "p", 0, base.Add(-48*time.Hour)))).To(Succeed())
				Expect(store.CreateSession(ctx, queued("fresh", "p", 0, base))).To(Succeed())

				ids, err := store.ExpirePending(ctx, base.Add(-24*time.Hour), "waited too long")
				Expect(err).NotTo(HaveOccurred())
				Expect(ids).To(ConsistOf("stale"))

				got, err := store.GetSession(ctx, "stale")
				Expect(err).NotTo(HaveOccurred())
				Expect(got.State).To(Equal(session.StateFailed))
				Expect(got.Error).To(Equal("waited too long"))

				n, err := store.CountPending(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(Equal(1))
			})
		})

		It("treats a cancelled session as terminal", func() {
			cancelled := makeSession("cancelled", "p", session.StateCancelled, base.Add(-48*time.Hour))
			Expect(store.CreateSession(ctx, cancelled)).To(Succeed())

			active, err := store.ListSessions(ctx, session.SessionFilter{ActiveOnly: true})
			Expect(err).NotTo(HaveOccurred())
			Expect(active).To(BeEmpty())

			// Startup reconciliation leaves it alone rather than flipping it to
			// failed, and retention prunes it like any other finished session.
			res, err := store.ReconcileStartup(ctx, session.ReconcileOpts{FailError: "orchestrator restarted"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Requeued).To(BeEmpty())
			Expect(res.Failed).To(BeEmpty())

			n, err := store.PruneTerminalBefore(ctx, base.Add(-24*time.Hour))
			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(Equal(1))
		})

		It("yields a gapless seq range under concurrent AppendEvent", func() {
			s := makeSession("s", "p", session.StateRunning, base)
			Expect(store.CreateSession(ctx, s)).To(Succeed())

			const n = 50
			var wg sync.WaitGroup
			seqs := make([]int64, n)
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					defer GinkgoRecover()
					ev, err := store.AppendEvent(ctx, "s", "agent_message", []byte(`{}`))
					Expect(err).NotTo(HaveOccurred())
					seqs[i] = ev.Seq
				}(i)
			}
			wg.Wait()

			sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
			for i := 0; i < n; i++ {
				Expect(seqs[i]).To(Equal(int64(i+1)), "expected gapless seq range")
			}
		})

		Describe("deliveries", func() {
			newDelivery := func(id string) *session.Delivery {
				return &session.Delivery{
					SessionID:     id,
					Plan:          []byte(`{"push":{"branch":"kvarn/` + id + `"}}`),
					Attempts:      2,
					NextAttemptAt: base.Add(5 * time.Minute),
					Deadline:      base.Add(24 * time.Hour),
					LastError:     "forge returned 503",
				}
			}

			It("round-trips every field", func() {
				Expect(store.CreateSession(ctx, makeSession("s1", "p", session.StateSubmitting, base))).To(Succeed())
				before := time.Now().Add(-time.Second)
				d := newDelivery("s1")
				Expect(store.SaveDelivery(ctx, d)).To(Succeed())
				Expect(d.CreatedAt).NotTo(BeZero(), "the first save sets CreatedAt")
				Expect(d.UpdatedAt).NotTo(BeZero())

				list, err := store.ListDeliveries(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(list).To(HaveLen(1))
				got := list[0]
				Expect(got.SessionID).To(Equal("s1"))
				Expect(got.Plan).To(MatchJSON(`{"push":{"branch":"kvarn/s1"}}`))
				Expect(got.Attempts).To(Equal(2))
				Expect(got.NextAttemptAt.Equal(base.Add(5 * time.Minute))).To(BeTrue())
				Expect(got.Deadline.Equal(base.Add(24 * time.Hour))).To(BeTrue())
				Expect(got.LastError).To(Equal("forge returned 503"))
				Expect(got.CreatedAt).To(BeTemporally(">", before))
				Expect(got.CreatedAt.Equal(d.CreatedAt)).To(BeTrue())
				Expect(got.UpdatedAt.Equal(d.UpdatedAt)).To(BeTrue())
			})

			It("keeps a CreatedAt the caller set on the first save", func() {
				Expect(store.CreateSession(ctx, makeSession("s1", "p", session.StateSubmitting, base))).To(Succeed())
				d := newDelivery("s1")
				d.CreatedAt = base
				Expect(store.SaveDelivery(ctx, d)).To(Succeed())

				list, err := store.ListDeliveries(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(list).To(HaveLen(1))
				Expect(list[0].CreatedAt.Equal(base)).To(BeTrue())
			})

			It("replaces the fields on a second save but keeps CreatedAt", func() {
				Expect(store.CreateSession(ctx, makeSession("s1", "p", session.StateSubmitting, base))).To(Succeed())
				d := newDelivery("s1")
				Expect(store.SaveDelivery(ctx, d)).To(Succeed())
				firstCreated, firstUpdated := d.CreatedAt, d.UpdatedAt

				time.Sleep(2 * time.Millisecond)
				again := &session.Delivery{
					SessionID:     "s1",
					Plan:          []byte(`{"push":{"done":true}}`),
					Attempts:      3,
					NextAttemptAt: base.Add(10 * time.Minute),
					Deadline:      base.Add(48 * time.Hour),
					// A later CreatedAt does not move the stored one.
					CreatedAt: base.Add(time.Hour),
				}
				Expect(store.SaveDelivery(ctx, again)).To(Succeed())
				Expect(again.CreatedAt.Equal(firstCreated)).To(BeTrue())

				list, err := store.ListDeliveries(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(list).To(HaveLen(1))
				got := list[0]
				Expect(got.Plan).To(MatchJSON(`{"push":{"done":true}}`))
				Expect(got.Attempts).To(Equal(3))
				Expect(got.NextAttemptAt.Equal(base.Add(10 * time.Minute))).To(BeTrue())
				Expect(got.Deadline.Equal(base.Add(48 * time.Hour))).To(BeTrue())
				Expect(got.LastError).To(BeEmpty())
				Expect(got.CreatedAt.Equal(firstCreated)).To(BeTrue())
				Expect(got.UpdatedAt).To(BeTemporally(">", firstUpdated))
			})

			It("refuses a delivery for a session that does not exist", func() {
				err := store.SaveDelivery(ctx, newDelivery("ghost"))
				Expect(err).To(MatchError(ContainSubstring("not found")))

				list, err := store.ListDeliveries(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(list).To(BeEmpty())
			})

			It("deletes a delivery, and deleting a missing one is not an error", func() {
				Expect(store.CreateSession(ctx, makeSession("s1", "p", session.StateSubmitting, base))).To(Succeed())
				Expect(store.SaveDelivery(ctx, newDelivery("s1"))).To(Succeed())

				Expect(store.DeleteDelivery(ctx, "s1")).To(Succeed())
				list, err := store.ListDeliveries(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(list).To(BeEmpty())

				Expect(store.DeleteDelivery(ctx, "s1")).To(Succeed())
				Expect(store.DeleteDelivery(ctx, "never")).To(Succeed())
			})

			It("lists the oldest delivery first, then by session id", func() {
				for _, id := range []string{"a", "b", "c"} {
					Expect(store.CreateSession(ctx, makeSession(id, "p", session.StateSubmitting, base))).To(Succeed())
				}
				c := newDelivery("c")
				c.CreatedAt = base
				b := newDelivery("b")
				b.CreatedAt = base.Add(time.Minute)
				a := newDelivery("a")
				a.CreatedAt = base.Add(time.Minute)
				for _, d := range []*session.Delivery{b, a, c} {
					Expect(store.SaveDelivery(ctx, d)).To(Succeed())
				}

				list, err := store.ListDeliveries(ctx)
				Expect(err).NotTo(HaveOccurred())
				ids := make([]string, len(list))
				for i, d := range list {
					ids[i] = d.SessionID
				}
				Expect(ids).To(Equal([]string{"c", "a", "b"}))
			})

			It("keeps startup reconciliation away from a session with a delivery", func() {
				delivering := makeSession("delivering", "p", session.StateSubmitting, base)
				stranded := makeSession("stranded", "p", session.StateSubmitting, base)
				for _, s := range []*session.Session{delivering, stranded} {
					Expect(store.CreateSession(ctx, s)).To(Succeed())
				}
				Expect(store.SaveDelivery(ctx, newDelivery("delivering"))).To(Succeed())

				res, err := store.ReconcileStartup(ctx, session.ReconcileOpts{
					RequeueMessage: "requeued", FailError: "orchestrator restarted",
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(res.Requeued).To(BeEmpty())
				Expect(res.Failed).To(ConsistOf("stranded"))

				got, err := store.GetSession(ctx, "delivering")
				Expect(err).NotTo(HaveOccurred())
				Expect(got.State).To(Equal(session.StateSubmitting))
				Expect(got.Error).To(BeEmpty())
				evs, err := store.ListEvents(ctx, "delivering", 0, 0)
				Expect(err).NotTo(HaveOccurred())
				Expect(evs).To(BeEmpty())

				list, err := store.ListDeliveries(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(list).To(HaveLen(1))
				Expect(list[0].SessionID).To(Equal("delivering"))
			})

			It("removes a delivery with the session it belongs to when that session is pruned", func() {
				oldDone := makeSession("oldDone", "p", session.StateCompleted, base.Add(-48*time.Hour))
				newDone := makeSession("newDone", "p", session.StateCompleted, base)
				for _, s := range []*session.Session{oldDone, newDone} {
					Expect(store.CreateSession(ctx, s)).To(Succeed())
				}
				Expect(store.SaveDelivery(ctx, newDelivery("oldDone"))).To(Succeed())
				Expect(store.SaveDelivery(ctx, newDelivery("newDone"))).To(Succeed())

				n, err := store.PruneTerminalBefore(ctx, base.Add(-24*time.Hour))
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(Equal(1))

				list, err := store.ListDeliveries(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(list).To(HaveLen(1))
				Expect(list[0].SessionID).To(Equal("newDone"))
			})
		})

		Describe("abandoned branches", func() {
			branch := func(project, name string, at time.Time) *session.AbandonedBranch {
				return &session.AbandonedBranch{
					Project:     project,
					Branch:      name,
					SessionID:   "s-" + name,
					Commit:      "c0ffee" + name,
					AbandonedAt: at,
				}
			}

			It("round-trips every field", func() {
				b := branch("p", "kvarn/a", base)
				Expect(store.SaveAbandonedBranch(ctx, b)).To(Succeed())

				list, err := store.ListAbandonedBranches(ctx, base.Add(time.Second))
				Expect(err).NotTo(HaveOccurred())
				Expect(list).To(HaveLen(1))
				Expect(*list[0]).To(Equal(*b))
			})

			It("sets AbandonedAt to now when the caller leaves it zero", func() {
				before := time.Now().Add(-time.Second)
				b := branch("p", "kvarn/a", time.Time{})
				Expect(store.SaveAbandonedBranch(ctx, b)).To(Succeed())
				Expect(b.AbandonedAt).To(BeTemporally(">", before))

				list, err := store.ListAbandonedBranches(ctx, time.Now().Add(time.Second))
				Expect(err).NotTo(HaveOccurred())
				Expect(list).To(HaveLen(1))
				Expect(list[0].AbandonedAt.Equal(b.AbandonedAt)).To(BeTrue())
			})

			It("lists only the records abandoned before the cutoff, oldest first", func() {
				Expect(store.SaveAbandonedBranch(ctx, branch("p", "kvarn/new", base))).To(Succeed())
				Expect(store.SaveAbandonedBranch(ctx, branch("p", "kvarn/older", base.Add(-2*time.Hour)))).To(Succeed())
				Expect(store.SaveAbandonedBranch(ctx, branch("q", "kvarn/old", base.Add(-time.Hour)))).To(Succeed())

				list, err := store.ListAbandonedBranches(ctx, base)
				Expect(err).NotTo(HaveOccurred())
				names := make([]string, len(list))
				for i, b := range list {
					names[i] = b.Project + ":" + b.Branch
				}
				Expect(names).To(Equal([]string{"p:kvarn/older", "q:kvarn/old"}))
			})

			It("replaces the record for the same project and branch", func() {
				Expect(store.SaveAbandonedBranch(ctx, branch("p", "kvarn/a", base.Add(-time.Hour)))).To(Succeed())
				again := branch("p", "kvarn/a", base)
				again.SessionID, again.Commit = "s2", "beef"
				Expect(store.SaveAbandonedBranch(ctx, again)).To(Succeed())
				// The same branch name in another project is another record.
				Expect(store.SaveAbandonedBranch(ctx, branch("q", "kvarn/a", base))).To(Succeed())

				list, err := store.ListAbandonedBranches(ctx, base.Add(time.Second))
				Expect(err).NotTo(HaveOccurred())
				Expect(list).To(HaveLen(2))
				Expect(*list[0]).To(Equal(*again))
				Expect(list[1].Project).To(Equal("q"))
			})

			It("deletes one record and accepts a delete of one that does not exist", func() {
				Expect(store.SaveAbandonedBranch(ctx, branch("p", "kvarn/a", base))).To(Succeed())
				Expect(store.SaveAbandonedBranch(ctx, branch("p", "kvarn/b", base))).To(Succeed())

				Expect(store.DeleteAbandonedBranch(ctx, "p", "kvarn/a")).To(Succeed())
				Expect(store.DeleteAbandonedBranch(ctx, "p", "kvarn/a")).To(Succeed())

				list, err := store.ListAbandonedBranches(ctx, base.Add(time.Second))
				Expect(err).NotTo(HaveOccurred())
				Expect(list).To(HaveLen(1))
				Expect(list[0].Branch).To(Equal("kvarn/b"))
			})

			It("keeps the record when its session is pruned", func() {
				Expect(store.CreateSession(ctx, makeSession("gone", "p", session.StateFailed, base.Add(-48*time.Hour)))).To(Succeed())
				b := branch("p", "kvarn/a", base.Add(-48*time.Hour))
				b.SessionID = "gone"
				Expect(store.SaveAbandonedBranch(ctx, b)).To(Succeed())

				n, err := store.PruneTerminalBefore(ctx, base.Add(-24*time.Hour))
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(Equal(1))

				list, err := store.ListAbandonedBranches(ctx, base)
				Expect(err).NotTo(HaveOccurred())
				Expect(list).To(HaveLen(1))
				Expect(list[0].SessionID).To(Equal("gone"))
			})
		})

		Describe("interactive sessions", func() {
			interactive := func(id string, state session.State) *session.Session {
				s := makeSession(id, "p", state, base)
				s.Interactive = true
				return s
			}
			// appendTurn records a turn event the way the orchestrator does,
			// through a Manager over the same store.
			appendTurn := func(id string, ev session.TurnEvent) {
				mgr := session.NewManager(store)
				Expect(mgr.EmitEvent(ctx, id, ev)).To(Succeed())
			}

			It("round-trips the interactive marker and keeps it across updates", func() {
				Expect(store.CreateSession(ctx, interactive("chat", session.StatePending))).To(Succeed())
				Expect(store.CreateSession(ctx, makeSession("job", "p", session.StatePending, base))).To(Succeed())

				got, err := store.GetSession(ctx, "chat")
				Expect(err).NotTo(HaveOccurred())
				Expect(got.Interactive).To(BeTrue())

				got.Interactive = false
				got.State = session.StateAwaitingInput
				Expect(store.UpdateSession(ctx, got)).To(Succeed())
				reread, err := store.GetSession(ctx, "chat")
				Expect(err).NotTo(HaveOccurred())
				Expect(reread.Interactive).To(BeTrue(), "set at creation and never rewritten")
				Expect(reread.State).To(Equal(session.StateAwaitingInput))

				job, err := store.GetSession(ctx, "job")
				Expect(err).NotTo(HaveOccurred())
				Expect(job.Interactive).To(BeFalse())
			})

			It("lists the interactive states as active", func() {
				for _, st := range []session.State{
					session.StateAwaitingInput, session.StateSuspending,
					session.StateSuspended, session.StateResuming,
				} {
					Expect(store.CreateSession(ctx, interactive(string(st), st))).To(Succeed())
				}
				Expect(store.CreateSession(ctx, interactive("closed", session.StateCompleted))).To(Succeed())

				active, err := store.ListSessions(ctx, session.SessionFilter{ActiveOnly: true})
				Expect(err).NotTo(HaveOccurred())
				Expect(idsOf(active)).To(ConsistOf("awaiting_input", "suspending", "suspended", "resuming"))

				suspended, err := store.ListSessions(ctx, session.SessionFilter{
					States: []session.State{session.StateSuspended},
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(idsOf(suspended)).To(ConsistOf("suspended"))
			})

			Describe("ReconcileStartup", func() {
				opts := session.ReconcileOpts{
					RequeueMessage: "requeued",
					FailError:      "orchestrator restarted",
					SuspendMessage: "suspended after restart",
				}

				It("suspends an interactive session in any live state and leaves the others as before", func() {
					for _, s := range []*session.Session{
						interactive("chat-cloning", session.StateCloning),
						interactive("chat-running", session.StateRunning),
						interactive("chat-awaiting", session.StateAwaitingInput),
						interactive("chat-suspending", session.StateSuspending),
						interactive("chat-resuming", session.StateResuming),
						interactive("chat-submitting", session.StateSubmitting),
						makeSession("job-cloning", "p", session.StateCloning, base),
						makeSession("job-running", "p", session.StateRunning, base),
					} {
						Expect(store.CreateSession(ctx, s)).To(Succeed())
					}

					res, err := store.ReconcileStartup(ctx, opts)
					Expect(err).NotTo(HaveOccurred())
					Expect(res.Suspended).To(Equal([]string{
						"chat-awaiting", "chat-cloning", "chat-resuming",
						"chat-running", "chat-submitting", "chat-suspending",
					}))
					Expect(res.Requeued).To(ConsistOf("job-cloning"))
					Expect(res.Failed).To(ConsistOf("job-running"))

					for _, id := range res.Suspended {
						got, err := store.GetSession(ctx, id)
						Expect(err).NotTo(HaveOccurred())
						Expect(got.State).To(Equal(session.StateSuspended), id)
						Expect(got.Message).To(Equal("suspended after restart"))
						Expect(got.Error).To(BeEmpty())
						Expect(got.Attempts).To(Equal(0), "a suspend is not a dispatch attempt")

						evs, err := store.ListEvents(ctx, id, 0, 0)
						Expect(err).NotTo(HaveOccurred())
						Expect(evs).To(HaveLen(1))
						Expect(evs[0].Kind).To(Equal("state_change"))
					}
				})

				It("closes an open turn as interrupted before the state change", func() {
					Expect(store.CreateSession(ctx, interactive("chat", session.StateRunning))).To(Succeed())
					appendTurn("chat", session.TurnEvent{SessionID: "chat", Phase: session.TurnStarted, Turn: 1})
					appendTurn("chat", session.TurnEvent{
						SessionID: "chat", Phase: session.TurnEnded, Turn: 1, Outcome: session.TurnOutcomeReply,
					})
					appendTurn("chat", session.TurnEvent{SessionID: "chat", Phase: session.TurnStarted, Turn: 2})

					_, err := store.ReconcileStartup(ctx, opts)
					Expect(err).NotTo(HaveOccurred())

					mgr := session.NewManager(store)
					evs, err := mgr.ListEvents(ctx, "chat", 3, 0)
					Expect(err).NotTo(HaveOccurred())
					Expect(evs).To(HaveLen(2))
					Expect(evs[0].Event).To(Equal(session.TurnEvent{
						SessionID: "chat", Phase: session.TurnEnded, Turn: 2,
						Outcome: session.TurnOutcomeInterrupted, Error: "suspended after restart",
					}))
					sc, ok := evs[1].Event.(session.StateChangeEvent)
					Expect(ok).To(BeTrue())
					Expect(sc.Session.State).To(Equal(session.StateSuspended))
				})

				It("adds no turn event when the newest turn has ended", func() {
					Expect(store.CreateSession(ctx, interactive("chat", session.StateAwaitingInput))).To(Succeed())
					appendTurn("chat", session.TurnEvent{SessionID: "chat", Phase: session.TurnStarted, Turn: 1})
					appendTurn("chat", session.TurnEvent{
						SessionID: "chat", Phase: session.TurnEnded, Turn: 1,
						Outcome: session.TurnOutcomeInputRequested,
					})

					_, err := store.ReconcileStartup(ctx, opts)
					Expect(err).NotTo(HaveOccurred())

					evs, err := store.ListEvents(ctx, "chat", 2, 0)
					Expect(err).NotTo(HaveOccurred())
					Expect(evs).To(HaveLen(1))
					Expect(evs[0].Kind).To(Equal("state_change"))
				})

				It("leaves pending, suspended and terminal interactive sessions alone", func() {
					for _, s := range []*session.Session{
						interactive("chat-pending", session.StatePending),
						interactive("chat-suspended", session.StateSuspended),
						interactive("chat-closed", session.StateCompleted),
					} {
						Expect(store.CreateSession(ctx, s)).To(Succeed())
					}

					res, err := store.ReconcileStartup(ctx, opts)
					Expect(err).NotTo(HaveOccurred())
					Expect(res.Suspended).To(BeEmpty())
					Expect(res.Requeued).To(BeEmpty())
					Expect(res.Failed).To(BeEmpty())

					for _, id := range []string{"chat-pending", "chat-suspended", "chat-closed"} {
						evs, err := store.ListEvents(ctx, id, 0, 0)
						Expect(err).NotTo(HaveOccurred())
						Expect(evs).To(BeEmpty(), id)
					}
				})

				It("suspends an interactive session that has a delivery and keeps the delivery", func() {
					Expect(store.CreateSession(ctx, interactive("chat-delivering", session.StateAwaitingInput))).To(Succeed())
					Expect(store.SaveDelivery(ctx, &session.Delivery{
						SessionID: "chat-delivering", Plan: []byte(`{}`),
						NextAttemptAt: base, Deadline: base.Add(time.Hour),
					})).To(Succeed())

					res, err := store.ReconcileStartup(ctx, opts)
					Expect(err).NotTo(HaveOccurred())
					Expect(res.Suspended).To(Equal([]string{"chat-delivering"}))

					got, err := store.GetSession(ctx, "chat-delivering")
					Expect(err).NotTo(HaveOccurred())
					Expect(got.State).To(Equal(session.StateSuspended))
					list, err := store.ListDeliveries(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(list).To(HaveLen(1))
					Expect(list[0].SessionID).To(Equal("chat-delivering"))
				})
			})

			Describe("transcripts", func() {
				It("stores, replaces and reads back a large transcript", func() {
					Expect(store.CreateSession(ctx, interactive("chat", session.StateRunning))).To(Succeed())

					_, err := store.GetTranscript(ctx, "chat")
					Expect(err).To(MatchError(session.ErrTranscriptNotFound))

					big := make([]byte, 5<<20)
					for i := range big {
						big[i] = byte(i % 251)
					}
					Expect(store.PutTranscript(ctx, "chat", big)).To(Succeed())
					got, err := store.GetTranscript(ctx, "chat")
					Expect(err).NotTo(HaveOccurred())
					Expect(got).To(Equal(big))

					Expect(store.PutTranscript(ctx, "chat", []byte(`[{"role":"user"}]`))).To(Succeed())
					got, err = store.GetTranscript(ctx, "chat")
					Expect(err).NotTo(HaveOccurred())
					Expect(string(got)).To(Equal(`[{"role":"user"}]`))
				})

				It("refuses a transcript for a session that does not exist", func() {
					Expect(store.PutTranscript(ctx, "ghost", []byte("x"))).To(HaveOccurred())
				})
			})

			Describe("budget override", func() {
				It("stores a raised session total that UpdateSession does not undo", func() {
					Expect(store.CreateSession(ctx, interactive("chat", session.StateAwaitingInput))).To(Succeed())
					got, err := store.GetSession(ctx, "chat")
					Expect(err).NotTo(HaveOccurred())
					Expect(got.BudgetMaxUSD).To(BeZero(), "a new session runs on its configured budget")

					// A copy read before the raise, written back after it.
					stale, err := store.GetSession(ctx, "chat")
					Expect(err).NotTo(HaveOccurred())

					Expect(store.SetBudget(ctx, "chat", 42.5)).To(Succeed())
					got, err = store.GetSession(ctx, "chat")
					Expect(err).NotTo(HaveOccurred())
					Expect(got.BudgetMaxUSD).To(Equal(42.5))

					stale.Message = "turn ended"
					Expect(store.UpdateSession(ctx, stale)).To(Succeed())
					got, err = store.GetSession(ctx, "chat")
					Expect(err).NotTo(HaveOccurred())
					Expect(got.Message).To(Equal("turn ended"))
					Expect(got.BudgetMaxUSD).To(Equal(42.5))

					listed, err := store.ListSessions(ctx, session.SessionFilter{})
					Expect(err).NotTo(HaveOccurred())
					Expect(listed).To(HaveLen(1))
					Expect(listed[0].BudgetMaxUSD).To(Equal(42.5))
				})

				It("refuses a budget for a session that does not exist", func() {
					Expect(store.SetBudget(ctx, "ghost", 10)).To(HaveOccurred())
				})
			})

			Describe("preview decision", func() {
				It("stores the first decision only, and UpdateSession does not undo it", func() {
					sess := interactive("chat", session.StateAwaitingInput)
					sess.PreviewRequest = session.PreviewOn
					Expect(store.CreateSession(ctx, sess)).To(Succeed())
					got, err := store.GetSession(ctx, "chat")
					Expect(err).NotTo(HaveOccurred())
					Expect(got.PreviewRequest).To(Equal(session.PreviewOn))
					Expect(got.PreviewDecision).To(Equal(session.PreviewDefault), "nothing is decided before the first boot")

					stale, err := store.GetSession(ctx, "chat")
					Expect(err).NotTo(HaveOccurred())

					Expect(store.DecidePreview(ctx, "chat", session.PreviewOn, "ab12cd34")).To(Succeed())
					Expect(store.DecidePreview(ctx, "chat", session.PreviewOff, "")).To(MatchError(session.ErrPreviewDecided))

					stale.Message = "turn ended"
					Expect(store.UpdateSession(ctx, stale)).To(Succeed())

					got, err = store.GetSession(ctx, "chat")
					Expect(err).NotTo(HaveOccurred())
					Expect(got.Message).To(Equal("turn ended"))
					Expect(got.PreviewDecision).To(Equal(session.PreviewOn))
					Expect(got.PreviewLabel).To(Equal("ab12cd34"))

					listed, err := store.ListSessions(ctx, session.SessionFilter{})
					Expect(err).NotTo(HaveOccurred())
					Expect(listed[0].PreviewLabel).To(Equal("ab12cd34"))
				})

				It("refuses a decision for a session that does not exist", func() {
					err := store.DecidePreview(ctx, "ghost", session.PreviewOff, "")
					Expect(err).To(HaveOccurred())
					Expect(err).NotTo(MatchError(session.ErrPreviewDecided))
				})
			})

			Describe("suspend info", func() {
				It("saves, replaces, reads and deletes the record", func() {
					Expect(store.CreateSession(ctx, interactive("chat", session.StateSuspended))).To(Succeed())

					_, err := store.GetSuspendInfo(ctx, "chat")
					Expect(err).To(MatchError(session.ErrSuspendInfoNotFound))

					info := &session.SuspendInfo{
						SessionID:        "chat",
						SnapshotDir:      "/var/lib/kvarn/suspend/chat",
						ClonePath:        "/var/lib/kvarn/sessions/chat",
						BaseCommit:       "base000",
						CheckpointCommit: "ckpt111",
						HeadCommit:       "head111",
					}
					Expect(store.SaveSuspendInfo(ctx, info)).To(Succeed())
					Expect(info.UpdatedAt.IsZero()).To(BeFalse())

					got, err := store.GetSuspendInfo(ctx, "chat")
					Expect(err).NotTo(HaveOccurred())
					Expect(*got).To(Equal(*info))

					// A cold-only suspend clears the snapshot directory.
					info.SnapshotDir = ""
					info.CheckpointCommit = "ckpt222"
					info.HeadCommit = "head222"
					Expect(store.SaveSuspendInfo(ctx, info)).To(Succeed())
					got, err = store.GetSuspendInfo(ctx, "chat")
					Expect(err).NotTo(HaveOccurred())
					Expect(got.SnapshotDir).To(BeEmpty())
					Expect(got.CheckpointCommit).To(Equal("ckpt222"))
					Expect(got.HeadCommit).To(Equal("head222"))
					Expect(got.BaseCommit).To(Equal("base000"))

					Expect(store.DeleteSuspendInfo(ctx, "chat")).To(Succeed())
					Expect(store.DeleteSuspendInfo(ctx, "chat")).To(Succeed())
					_, err = store.GetSuspendInfo(ctx, "chat")
					Expect(err).To(MatchError(session.ErrSuspendInfoNotFound))
				})

				It("refuses a record for a session that does not exist", func() {
					Expect(store.SaveSuspendInfo(ctx, &session.SuspendInfo{SessionID: "ghost"})).To(HaveOccurred())
				})
			})

			Describe("user messages", func() {
				message := func(id, key string, atts ...session.Attachment) session.MessageAppend {
					return session.MessageAppend{
						SessionID:      id,
						IdempotencyKey: key,
						Attachments:    atts,
						Kind:           "user_message",
						Payload:        []byte(fmt.Sprintf(`{"session_id":%q,"text":"m"}`, id)),
					}
				}

				It("records a message once per idempotency key and session", func() {
					Expect(store.CreateSession(ctx, interactive("a", session.StateAwaitingInput))).To(Succeed())
					Expect(store.CreateSession(ctx, interactive("b", session.StateAwaitingInput))).To(Succeed())

					first, dup, err := store.AppendUserMessage(ctx, message("a", "k1"))
					Expect(err).NotTo(HaveOccurred())
					Expect(dup).To(BeFalse())
					Expect(first.Seq).To(Equal(int64(1)))

					again, dup, err := store.AppendUserMessage(ctx, message("a", "k1"))
					Expect(err).NotTo(HaveOccurred())
					Expect(dup).To(BeTrue())
					Expect(again.Seq).To(Equal(first.Seq))
					Expect(again.Kind).To(Equal("user_message"))
					Expect(again.Payload).To(Equal(first.Payload))

					// The same key in another session is a different message.
					other, dup, err := store.AppendUserMessage(ctx, message("b", "k1"))
					Expect(err).NotTo(HaveOccurred())
					Expect(dup).To(BeFalse())
					Expect(other.Seq).To(Equal(int64(1)))

					// A message without a key claims nothing.
					for range 2 {
						_, dup, err := store.AppendUserMessage(ctx, message("a", ""))
						Expect(err).NotTo(HaveOccurred())
						Expect(dup).To(BeFalse())
					}
					max, err := store.MaxSeq(ctx, "a")
					Expect(err).NotTo(HaveOccurred())
					Expect(max).To(Equal(int64(3)))
				})

				It("refuses a message for a session that does not exist", func() {
					_, _, err := store.AppendUserMessage(ctx, message("ghost", "k"))
					Expect(err).To(HaveOccurred())
				})

				It("keeps message attachments until the session is pruned", func() {
					chat := interactive("chat", session.StateCompleted)
					chat.CreatedAt = base.Add(-48 * time.Hour)
					Expect(store.CreateSession(ctx, chat)).To(Succeed())
					att := session.Attachment{Name: "log.txt", SHA256: "sha-log", Size: 3, Data: []byte("log")}
					empty := session.Attachment{Name: "empty.txt", SHA256: "sha-empty", Data: nil}
					_, _, err := store.AppendUserMessage(ctx, message("chat", "k", att, empty, att))
					Expect(err).NotTo(HaveOccurred())

					data, err := store.AttachmentData(ctx, "sha-log")
					Expect(err).NotTo(HaveOccurred())
					Expect(string(data)).To(Equal("log"))
					data, err = store.AttachmentData(ctx, "sha-empty")
					Expect(err).NotTo(HaveOccurred())
					Expect(data).To(BeEmpty())

					// Pruning an unrelated session keeps content a message
					// still names.
					other := makeSession("other", "p", session.StateCompleted, base.Add(-48*time.Hour))
					other.Attachments = []session.Attachment{{Name: "x", SHA256: "sha-other", Data: []byte("x")}}
					Expect(store.CreateSession(ctx, other)).To(Succeed())
					Expect(store.PutTranscript(ctx, "chat", []byte("t"))).To(Succeed())
					Expect(store.SaveSuspendInfo(ctx, &session.SuspendInfo{SessionID: "chat"})).To(Succeed())

					n, err := store.PruneTerminalBefore(ctx, base.Add(-24*time.Hour))
					Expect(err).NotTo(HaveOccurred())
					Expect(n).To(Equal(2))

					for _, sha := range []string{"sha-log", "sha-empty", "sha-other"} {
						_, err := store.AttachmentData(ctx, sha)
						Expect(err).To(MatchError(session.ErrAttachmentNotFound), sha)
					}
					_, err = store.GetTranscript(ctx, "chat")
					Expect(err).To(MatchError(session.ErrTranscriptNotFound))
					_, err = store.GetSuspendInfo(ctx, "chat")
					Expect(err).To(MatchError(session.ErrSuspendInfoNotFound))
				})

				It("keeps message attachments while their session lives", func() {
					Expect(store.CreateSession(ctx, interactive("chat", session.StateAwaitingInput))).To(Succeed())
					att := session.Attachment{Name: "log.txt", SHA256: "sha-log", Data: []byte("log")}
					_, _, err := store.AppendUserMessage(ctx, message("chat", "", att))
					Expect(err).NotTo(HaveOccurred())

					old := makeSession("old", "p", session.StateCompleted, base.Add(-48*time.Hour))
					Expect(store.CreateSession(ctx, old)).To(Succeed())
					n, err := store.PruneTerminalBefore(ctx, base.Add(-24*time.Hour))
					Expect(err).NotTo(HaveOccurred())
					Expect(n).To(Equal(1))

					data, err := store.AttachmentData(ctx, "sha-log")
					Expect(err).NotTo(HaveOccurred())
					Expect(string(data)).To(Equal("log"))
				})
			})
		})

		It("prunes only terminal sessions older than the cutoff and cascades events", func() {
			oldDone := makeSession("oldDone", "p", session.StateCompleted, base.Add(-48*time.Hour))
			newDone := makeSession("newDone", "p", session.StateCompleted, base)
			oldRunning := makeSession("oldRunning", "p", session.StateRunning, base.Add(-48*time.Hour))
			for _, s := range []*session.Session{oldDone, newDone, oldRunning} {
				Expect(store.CreateSession(ctx, s)).To(Succeed())
			}
			_, err := store.AppendEvent(ctx, "oldDone", "agent_message", []byte(`{}`))
			Expect(err).NotTo(HaveOccurred())

			cutoff := base.Add(-24 * time.Hour)
			n, err := store.PruneTerminalBefore(ctx, cutoff)
			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(Equal(1))

			_, err = store.GetSession(ctx, "oldDone")
			Expect(err).To(HaveOccurred())
			// Its events cascaded away.
			evs, err := store.ListEvents(ctx, "oldDone", 0, 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(evs).To(BeEmpty())

			// Newer terminal + old non-terminal survive.
			_, err = store.GetSession(ctx, "newDone")
			Expect(err).NotTo(HaveOccurred())
			_, err = store.GetSession(ctx, "oldRunning")
			Expect(err).NotTo(HaveOccurred())
		})
	})
}

var _ = DescribeStore("memStore", func() session.Store {
	return session.NewMemStore()
})

var _ = DescribeStore("sqlite", func() session.Store {
	store, err := sqlitestore.New(filepath.Join(GinkgoT().TempDir(), "sessions.db"))
	Expect(err).NotTo(HaveOccurred())
	return store
})
