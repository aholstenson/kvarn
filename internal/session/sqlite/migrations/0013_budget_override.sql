-- The session total a client raised an interactive session's budget to. 0
-- means no raise: the session runs on the budget its configuration resolves.
-- It is on the row, not in the event log, because a resume after a restart
-- reads it to rebuild the cost tracker.
ALTER TABLE sessions ADD COLUMN budget_max_usd REAL NOT NULL DEFAULT 0;
