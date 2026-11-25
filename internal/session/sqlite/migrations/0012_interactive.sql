-- Interactive sessions: a chat with the agent that lives across many turns,
-- can be suspended, and survives an orchestrator restart.
ALTER TABLE sessions ADD COLUMN interactive INTEGER NOT NULL DEFAULT 0;

-- The agent's conversation, as the orchestrator serialized it. It can be
-- several megabytes, so it is one row per session, apart from the event log
-- and its payload cap.
CREATE TABLE session_transcripts (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    data       BLOB NOT NULL,
    updated_at INTEGER NOT NULL           -- unix micros UTC
);

-- Where an interactive session's work is on the host, so a resume can find
-- the memory snapshot or, without one, the checkpoint to cold boot from.
CREATE TABLE session_suspend (
    session_id        TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    snapshot_dir      TEXT NOT NULL DEFAULT '',
    clone_path        TEXT NOT NULL DEFAULT '',
    base_commit       TEXT NOT NULL DEFAULT '',
    checkpoint_commit TEXT NOT NULL DEFAULT '',
    updated_at        INTEGER NOT NULL    -- unix micros UTC
);

-- The idempotency keys of user messages. The primary key is what makes a
-- retried send record one message: the second insert fails and the store
-- returns the event the first one claimed.
CREATE TABLE message_keys (
    session_id      TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    idempotency_key TEXT NOT NULL,
    seq             INTEGER NOT NULL,
    PRIMARY KEY (session_id, idempotency_key)
);

-- The attachments user messages carried. The content is in attachment_blobs;
-- these rows keep it from being pruned while the session exists.
CREATE TABLE message_attachments (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    seq        INTEGER NOT NULL,
    sha256     TEXT NOT NULL,
    PRIMARY KEY (session_id, seq, sha256)
);
CREATE INDEX idx_message_attachments_sha256 ON message_attachments (sha256);
