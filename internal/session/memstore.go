package session

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"
)

// memStore is an in-memory Store implementation used in tests. It round-trips
// sessions through the codec row helpers so it exercises the same encoding path
// as the SQLite store.
type memStore struct {
	mu       sync.Mutex
	sessions map[string]Row
	events   map[string][]PersistedEvent
	// blobs holds attachment content by digest, apart from the rows, the
	// same way the SQLite store keeps it in its own table.
	blobs map[string][]byte
	// deliveries holds one delivery per session id. Each value is a copy,
	// with times at microsecond precision, so the store reads back what the
	// SQLite store does.
	deliveries map[string]Delivery
	// transcripts holds the agent transcript per session id.
	transcripts map[string][]byte
	// suspend holds one SuspendInfo per session id, at microsecond
	// precision like the deliveries.
	suspend map[string]SuspendInfo
	// messageKeys maps a session id to the idempotency keys of its user
	// messages and the seq of the event each one claimed.
	messageKeys map[string]map[string]int64
	// messageBlobs maps a session id to the digests of the attachments its
	// user messages carried, so pruning keeps that content while the session
	// exists.
	messageBlobs map[string][]string
	// abandoned holds the abandoned branch records by project and branch.
	// Pruning a session leaves them, as the SQLite store does.
	abandoned map[abandonedKey]AbandonedBranch
}

// abandonedKey identifies an abandoned branch record.
type abandonedKey struct{ project, branch string }

// newMemStore creates an empty in-memory store.
func newMemStore() *memStore {
	return &memStore{
		sessions:     make(map[string]Row),
		events:       make(map[string][]PersistedEvent),
		blobs:        make(map[string][]byte),
		deliveries:   make(map[string]Delivery),
		transcripts:  make(map[string][]byte),
		suspend:      make(map[string]SuspendInfo),
		messageKeys:  make(map[string]map[string]int64),
		messageBlobs: make(map[string][]string),
		abandoned:    make(map[abandonedKey]AbandonedBranch),
	}
}

// NewMemStore returns an in-memory Store. Exported for the Store conformance
// suite and other tests that need a Store without a Manager.
func NewMemStore() Store { return newMemStore() }

func (m *memStore) CreateSession(_ context.Context, s *Session) error {
	row, err := SessionToRow(s)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[s.ID]; ok {
		return fmt.Errorf("session %q already exists", s.ID)
	}
	if s.IdempotencyKey != "" {
		for _, existing := range m.sessions {
			if existing.ProjectName == s.ProjectName && existing.IdempotencyKey == s.IdempotencyKey {
				return ErrIdempotencyConflict
			}
		}
	}
	m.sessions[s.ID] = row
	for _, a := range s.Attachments {
		if _, ok := m.blobs[a.SHA256]; !ok {
			m.blobs[a.SHA256] = slices.Clone(a.Data)
		}
	}
	return nil
}

func (m *memStore) AttachmentData(_ context.Context, sha256 string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.blobs[sha256]
	if !ok {
		return nil, ErrAttachmentNotFound
	}
	return slices.Clone(data), nil
}

func (m *memStore) FindByIdempotencyKey(_ context.Context, project, key string) (*Session, error) {
	if key == "" {
		return nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, row := range m.sessions {
		if row.ProjectName == project && row.IdempotencyKey == key {
			return RowToSession(row)
		}
	}
	return nil, nil
}

func (m *memStore) GetSession(_ context.Context, id string) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.sessions[id]
	if !ok {
		return nil, fmt.Errorf("session %q not found", id)
	}
	return RowToSession(row)
}

func (m *memStore) UpdateSession(_ context.Context, s *Session) error {
	row, err := SessionToRow(s)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stored, ok := m.sessions[s.ID]
	if !ok {
		return fmt.Errorf("session %q not found", s.ID)
	}
	// Only a run's mutable fields are written, matching the column list the
	// SQLite store's UPDATE names. What a submission fixed — its prompt, mode,
	// metadata, and the queue columns the backlog operations own — is read back
	// from the stored row, so an ordinary state update along a job's path cannot
	// rewrite the record of what was asked for.
	stored.State = row.State
	stored.Message = row.Message
	stored.Error = row.Error
	stored.PullRequestURL = row.PullRequestURL
	stored.PRRef = row.PRRef
	stored.HeadBranch = row.HeadBranch
	stored.BaseBranch = row.BaseBranch
	stored.CostJSON = row.CostJSON
	stored.Result = row.Result
	stored.PRWrittenJSON = row.PRWrittenJSON
	stored.UpdatedAt = row.UpdatedAt
	m.sessions[s.ID] = stored
	return nil
}

func (m *memStore) ListSessions(_ context.Context, filter SessionFilter) ([]*Session, error) {
	m.mu.Lock()
	rows := make([]Row, 0, len(m.sessions))
	for _, r := range m.sessions {
		rows = append(rows, r)
	}
	m.mu.Unlock()

	// Order by (created_at DESC, id DESC) to match the SQLite indexes and give
	// keyset pagination a total order.
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CreatedAt != rows[j].CreatedAt {
			return rows[i].CreatedAt > rows[j].CreatedAt
		}
		return rows[i].ID > rows[j].ID
	})

	var cursorMicros int64
	hasCursor := !filter.AfterCreatedAt.IsZero() || filter.AfterID != ""
	if hasCursor {
		cursorMicros = ToMicros(filter.AfterCreatedAt)
	}

	var createdAfter int64
	if !filter.CreatedAfter.IsZero() {
		createdAfter = ToMicros(filter.CreatedAfter)
	}

	var out []*Session
	for _, r := range rows {
		if filter.Project != "" && r.ProjectName != filter.Project {
			continue
		}
		if filter.PRRef != "" && r.PRRef != filter.PRRef {
			continue
		}
		if filter.Mode != "" && r.Mode != filter.Mode {
			continue
		}
		if len(filter.States) > 0 && !slices.Contains(filter.States, State(r.State)) {
			continue
		}
		if filter.ActiveOnly && State(r.State).IsTerminal() {
			continue
		}
		if createdAfter != 0 && r.CreatedAt <= createdAfter {
			continue
		}
		if match, err := metadataMatches(r.MetadataJSON, filter.Metadata); err != nil {
			return nil, err
		} else if !match {
			continue
		}
		if excluded, err := metadataHasAnyKey(r.MetadataJSON, filter.WithoutMetadataKeys); err != nil {
			return nil, err
		} else if excluded {
			continue
		}
		if hasCursor {
			// Strictly after the cursor in DESC order: (created, id) < cursor.
			if r.CreatedAt > cursorMicros || (r.CreatedAt == cursorMicros && r.ID >= filter.AfterID) {
				continue
			}
		}
		s, err := RowToSession(r)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
		if filter.Limit > 0 && len(out) >= filter.Limit {
			break
		}
	}
	return out, nil
}

// metadataMatches reports whether a row's stored annotations contain every pair
// in want, matched exactly — the Go statement of the EXISTS predicate the SQLite
// store builds, so the conformance suite proves one rule rather than two.
func metadataMatches(metadataJSON string, want map[string]string) (bool, error) {
	if len(want) == 0 {
		return true, nil
	}
	var have map[string]string
	if metadataJSON != "" && metadataJSON != "{}" {
		if err := json.Unmarshal([]byte(metadataJSON), &have); err != nil {
			return false, fmt.Errorf("unmarshal metadata: %w", err)
		}
	}
	for k, v := range want {
		if got, ok := have[k]; !ok || got != v {
			return false, nil
		}
	}
	return true, nil
}

// metadataHasAnyKey reports whether a row's stored annotations carry any of the
// given keys, whatever value they hold — the Go statement of the NOT EXISTS
// predicate the SQLite store builds for WithoutMetadataKeys.
func metadataHasAnyKey(metadataJSON string, keys []string) (bool, error) {
	if len(keys) == 0 {
		return false, nil
	}
	var have map[string]string
	if metadataJSON != "" && metadataJSON != "{}" {
		if err := json.Unmarshal([]byte(metadataJSON), &have); err != nil {
			return false, fmt.Errorf("unmarshal metadata: %w", err)
		}
	}
	for _, k := range keys {
		if _, ok := have[k]; ok {
			return true, nil
		}
	}
	return false, nil
}

func (m *memStore) AppendEvent(_ context.Context, sessionID, kind string, payload []byte) (PersistedEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[sessionID]; !ok {
		return PersistedEvent{}, fmt.Errorf("session %q not found", sessionID)
	}
	seq := int64(len(m.events[sessionID])) + 1
	ev := PersistedEvent{
		SessionID:  sessionID,
		Seq:        seq,
		Kind:       kind,
		Payload:    append([]byte(nil), payload...),
		RecordedAt: time.Now().UTC(),
	}
	m.events[sessionID] = append(m.events[sessionID], ev)
	return ev, nil
}

func (m *memStore) AppendUserMessage(_ context.Context, msg MessageAppend) (PersistedEvent, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[msg.SessionID]; !ok {
		return PersistedEvent{}, false, fmt.Errorf("session %q not found", msg.SessionID)
	}
	if msg.IdempotencyKey != "" {
		if seq, ok := m.messageKeys[msg.SessionID][msg.IdempotencyKey]; ok {
			ev := m.events[msg.SessionID][seq-1]
			ev.Payload = slices.Clone(ev.Payload)
			return ev, true, nil
		}
	}
	for _, a := range msg.Attachments {
		if _, ok := m.blobs[a.SHA256]; !ok {
			data := slices.Clone(a.Data)
			if data == nil {
				data = []byte{}
			}
			m.blobs[a.SHA256] = data
		}
		m.messageBlobs[msg.SessionID] = append(m.messageBlobs[msg.SessionID], a.SHA256)
	}
	ev := PersistedEvent{
		SessionID:  msg.SessionID,
		Seq:        int64(len(m.events[msg.SessionID])) + 1,
		Kind:       msg.Kind,
		Payload:    slices.Clone(msg.Payload),
		RecordedAt: time.Now().UTC(),
	}
	m.events[msg.SessionID] = append(m.events[msg.SessionID], ev)
	if msg.IdempotencyKey != "" {
		if m.messageKeys[msg.SessionID] == nil {
			m.messageKeys[msg.SessionID] = make(map[string]int64)
		}
		m.messageKeys[msg.SessionID][msg.IdempotencyKey] = ev.Seq
	}
	return ev, false, nil
}

func (m *memStore) SetBudget(_ context.Context, id string, maxUSD float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.sessions[id]
	if !ok {
		return fmt.Errorf("session %q not found", id)
	}
	row.BudgetMaxUSD = maxUSD
	m.sessions[id] = row
	return nil
}

func (m *memStore) DecidePreview(_ context.Context, id string, decision PreviewChoice, label string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.sessions[id]
	if !ok {
		return fmt.Errorf("session %q not found", id)
	}
	if row.PreviewDecision != "" {
		return ErrPreviewDecided
	}
	row.PreviewDecision = string(decision)
	row.PreviewLabel = label
	m.sessions[id] = row
	return nil
}

func (m *memStore) PutTranscript(_ context.Context, sessionID string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[sessionID]; !ok {
		return fmt.Errorf("session %q not found", sessionID)
	}
	stored := slices.Clone(data)
	if stored == nil {
		stored = []byte{}
	}
	m.transcripts[sessionID] = stored
	return nil
}

func (m *memStore) GetTranscript(_ context.Context, sessionID string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.transcripts[sessionID]
	if !ok {
		return nil, ErrTranscriptNotFound
	}
	return slices.Clone(data), nil
}

func (m *memStore) SaveSuspendInfo(_ context.Context, info *SuspendInfo) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[info.SessionID]; !ok {
		return fmt.Errorf("session %q not found", info.SessionID)
	}
	stored := *info
	stored.UpdatedAt = microsUTC(time.Now())
	m.suspend[info.SessionID] = stored
	info.UpdatedAt = stored.UpdatedAt
	return nil
}

func (m *memStore) GetSuspendInfo(_ context.Context, sessionID string) (*SuspendInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	info, ok := m.suspend[sessionID]
	if !ok {
		return nil, ErrSuspendInfoNotFound
	}
	return &info, nil
}

func (m *memStore) DeleteSuspendInfo(_ context.Context, sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.suspend, sessionID)
	return nil
}

func (m *memStore) ListEvents(_ context.Context, sessionID string, afterSeq int64, limit int) ([]PersistedEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []PersistedEvent
	for _, ev := range m.events[sessionID] {
		if ev.Seq <= afterSeq {
			continue
		}
		cp := ev
		cp.Payload = append([]byte(nil), ev.Payload...)
		out = append(out, cp)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (m *memStore) MaxSeq(_ context.Context, sessionID string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return int64(len(m.events[sessionID])), nil
}

func (m *memStore) ListPending(_ context.Context, q PendingQuery) ([]*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var pending []*Session
	for _, r := range m.sessions {
		if State(r.State) != StatePending {
			continue
		}
		s, err := RowToSession(r)
		if err != nil {
			return nil, err
		}
		pending = append(pending, s)
	}

	// Effective priority with the same aging and clamp as the SQLite store's
	// ORDER BY, so a test that exercises ordering here proves the same rule.
	ceiling := PendingCeiling(pending)
	sort.SliceStable(pending, func(i, j int) bool {
		pi, pj := q.EffectivePriority(pending[i], ceiling), q.EffectivePriority(pending[j], ceiling)
		if pi != pj {
			return pi > pj
		}
		return pending[i].QueuedAt.Before(pending[j].QueuedAt)
	})

	if q.Limit > 0 && len(pending) > q.Limit {
		pending = pending[:q.Limit]
	}
	return pending, nil
}

func (m *memStore) UpdatePendingPriority(_ context.Context, id string, priority int) (int, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.sessions[id]
	if !ok || State(row.State) != StatePending {
		return 0, false, nil
	}
	previous := row.Priority
	row.Priority = priority
	row.UpdatedAt = ToMicros(time.Now())
	m.sessions[id] = row
	return previous, true, nil
}

func (m *memStore) CountPending(_ context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.sessions {
		if State(r.State) == StatePending {
			n++
		}
	}
	return n, nil
}

func (m *memStore) TransitionPending(_ context.Context, id string, to PendingTransition) (bool, PersistedEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.sessions[id]
	if !ok || State(row.State) != StatePending {
		return false, PersistedEvent{}, nil
	}
	sess, err := RowToSession(row)
	if err != nil {
		return false, PersistedEvent{}, err
	}
	sess.State = to.State
	sess.Message = to.Message
	sess.Error = to.Error
	ev, err := m.applyTransitionLocked(sess, time.Now().UTC())
	if err != nil {
		return false, PersistedEvent{}, err
	}
	return true, ev, nil
}

func (m *memStore) RequeueRun(_ context.Context, id string, opts RequeueOpts) (bool, PersistedEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.sessions[id]
	if !ok || !State(row.State).IsRestartable() {
		return false, PersistedEvent{}, nil
	}
	sess, err := RowToSession(row)
	if err != nil {
		return false, PersistedEvent{}, err
	}
	if opts.MaxAttempts > 0 && sess.Attempts >= opts.MaxAttempts {
		return false, PersistedEvent{}, nil
	}
	sess.Attempts++
	sess.State = StatePending
	sess.Message = opts.Message
	sess.Error = ""
	sess.QueuedAt = time.Now().UTC()
	ev, err := m.applyTransitionLocked(sess, time.Now().UTC())
	if err != nil {
		return false, PersistedEvent{}, err
	}
	return true, ev, nil
}

func (m *memStore) ExpirePending(_ context.Context, cutoff time.Time, reason string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoffMicros := ToMicros(cutoff)
	now := time.Now().UTC()
	var ids []string
	for id, row := range m.sessions {
		if State(row.State) != StatePending || row.QueuedAt >= cutoffMicros {
			continue
		}
		sess, err := RowToSession(row)
		if err != nil {
			return nil, err
		}
		sess.State = StateFailed
		sess.Error = reason
		if _, err := m.applyTransitionLocked(sess, now); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func (m *memStore) ReconcileStartup(_ context.Context, opts ReconcileOpts) (ReconcileResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result ReconcileResult
	now := time.Now().UTC()
	for id, row := range m.sessions {
		state := State(row.State)
		if state.IsTerminal() || state == StatePending {
			continue
		}
		// A suspended interactive session is already where reconciliation
		// would put it.
		if row.Interactive && state == StateSuspended {
			continue
		}
		// A one-shot session with a delivery resumes its delivery instead. An
		// interactive one is suspended all the same: its delivery does not
		// end it.
		if _, ok := m.deliveries[id]; ok && !row.Interactive {
			continue
		}
		sess, err := RowToSession(row)
		if err != nil {
			return ReconcileResult{}, err
		}
		if sess.Interactive {
			if err := m.suspendInterruptedLocked(sess, opts, now); err != nil {
				return ReconcileResult{}, err
			}
			result.Suspended = append(result.Suspended, id)
			continue
		}
		requeue := state.IsRestartable()
		if requeue && opts.MaxAttempts > 0 && sess.Attempts >= opts.MaxAttempts {
			requeue = false
		}
		if requeue {
			sess.Attempts++
			sess.State = StatePending
			sess.Message = opts.RequeueMessage
			sess.Error = ""
			sess.QueuedAt = now
			result.Requeued = append(result.Requeued, id)
		} else {
			sess.State = StateFailed
			sess.Error = opts.FailError
			if opts.MaxAttempts > 0 && sess.Attempts >= opts.MaxAttempts {
				sess.Error = fmt.Sprintf("%s (gave up after %d attempts)", opts.FailError, sess.Attempts)
			}
			result.Failed = append(result.Failed, id)
		}
		if _, err := m.applyTransitionLocked(sess, now); err != nil {
			return ReconcileResult{}, err
		}
	}
	sort.Strings(result.Requeued)
	sort.Strings(result.Failed)
	sort.Strings(result.Suspended)
	return result, nil
}

// suspendInterruptedLocked moves an interactive session a dead orchestrator
// left behind to StateSuspended, closing its open turn first. Caller holds
// m.mu.
func (m *memStore) suspendInterruptedLocked(sess *Session, opts ReconcileOpts, now time.Time) error {
	var lastTurn []byte
	evs := m.events[sess.ID]
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == TurnEventKind {
			lastTurn = evs[i].Payload
			break
		}
	}
	kind, payload, open, err := InterruptedTurn(sess.ID, lastTurn, opts.SuspendMessage)
	if err != nil {
		return err
	}
	if open {
		m.events[sess.ID] = append(evs, PersistedEvent{
			SessionID:  sess.ID,
			Seq:        int64(len(evs)) + 1,
			Kind:       kind,
			Payload:    payload,
			RecordedAt: now,
		})
	}
	sess.State = StateSuspended
	sess.Message = opts.SuspendMessage
	sess.Error = ""
	_, err = m.applyTransitionLocked(sess, now)
	return err
}

// applyTransitionLocked persists an already-mutated session and appends the
// state_change event recording it. Caller holds m.mu.
func (m *memStore) applyTransitionLocked(sess *Session, now time.Time) (PersistedEvent, error) {
	sess.UpdatedAt = now
	row, err := SessionToRow(sess)
	if err != nil {
		return PersistedEvent{}, err
	}
	m.sessions[sess.ID] = row

	_, payload, _, err := encodeEvent(StateChangeEvent{Session: sess})
	if err != nil {
		return PersistedEvent{}, err
	}
	ev := PersistedEvent{
		SessionID:  sess.ID,
		Seq:        int64(len(m.events[sess.ID])) + 1,
		Kind:       kindStateChange,
		Payload:    payload,
		RecordedAt: now,
	}
	m.events[sess.ID] = append(m.events[sess.ID], ev)
	return ev, nil
}

func (m *memStore) SaveDelivery(_ context.Context, d *Delivery) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[d.SessionID]; !ok {
		return fmt.Errorf("session %q not found", d.SessionID)
	}
	now := microsUTC(time.Now())
	createdAt := microsUTC(d.CreatedAt)
	if existing, ok := m.deliveries[d.SessionID]; ok {
		createdAt = existing.CreatedAt
	} else if d.CreatedAt.IsZero() {
		createdAt = now
	}
	stored := copyDelivery(*d)
	if stored.Plan == nil {
		stored.Plan = []byte{}
	}
	stored.NextAttemptAt = microsUTC(d.NextAttemptAt)
	stored.Deadline = microsUTC(d.Deadline)
	stored.CreatedAt = createdAt
	stored.UpdatedAt = now
	m.deliveries[d.SessionID] = stored
	d.CreatedAt = createdAt
	d.UpdatedAt = now
	return nil
}

func (m *memStore) ListDeliveries(_ context.Context) ([]*Delivery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Delivery, 0, len(m.deliveries))
	for _, d := range m.deliveries {
		cp := copyDelivery(d)
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out, nil
}

func (m *memStore) DeleteDelivery(_ context.Context, sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.deliveries, sessionID)
	return nil
}

func (m *memStore) SaveAbandonedBranch(_ context.Context, b *AbandonedBranch) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	at := microsUTC(b.AbandonedAt)
	if b.AbandonedAt.IsZero() {
		at = microsUTC(time.Now())
	}
	stored := *b
	stored.AbandonedAt = at
	m.abandoned[abandonedKey{b.Project, b.Branch}] = stored
	b.AbandonedAt = at
	return nil
}

func (m *memStore) ListAbandonedBranches(_ context.Context, cutoff time.Time) ([]*AbandonedBranch, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	limit := ToMicros(cutoff)
	var out []*AbandonedBranch
	for _, b := range m.abandoned {
		if ToMicros(b.AbandonedAt) >= limit {
			continue
		}
		cp := b
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].AbandonedAt.Equal(out[j].AbandonedAt) {
			return out[i].AbandonedAt.Before(out[j].AbandonedAt)
		}
		if out[i].Project != out[j].Project {
			return out[i].Project < out[j].Project
		}
		return out[i].Branch < out[j].Branch
	})
	return out, nil
}

func (m *memStore) DeleteAbandonedBranch(_ context.Context, project, branch string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.abandoned, abandonedKey{project, branch})
	return nil
}

// copyDelivery returns d with its own copy of Plan, so neither the caller nor
// the store can change what the other holds.
func copyDelivery(d Delivery) Delivery {
	d.Plan = slices.Clone(d.Plan)
	return d
}

// microsUTC rounds t to the precision the SQLite store keeps.
func microsUTC(t time.Time) time.Time { return FromMicros(ToMicros(t)) }

func (m *memStore) PruneTerminalBefore(_ context.Context, cutoff time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoffMicros := ToMicros(cutoff)
	n := 0
	for id, row := range m.sessions {
		if !State(row.State).IsTerminal() {
			continue
		}
		if row.CreatedAt >= cutoffMicros {
			continue
		}
		delete(m.sessions, id)
		delete(m.events, id)     // events cascade
		delete(m.deliveries, id) // and so does the delivery
		delete(m.transcripts, id)
		delete(m.suspend, id)
		delete(m.messageKeys, id)
		delete(m.messageBlobs, id)
		n++
	}
	if n > 0 {
		if err := m.pruneBlobsLocked(); err != nil {
			return n, err
		}
	}
	return n, nil
}

// pruneBlobsLocked deletes attachment content no remaining session or message
// refers to.
func (m *memStore) pruneBlobsLocked() error {
	used := make(map[string]bool)
	for _, row := range m.sessions {
		sess, err := RowToSession(row)
		if err != nil {
			return err
		}
		for _, a := range sess.Attachments {
			used[a.SHA256] = true
		}
	}
	for _, shas := range m.messageBlobs {
		for _, sha := range shas {
			used[sha] = true
		}
	}
	for sha := range m.blobs {
		if !used[sha] {
			delete(m.blobs, sha)
		}
	}
	return nil
}

func (m *memStore) Close() error { return nil }
