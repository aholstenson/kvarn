-- Branches a delivery pushed to the forge and then left without a pull
-- request. The orchestrator deletes each one from the forge after a
-- retention. There is no foreign key to sessions: the branch stays on the
-- forge after its session is pruned, so the row must stay too.
CREATE TABLE abandoned_branches (
    project      TEXT NOT NULL,
    branch       TEXT NOT NULL,
    session_id   TEXT NOT NULL,
    commit_sha   TEXT NOT NULL,
    abandoned_at INTEGER NOT NULL,       -- unix micros UTC
    PRIMARY KEY (project, branch)
);
CREATE INDEX abandoned_branches_at ON abandoned_branches (abandoned_at);
