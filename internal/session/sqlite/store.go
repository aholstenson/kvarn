// Package sqlite implements the session.Store interface on top of a pure-Go
// SQLite database (modernc.org/sqlite, CGo-free so it cross-compiles for the
// per-arch embedrunner builds). It provides durable session records plus a
// per-session monotonic event log.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aholstenson/kvarn/internal/session"
	modernc "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	_ "modernc.org/sqlite"
)

// Store persists sessions and their event logs in a single SQLite database.
type Store struct {
	db *sql.DB
}

// terminalStates renders the final states as a placeholder list plus its
// arguments, for the `state IN (...)` / `state NOT IN (...)` predicates. It is
// derived from session.TerminalStates so the queries follow that set.
func terminalStates() (string, []any) {
	states := session.TerminalStates()
	placeholders := make([]string, len(states))
	args := make([]any, len(states))
	for i, st := range states {
		placeholders[i] = "?"
		args[i] = string(st)
	}
	return strings.Join(placeholders, ", "), args
}

var _ session.Store = (*Store)(nil)

// New opens (creating if necessary) the sessions database at path and applies
// any pending migrations. The containing directory is created 0700 and the
// database file is chmod'd 0600 since it holds prompt/PR data.
func New(path string) (*Store, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create sessions dir: %w", err)
	}

	dsn := "file:" + path + "?" + strings.Join([]string{
		"_pragma=journal_mode(WAL)",
		"_pragma=busy_timeout(5000)",
		"_pragma=foreign_keys(1)",
		"_pragma=synchronous(NORMAL)",
	}, "&")

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sessions db: %w", err)
	}
	// Low write volume; a single connection keeps writes serialized and avoids
	// SQLITE_BUSY between connections. Revisit with a small pool if poll/watch
	// reads contend.
	db.SetMaxOpenConns(1)

	// migrate runs the first query, which lazily creates the database file;
	// chmod afterwards so the path exists. Single-process access keeps the
	// brief default-perms window harmless.
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate sessions db: %w", err)
	}

	if err := os.Chmod(path, 0o600); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("chmod sessions db: %w", err)
	}

	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) CreateSession(ctx context.Context, sess *session.Session) (retErr error) {
	row, err := session.SessionToRow(sess)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin create session: %w", err)
	}
	defer func() {
		if retErr != nil {
			_ = tx.Rollback()
		}
	}()
	for _, a := range sess.Attachments {
		data := a.Data
		if data == nil {
			// The column is NOT NULL, and an empty file is still a file.
			data = []byte{}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO attachment_blobs (sha256, data) VALUES (?, ?) ON CONFLICT (sha256) DO NOTHING`,
			a.SHA256, data); err != nil {
			return fmt.Errorf("insert attachment %q: %w", a.Name, err)
		}
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO sessions
		   (id, project_name, prompt, mode, mode_spec_json, result_text, state, message, error,
		    pull_request_url, pr_ref, head_branch, base_branch, parent_session_id, cost_json,
		    created_at, updated_at,
		    key_id, priority, attempts, queued_at, idempotency_key, continuation, metadata_json,
		    validation_json, attachments_json, pr_written_json, interactive, budget_max_usd,
		    preview_request, preview_decision, preview_label)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		row.ID, row.ProjectName, row.Prompt, row.Mode, row.ModeSpecJSON, row.Result,
		row.State, row.Message,
		row.Error, row.PullRequestURL, row.PRRef, row.HeadBranch, row.BaseBranch,
		row.ParentSessionID, row.CostJSON, row.CreatedAt, row.UpdatedAt,
		row.KeyID, row.Priority, row.Attempts, row.QueuedAt, row.IdempotencyKey,
		row.Continuation, row.MetadataJSON, row.ValidationJSON, row.AttachmentsJSON,
		row.PRWrittenJSON, row.Interactive, row.BudgetMaxUSD,
		row.PreviewRequest, row.PreviewDecision, row.PreviewLabel,
	)
	if isUniqueViolation(err) {
		return session.ErrIdempotencyConflict
	}
	if err != nil {
		return fmt.Errorf("insert session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit create session: %w", err)
	}
	return nil
}

// AttachmentData returns stored attachment content by its digest.
func (s *Store) AttachmentData(ctx context.Context, sha256 string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT data FROM attachment_blobs WHERE sha256 = ?`, sha256).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, session.ErrAttachmentNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read attachment: %w", err)
	}
	return data, nil
}

// FindByIdempotencyKey resolves the session that claimed key within project.
func (s *Store) FindByIdempotencyKey(ctx context.Context, project, key string) (*session.Session, error) {
	if key == "" {
		return nil, nil
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+sessionColumns+` FROM sessions WHERE project_name = ? AND idempotency_key = ?`,
		project, key)
	sess, err := scanSession(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return sess, nil
}

const sessionColumns = `id, project_name, prompt, mode, mode_spec_json, result_text, state, ` +
	`message, error, pull_request_url, ` +
	`pr_ref, head_branch, base_branch, parent_session_id, cost_json, created_at, updated_at, ` +
	`key_id, priority, attempts, queued_at, idempotency_key, continuation, metadata_json, ` +
	`validation_json, attachments_json, pr_written_json, interactive, budget_max_usd, ` +
	`preview_request, preview_decision, preview_label`

func scanSession(scan func(dest ...any) error) (*session.Session, error) {
	var r session.Row
	if err := scan(&r.ID, &r.ProjectName, &r.Prompt, &r.Mode, &r.ModeSpecJSON, &r.Result,
		&r.State, &r.Message,
		&r.Error, &r.PullRequestURL, &r.PRRef, &r.HeadBranch, &r.BaseBranch,
		&r.ParentSessionID, &r.CostJSON, &r.CreatedAt, &r.UpdatedAt,
		&r.KeyID, &r.Priority, &r.Attempts, &r.QueuedAt, &r.IdempotencyKey,
		&r.Continuation, &r.MetadataJSON, &r.ValidationJSON, &r.AttachmentsJSON,
		&r.PRWrittenJSON, &r.Interactive, &r.BudgetMaxUSD,
		&r.PreviewRequest, &r.PreviewDecision, &r.PreviewLabel); err != nil {
		return nil, err
	}
	return session.RowToSession(r)
}

func (s *Store) GetSession(ctx context.Context, id string) (*session.Session, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE id = ?`, id)
	sess, err := scanSession(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("session %q not found", id)
	}
	if err != nil {
		return nil, err
	}
	return sess, nil
}

// UpdateSession writes a run's mutable fields. The queue columns (key_id,
// priority, attempts, queued_at) are deliberately not among them: they are set
// once at submission and thereafter only by the backlog operations below, so an
// ordinary state update along the job's path cannot disturb the ordering or the
// attempt count.
func (s *Store) UpdateSession(ctx context.Context, sess *session.Session) error {
	row, err := session.SessionToRow(sess)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE sessions
		    SET state = ?, message = ?, error = ?, pull_request_url = ?,
		        pr_ref = ?, head_branch = ?, base_branch = ?, cost_json = ?,
		        result_text = ?, pr_written_json = ?, updated_at = ?
		  WHERE id = ?`,
		row.State, row.Message, row.Error, row.PullRequestURL, row.PRRef,
		row.HeadBranch, row.BaseBranch, row.CostJSON, row.Result, row.PRWrittenJSON,
		row.UpdatedAt, row.ID,
	)
	if err != nil {
		return fmt.Errorf("update session: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("session %q not found", sess.ID)
	}
	return nil
}

func (s *Store) ListSessions(ctx context.Context, filter session.SessionFilter) ([]*session.Session, error) {
	var where []string
	var args []any
	if filter.Project != "" {
		where = append(where, "project_name = ?")
		args = append(args, filter.Project)
	}
	if filter.PRRef != "" {
		where = append(where, "pr_ref = ?")
		args = append(args, filter.PRRef)
	}
	if filter.Mode != "" {
		where = append(where, "mode = ?")
		args = append(args, filter.Mode)
	}
	if len(filter.States) > 0 {
		placeholders := make([]string, len(filter.States))
		for i, st := range filter.States {
			placeholders[i] = "?"
			args = append(args, string(st))
		}
		where = append(where, "state IN ("+strings.Join(placeholders, ", ")+")")
	}
	if !filter.CreatedAfter.IsZero() {
		where = append(where, "created_at > ?")
		args = append(args, session.ToMicros(filter.CreatedAfter))
	}
	// One EXISTS per required pair, so they AND without needing a join. json_each
	// takes both the key and the value as bound parameters, which keeps caller
	// data out of the JSON path syntax a json_extract('$.'||key) form would have
	// to build by hand. Keys are sorted so the same filter produces the same
	// query text, and with it the same prepared statement.
	for _, key := range slices.Sorted(maps.Keys(filter.Metadata)) {
		where = append(where,
			`EXISTS (SELECT 1 FROM json_each(sessions.metadata_json) WHERE key = ? AND value = ?)`)
		args = append(args, key, filter.Metadata[key])
	}
	// The mirror of the above for keys that disqualify a row: presence alone
	// excludes it, so the value is not bound at all. Sorted for the same
	// prepared-statement reuse.
	for _, key := range slices.Sorted(slices.Values(filter.WithoutMetadataKeys)) {
		where = append(where,
			`NOT EXISTS (SELECT 1 FROM json_each(sessions.metadata_json) WHERE key = ?)`)
		args = append(args, key)
	}
	if filter.ActiveOnly {
		placeholders, stateArgs := terminalStates()
		where = append(where, "state NOT IN ("+placeholders+")")
		args = append(args, stateArgs...)
	}
	if filter.AfterID != "" {
		// Keyset cursor in (created_at DESC, id DESC) order.
		cursor := session.ToMicros(filter.AfterCreatedAt)
		where = append(where, "(created_at < ? OR (created_at = ? AND id < ?))")
		args = append(args, cursor, cursor, filter.AfterID)
	}

	query := `SELECT ` + sessionColumns + ` FROM sessions`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY created_at DESC, id DESC"
	if filter.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, filter.Limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()

	var out []*session.Session
	for rows.Next() {
		sess, err := scanSession(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

func (s *Store) AppendEvent(ctx context.Context, sessionID, kind string, payload []byte) (session.PersistedEvent, error) {
	recordedAt := time.Now().UTC()
	var (
		seq       int64
		recMicros int64
	)
	err := retryBusy(func() error {
		// Seq assignment is index-backed by the (session_id, seq) PK; RETURNING
		// hands back the assigned values atomically.
		return s.db.QueryRowContext(ctx,
			`INSERT INTO session_events (session_id, seq, kind, payload, recorded_at)
			 SELECT ?, COALESCE((SELECT MAX(seq) FROM session_events WHERE session_id = ?), 0) + 1, ?, ?, ?
			 RETURNING seq, recorded_at`,
			sessionID, sessionID, kind, payload, session.ToMicros(recordedAt),
		).Scan(&seq, &recMicros)
	})
	if err != nil {
		return session.PersistedEvent{}, fmt.Errorf("append event: %w", err)
	}
	return session.PersistedEvent{
		SessionID:  sessionID,
		Seq:        seq,
		Kind:       kind,
		Payload:    payload,
		RecordedAt: session.FromMicros(recMicros),
	}, nil
}

func (s *Store) ListEvents(ctx context.Context, sessionID string, afterSeq int64, limit int) ([]session.PersistedEvent, error) {
	query := `SELECT seq, kind, payload, recorded_at FROM session_events
	          WHERE session_id = ? AND seq > ? ORDER BY seq ASC`
	args := []any{sessionID, afterSeq}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	defer rows.Close()

	var out []session.PersistedEvent
	for rows.Next() {
		var (
			ev        session.PersistedEvent
			recMicros int64
		)
		ev.SessionID = sessionID
		if err := rows.Scan(&ev.Seq, &ev.Kind, &ev.Payload, &recMicros); err != nil {
			return nil, err
		}
		ev.RecordedAt = session.FromMicros(recMicros)
		out = append(out, ev)
	}
	return out, rows.Err()
}

func (s *Store) MaxSeq(ctx context.Context, sessionID string) (int64, error) {
	var seq int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM session_events WHERE session_id = ?`, sessionID).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("max seq: %w", err)
	}
	return seq, nil
}

func (s *Store) ListPending(ctx context.Context, q session.PendingQuery) ([]*session.Session, error) {
	// The ordering is computed rather than read off the index, so this sorts
	// the pending rows. The partial index is what keeps that set small: it is
	// the backlog, not the session history.
	pending := string(session.StatePending)
	query := `SELECT ` + sessionColumns + ` FROM sessions WHERE state = ? ORDER BY `
	args := []any{pending}
	if q.AgeStep > 0 {
		// Effective priority = configured + one level per AgeStep waited,
		// clamped to the highest priority in the backlog so aging can only
		// close a gap an operator opened. Mirrors scheduler.Fair.rank.
		query += `MIN(priority + (? - queued_at) / ?,
		              (SELECT MAX(priority) FROM sessions WHERE state = ?)) DESC, queued_at ASC`
		args = append(args, session.ToMicros(q.Now), q.AgeStep.Microseconds(), pending)
	} else {
		query += `priority DESC, queued_at ASC`
	}
	if q.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, q.Limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list pending: %w", err)
	}
	defer rows.Close()

	var out []*session.Session
	for rows.Next() {
		sess, err := scanSession(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

func (s *Store) CountPending(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sessions WHERE state = ?`, string(session.StatePending)).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count pending: %w", err)
	}
	return n, nil
}

// UpdatePendingPriority rewrites the priority of a backlog entry. The state
// predicate is what makes it safe to run against a live dispatcher: an entry
// claimed between the caller's read and this write is left alone and reported
// as no longer pending, rather than having its ordering column rewritten after
// the ordering stopped mattering.
func (s *Store) UpdatePendingPriority(ctx context.Context, id string, priority int) (int, bool, error) {
	var (
		previous int
		updated  bool
	)
	err := retryBusy(func() error {
		previous, updated = 0, false
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		// Read and write in one transaction so the priority reported as
		// replaced is the one this update actually replaced.
		err = tx.QueryRowContext(ctx,
			`SELECT priority FROM sessions WHERE id = ? AND state = ?`,
			id, string(session.StatePending)).Scan(&previous)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions SET priority = ?, updated_at = ? WHERE id = ?`,
			priority, session.ToMicros(time.Now()), id); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		updated = true
		return nil
	})
	if err != nil {
		return 0, false, fmt.Errorf("update pending priority: %w", err)
	}
	return previous, updated, nil
}

func (s *Store) TransitionPending(ctx context.Context, id string, to session.PendingTransition) (bool, session.PersistedEvent, error) {
	var (
		claimed bool
		event   session.PersistedEvent
	)
	err := retryBusy(func() error {
		claimed = false
		event = session.PersistedEvent{}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		row := tx.QueryRowContext(ctx,
			`SELECT `+sessionColumns+` FROM sessions WHERE id = ? AND state = ?`,
			id, string(session.StatePending))
		sess, err := scanSession(row.Scan)
		if errors.Is(err, sql.ErrNoRows) {
			// Already claimed, cancelled or gone. Not an error: the caller
			// competing for it simply lost.
			return nil
		}
		if err != nil {
			return err
		}

		sess.State = to.State
		sess.Message = to.Message
		sess.Error = to.Error
		event, err = applyTransition(ctx, tx, sess, time.Now().UTC())
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	if err != nil {
		return false, session.PersistedEvent{}, fmt.Errorf("transition pending: %w", err)
	}
	return claimed, event, nil
}

func (s *Store) RequeueRun(ctx context.Context, id string, opts session.RequeueOpts) (bool, session.PersistedEvent, error) {
	var (
		requeued bool
		event    session.PersistedEvent
	)
	// The state predicate is built from session.RestartableStates so a state
	// added there is covered here without being named twice.
	restartable := session.RestartableStates()
	placeholders := make([]string, len(restartable))
	args := make([]any, 0, len(restartable)+1)
	args = append(args, id)
	for i, st := range restartable {
		placeholders[i] = "?"
		args = append(args, string(st))
	}
	query := `SELECT ` + sessionColumns + ` FROM sessions WHERE id = ? AND state IN (` +
		strings.Join(placeholders, ",") + `)`

	err := retryBusy(func() error {
		requeued = false
		event = session.PersistedEvent{}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		sess, err := scanSession(tx.QueryRowContext(ctx, query, args...).Scan)
		if errors.Is(err, sql.ErrNoRows) {
			// The run advanced past the restartable states, or finished, while
			// it was being signalled. Not an error: the caller falls back to
			// recording the stop it asked for.
			return nil
		}
		if err != nil {
			return err
		}
		if opts.MaxAttempts > 0 && sess.Attempts >= opts.MaxAttempts {
			return nil
		}

		sess.Attempts++
		sess.State = session.StatePending
		sess.Message = opts.Message
		sess.Error = ""
		sess.QueuedAt = time.Now().UTC()
		event, err = applyTransition(ctx, tx, sess, time.Now().UTC())
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		requeued = true
		return nil
	})
	if err != nil {
		return false, session.PersistedEvent{}, fmt.Errorf("requeue run: %w", err)
	}
	return requeued, event, nil
}

func (s *Store) ExpirePending(ctx context.Context, cutoff time.Time, reason string) ([]string, error) {
	var ids []string
	err := retryBusy(func() error {
		ids = nil
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		stale, err := querySessions(ctx, tx,
			`SELECT `+sessionColumns+` FROM sessions WHERE state = ? AND queued_at < ? ORDER BY id`,
			string(session.StatePending), session.ToMicros(cutoff))
		if err != nil {
			return err
		}

		now := time.Now().UTC()
		for _, sess := range stale {
			sess.State = session.StateFailed
			sess.Error = reason
			if _, err := applyTransition(ctx, tx, sess, now); err != nil {
				return err
			}
			ids = append(ids, sess.ID)
		}
		return tx.Commit()
	})
	if err != nil {
		return nil, fmt.Errorf("expire pending: %w", err)
	}
	return ids, nil
}

func (s *Store) ReconcileStartup(ctx context.Context, opts session.ReconcileOpts) (session.ReconcileResult, error) {
	var result session.ReconcileResult
	err := retryBusy(func() error {
		result = session.ReconcileResult{}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		// Pending sessions are excluded along with the terminal ones: they are
		// the backlog this reconciliation feeds, and touching them would charge
		// an attempt for a restart they sat out.
		placeholders, stateArgs := terminalStates()
		// One-shot sessions with a delivery are excluded too: the run is over,
		// but the delivery resumes from its stored plan, and failing the
		// session here would abandon output that is still on its way to the
		// forge. An interactive session is suspended even with a delivery:
		// the delivery works on its own copy of the clone and does not end
		// the session, so the session needs a state a later resume can start
		// from.
		//
		// A suspended interactive session is already where reconciliation
		// would put it, so it is left alone rather than suspended again.
		stateArgs = append(stateArgs, string(session.StatePending), string(session.StateSuspended))
		stale, err := querySessions(ctx, tx,
			`SELECT `+sessionColumns+` FROM sessions
			  WHERE state NOT IN (`+placeholders+`, ?)
			    AND NOT (interactive = 1 AND state = ?)
			    AND (interactive = 1 OR id NOT IN (SELECT session_id FROM deliveries))
			  ORDER BY id`,
			stateArgs...)
		if err != nil {
			return err
		}

		now := time.Now().UTC()
		for _, sess := range stale {
			if sess.Interactive {
				if err := suspendInterrupted(ctx, tx, sess, opts, now); err != nil {
					return err
				}
				result.Suspended = append(result.Suspended, sess.ID)
				continue
			}
			requeue := sess.State.IsRestartable()
			if requeue && opts.MaxAttempts > 0 && sess.Attempts >= opts.MaxAttempts {
				requeue = false
			}
			if requeue {
				sess.Attempts++
				sess.State = session.StatePending
				sess.Message = opts.RequeueMessage
				sess.Error = ""
				// QueuedAt moves so the entry ages from its return to the
				// backlog. Cost is not touched, so a job that already spent
				// against its cap carries that spend into the retry.
				sess.QueuedAt = now
				result.Requeued = append(result.Requeued, sess.ID)
			} else {
				sess.State = session.StateFailed
				sess.Error = opts.FailError
				if opts.MaxAttempts > 0 && sess.Attempts >= opts.MaxAttempts {
					sess.Error = fmt.Sprintf("%s (gave up after %d attempts)", opts.FailError, sess.Attempts)
				}
				result.Failed = append(result.Failed, sess.ID)
			}
			if _, err := applyTransition(ctx, tx, sess, now); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return session.ReconcileResult{}, fmt.Errorf("reconcile startup: %w", err)
	}
	return result, nil
}

// suspendInterrupted moves an interactive session a dead orchestrator left
// behind to StateSuspended, in the caller's transaction. A turn that was open
// is closed first, so the history says it did not finish.
func suspendInterrupted(ctx context.Context, tx *sql.Tx, sess *session.Session, opts session.ReconcileOpts, now time.Time) error {
	var lastTurn []byte
	err := tx.QueryRowContext(ctx,
		`SELECT payload FROM session_events WHERE session_id = ? AND kind = ? ORDER BY seq DESC LIMIT 1`,
		sess.ID, session.TurnEventKind).Scan(&lastTurn)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	kind, payload, open, err := session.InterruptedTurn(sess.ID, lastTurn, opts.SuspendMessage)
	if err != nil {
		return err
	}
	if open {
		if _, err := appendEventTx(ctx, tx, sess.ID, kind, payload, now); err != nil {
			return err
		}
	}
	sess.State = session.StateSuspended
	sess.Message = opts.SuspendMessage
	sess.Error = ""
	_, err = applyTransition(ctx, tx, sess, now)
	return err
}

// querySessions runs a session-shaped SELECT to completion inside tx. Reading
// the whole result before the next statement matters on a single-connection
// pool: an open rows cursor and a write on the same connection deadlock.
func querySessions(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]*session.Session, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*session.Session
	for rows.Next() {
		sess, err := scanSession(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// applyTransition persists an already-mutated session and appends the
// state_change event recording it, in the caller's transaction so a watcher can
// never observe one without the other.
func applyTransition(ctx context.Context, tx *sql.Tx, sess *session.Session, now time.Time) (session.PersistedEvent, error) {
	sess.UpdatedAt = now
	row, err := session.SessionToRow(sess)
	if err != nil {
		return session.PersistedEvent{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE sessions
		    SET state = ?, message = ?, error = ?, attempts = ?, queued_at = ?, updated_at = ?
		  WHERE id = ?`,
		row.State, row.Message, row.Error, row.Attempts, row.QueuedAt, row.UpdatedAt, row.ID); err != nil {
		return session.PersistedEvent{}, err
	}
	kind, payload, err := session.EncodeStateChange(sess)
	if err != nil {
		return session.PersistedEvent{}, err
	}
	return appendEventTx(ctx, tx, sess.ID, kind, payload, now)
}

// appendEventTx appends one event to a session's log in the caller's
// transaction, with the next seq.
func appendEventTx(ctx context.Context, tx *sql.Tx, sessionID, kind string, payload []byte, now time.Time) (session.PersistedEvent, error) {
	var seq int64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO session_events (session_id, seq, kind, payload, recorded_at)
		 SELECT ?, COALESCE((SELECT MAX(seq) FROM session_events WHERE session_id = ?), 0) + 1, ?, ?, ?
		 RETURNING seq`,
		sessionID, sessionID, kind, payload, session.ToMicros(now)).Scan(&seq); err != nil {
		return session.PersistedEvent{}, err
	}
	return session.PersistedEvent{
		SessionID:  sessionID,
		Seq:        seq,
		Kind:       kind,
		Payload:    payload,
		RecordedAt: session.FromMicros(session.ToMicros(now)),
	}, nil
}

// SaveDelivery inserts or replaces the delivery for d.SessionID. The upsert
// keeps created_at from the first save, so the order of ListDeliveries does not
// change when a delivery is rescheduled. d.CreatedAt and d.UpdatedAt are set to
// the stored values.
func (s *Store) SaveDelivery(ctx context.Context, d *session.Delivery) error {
	now := time.Now().UTC()
	createdAt := d.CreatedAt
	if createdAt.IsZero() {
		createdAt = now
	}
	plan := d.Plan
	if plan == nil {
		// The column is NOT NULL, and an empty plan is still a plan.
		plan = []byte{}
	}
	var storedCreated int64
	err := retryBusy(func() error {
		return s.db.QueryRowContext(ctx,
			`INSERT INTO deliveries
			   (session_id, plan, attempts, next_attempt_at, deadline, last_error, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (session_id) DO UPDATE SET
			   plan = excluded.plan,
			   attempts = excluded.attempts,
			   next_attempt_at = excluded.next_attempt_at,
			   deadline = excluded.deadline,
			   last_error = excluded.last_error,
			   updated_at = excluded.updated_at
			 RETURNING created_at`,
			d.SessionID, plan, d.Attempts, session.ToMicros(d.NextAttemptAt),
			session.ToMicros(d.Deadline), d.LastError, session.ToMicros(createdAt),
			session.ToMicros(now),
		).Scan(&storedCreated)
	})
	if isForeignKeyViolation(err) {
		return fmt.Errorf("session %q not found", d.SessionID)
	}
	if err != nil {
		return fmt.Errorf("save delivery: %w", err)
	}
	d.CreatedAt = session.FromMicros(storedCreated)
	d.UpdatedAt = session.FromMicros(session.ToMicros(now))
	return nil
}

func (s *Store) ListDeliveries(ctx context.Context) ([]*session.Delivery, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT session_id, plan, attempts, next_attempt_at, deadline, last_error, created_at, updated_at
		   FROM deliveries ORDER BY created_at ASC, session_id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list deliveries: %w", err)
	}
	defer rows.Close()
	var out []*session.Delivery
	for rows.Next() {
		var (
			d                                    session.Delivery
			nextAt, deadline, created, updatedAt int64
		)
		if err := rows.Scan(&d.SessionID, &d.Plan, &d.Attempts, &nextAt, &deadline,
			&d.LastError, &created, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan delivery: %w", err)
		}
		d.NextAttemptAt = session.FromMicros(nextAt)
		d.Deadline = session.FromMicros(deadline)
		d.CreatedAt = session.FromMicros(created)
		d.UpdatedAt = session.FromMicros(updatedAt)
		out = append(out, &d)
	}
	return out, rows.Err()
}

func (s *Store) DeleteDelivery(ctx context.Context, sessionID string) error {
	err := retryBusy(func() error {
		_, err := s.db.ExecContext(ctx, `DELETE FROM deliveries WHERE session_id = ?`, sessionID)
		return err
	})
	if err != nil {
		return fmt.Errorf("delete delivery: %w", err)
	}
	return nil
}

// SaveAbandonedBranch inserts or replaces the record for b.Project and
// b.Branch. b.AbandonedAt is set to the stored value.
func (s *Store) SaveAbandonedBranch(ctx context.Context, b *session.AbandonedBranch) error {
	at := b.AbandonedAt
	if at.IsZero() {
		at = time.Now()
	}
	micros := session.ToMicros(at)
	err := retryBusy(func() error {
		_, err := s.db.ExecContext(ctx,
			`INSERT INTO abandoned_branches (project, branch, session_id, commit_sha, abandoned_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT (project, branch) DO UPDATE SET
			   session_id = excluded.session_id,
			   commit_sha = excluded.commit_sha,
			   abandoned_at = excluded.abandoned_at`,
			b.Project, b.Branch, b.SessionID, b.Commit, micros)
		return err
	})
	if err != nil {
		return fmt.Errorf("save abandoned branch: %w", err)
	}
	b.AbandonedAt = session.FromMicros(micros)
	return nil
}

func (s *Store) ListAbandonedBranches(ctx context.Context, cutoff time.Time) ([]*session.AbandonedBranch, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT project, branch, session_id, commit_sha, abandoned_at
		   FROM abandoned_branches WHERE abandoned_at < ?
		  ORDER BY abandoned_at ASC, project ASC, branch ASC`, session.ToMicros(cutoff))
	if err != nil {
		return nil, fmt.Errorf("list abandoned branches: %w", err)
	}
	defer rows.Close()
	var out []*session.AbandonedBranch
	for rows.Next() {
		var (
			b  session.AbandonedBranch
			at int64
		)
		if err := rows.Scan(&b.Project, &b.Branch, &b.SessionID, &b.Commit, &at); err != nil {
			return nil, fmt.Errorf("scan abandoned branch: %w", err)
		}
		b.AbandonedAt = session.FromMicros(at)
		out = append(out, &b)
	}
	return out, rows.Err()
}

func (s *Store) DeleteAbandonedBranch(ctx context.Context, project, branch string) error {
	err := retryBusy(func() error {
		_, err := s.db.ExecContext(ctx,
			`DELETE FROM abandoned_branches WHERE project = ? AND branch = ?`, project, branch)
		return err
	})
	if err != nil {
		return fmt.Errorf("delete abandoned branch: %w", err)
	}
	return nil
}

func (s *Store) PruneTerminalBefore(ctx context.Context, cutoff time.Time) (int, error) {
	var n int64
	placeholders, args := terminalStates()
	args = append(args, session.ToMicros(cutoff))
	err := retryBusy(func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		res, err := tx.ExecContext(ctx,
			`DELETE FROM sessions WHERE state IN (`+placeholders+`) AND created_at < ?`,
			args...)
		if err != nil {
			return err
		}
		if n, err = res.RowsAffected(); err != nil {
			return err
		}
		// The blobs go in the same transaction as the sessions that named
		// them, so content is never left behind with nothing to reach it.
		if n > 0 {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM attachment_blobs
				  WHERE sha256 NOT IN (
				          SELECT json_extract(a.value, '$.sha256')
				            FROM sessions, json_each(sessions.attachments_json) AS a)
				    AND sha256 NOT IN (SELECT sha256 FROM message_attachments)`); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return 0, fmt.Errorf("prune terminal: %w", err)
	}
	return int(n), nil
}

// AppendUserMessage writes the attachment content, claims the idempotency key
// and appends the event in one transaction, so a message is never recorded
// without its files and a key never claims an event that does not exist.
func (s *Store) AppendUserMessage(ctx context.Context, msg session.MessageAppend) (session.PersistedEvent, bool, error) {
	var (
		event     session.PersistedEvent
		duplicate bool
	)
	err := retryBusy(func() error {
		event, duplicate = session.PersistedEvent{}, false
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		if msg.IdempotencyKey != "" {
			var seq int64
			err := tx.QueryRowContext(ctx,
				`SELECT seq FROM message_keys WHERE session_id = ? AND idempotency_key = ?`,
				msg.SessionID, msg.IdempotencyKey).Scan(&seq)
			switch {
			case err == nil:
				var recMicros int64
				event = session.PersistedEvent{SessionID: msg.SessionID, Seq: seq}
				if err := tx.QueryRowContext(ctx,
					`SELECT kind, payload, recorded_at FROM session_events WHERE session_id = ? AND seq = ?`,
					msg.SessionID, seq).Scan(&event.Kind, &event.Payload, &recMicros); err != nil {
					return fmt.Errorf("read claimed message: %w", err)
				}
				event.RecordedAt = session.FromMicros(recMicros)
				duplicate = true
				return nil
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}

		now := time.Now().UTC()
		event, err = appendEventTx(ctx, tx, msg.SessionID, msg.Kind, msg.Payload, now)
		if isForeignKeyViolation(err) {
			return fmt.Errorf("session %q not found", msg.SessionID)
		}
		if err != nil {
			return err
		}
		for _, a := range msg.Attachments {
			data := a.Data
			if data == nil {
				data = []byte{}
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO attachment_blobs (sha256, data) VALUES (?, ?) ON CONFLICT (sha256) DO NOTHING`,
				a.SHA256, data); err != nil {
				return fmt.Errorf("insert attachment %q: %w", a.Name, err)
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO message_attachments (session_id, seq, sha256) VALUES (?, ?, ?)
				 ON CONFLICT DO NOTHING`,
				msg.SessionID, event.Seq, a.SHA256); err != nil {
				return fmt.Errorf("reference attachment %q: %w", a.Name, err)
			}
		}
		if msg.IdempotencyKey != "" {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO message_keys (session_id, idempotency_key, seq) VALUES (?, ?, ?)`,
				msg.SessionID, msg.IdempotencyKey, event.Seq); err != nil {
				return fmt.Errorf("claim message key: %w", err)
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return session.PersistedEvent{}, false, fmt.Errorf("append user message: %w", err)
	}
	return event, duplicate, nil
}

// PutTranscript stores the transcript of a session, replacing the one stored
// before.
// SetBudget records the session total a client raised the session's budget
// to. It is the only write of the column: UpdateSession leaves it alone, so a
// caller that holds an older copy of the session cannot undo a raise.
func (s *Store) SetBudget(ctx context.Context, id string, maxUSD float64) error {
	var res sql.Result
	err := retryBusy(func() error {
		var err error
		res, err = s.db.ExecContext(ctx,
			`UPDATE sessions SET budget_max_usd = ? WHERE id = ?`, maxUSD, id)
		return err
	})
	if err != nil {
		return fmt.Errorf("set budget: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("set budget: %w", err)
	} else if n == 0 {
		return fmt.Errorf("session %q not found", id)
	}
	return nil
}

// DecidePreview records the preview decision of an interactive session. The
// update only matches a session with no decision, so two boots that race
// cannot both decide.
func (s *Store) DecidePreview(ctx context.Context, id string, decision session.PreviewChoice, label string) error {
	var res sql.Result
	err := retryBusy(func() error {
		var err error
		res, err = s.db.ExecContext(ctx,
			`UPDATE sessions SET preview_decision = ?, preview_label = ? WHERE id = ? AND preview_decision = ''`,
			string(decision), label, id)
		return err
	})
	if err != nil {
		return fmt.Errorf("decide preview: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("decide preview: %w", err)
	} else if n == 1 {
		return nil
	}
	var existing string
	err = s.db.QueryRowContext(ctx, `SELECT preview_decision FROM sessions WHERE id = ?`, id).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("session %q not found", id)
	}
	if err != nil {
		return fmt.Errorf("decide preview: %w", err)
	}
	return session.ErrPreviewDecided
}

func (s *Store) PutTranscript(ctx context.Context, sessionID string, data []byte) error {
	if data == nil {
		// The column is NOT NULL, and an empty transcript is still one.
		data = []byte{}
	}
	err := retryBusy(func() error {
		_, err := s.db.ExecContext(ctx,
			`INSERT INTO session_transcripts (session_id, data, updated_at) VALUES (?, ?, ?)
			 ON CONFLICT (session_id) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at`,
			sessionID, data, session.ToMicros(time.Now()))
		return err
	})
	if isForeignKeyViolation(err) {
		return fmt.Errorf("session %q not found", sessionID)
	}
	if err != nil {
		return fmt.Errorf("put transcript: %w", err)
	}
	return nil
}

func (s *Store) GetTranscript(ctx context.Context, sessionID string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT data FROM session_transcripts WHERE session_id = ?`, sessionID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, session.ErrTranscriptNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get transcript: %w", err)
	}
	if data == nil {
		data = []byte{}
	}
	return data, nil
}

// SaveSuspendInfo inserts or replaces the SuspendInfo of a session.
// info.UpdatedAt is set to the stored value.
func (s *Store) SaveSuspendInfo(ctx context.Context, info *session.SuspendInfo) error {
	now := session.ToMicros(time.Now())
	err := retryBusy(func() error {
		_, err := s.db.ExecContext(ctx,
			`INSERT INTO session_suspend
			   (session_id, snapshot_dir, clone_path, base_commit, checkpoint_commit, head_commit, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (session_id) DO UPDATE SET
			   snapshot_dir = excluded.snapshot_dir,
			   clone_path = excluded.clone_path,
			   base_commit = excluded.base_commit,
			   checkpoint_commit = excluded.checkpoint_commit,
			   head_commit = excluded.head_commit,
			   updated_at = excluded.updated_at`,
			info.SessionID, info.SnapshotDir, info.ClonePath, info.BaseCommit,
			info.CheckpointCommit, info.HeadCommit, now)
		return err
	})
	if isForeignKeyViolation(err) {
		return fmt.Errorf("session %q not found", info.SessionID)
	}
	if err != nil {
		return fmt.Errorf("save suspend info: %w", err)
	}
	info.UpdatedAt = session.FromMicros(now)
	return nil
}

func (s *Store) GetSuspendInfo(ctx context.Context, sessionID string) (*session.SuspendInfo, error) {
	info := &session.SuspendInfo{SessionID: sessionID}
	var updated int64
	err := s.db.QueryRowContext(ctx,
		`SELECT snapshot_dir, clone_path, base_commit, checkpoint_commit, head_commit, updated_at
		   FROM session_suspend WHERE session_id = ?`, sessionID).
		Scan(&info.SnapshotDir, &info.ClonePath, &info.BaseCommit, &info.CheckpointCommit, &info.HeadCommit, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, session.ErrSuspendInfoNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get suspend info: %w", err)
	}
	info.UpdatedAt = session.FromMicros(updated)
	return info, nil
}

func (s *Store) DeleteSuspendInfo(ctx context.Context, sessionID string) error {
	err := retryBusy(func() error {
		_, err := s.db.ExecContext(ctx, `DELETE FROM session_suspend WHERE session_id = ?`, sessionID)
		return err
	})
	if err != nil {
		return fmt.Errorf("delete suspend info: %w", err)
	}
	return nil
}

// retryBusy retries fn while SQLite reports the database is busy/locked. With a
// single connection and busy_timeout this is rarely hit, but the loop guards
// against transient contention without surfacing it to callers.
func retryBusy(fn func() error) error {
	const attempts = 5
	var err error
	for i := 0; i < attempts; i++ {
		err = fn()
		if err == nil || !isBusy(err) {
			return err
		}
	}
	return err
}

// isUniqueViolation reports whether err is a UNIQUE index violation. The only
// unique index an insert can trip is the idempotency one — the primary key is a
// generated id, and it reports its own extended code — so a caller reads this
// as "that key is already claimed".
func isUniqueViolation(err error) bool {
	var serr *modernc.Error
	if errors.As(err, &serr) {
		return serr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE
	}
	return false
}

// isForeignKeyViolation reports whether err is a FOREIGN KEY violation. The
// only foreign key a delivery write can trip is the one to its session, so a
// caller reads this as "that session does not exist".
func isForeignKeyViolation(err error) bool {
	var serr *modernc.Error
	if errors.As(err, &serr) {
		return serr.Code() == sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY
	}
	return false
}

func isBusy(err error) bool {
	var serr *modernc.Error
	if errors.As(err, &serr) {
		code := serr.Code()
		return code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_LOCKED
	}
	return false
}
