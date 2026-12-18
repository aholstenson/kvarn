-- The guest's HEAD commit as the host last saw it. A chat's agent commits its
-- own work, so a cold resume checks out this commit and then puts back the
-- uncommitted changes that checkpoint_commit holds. '' when the record
-- names no head: a resume then uses the last submitted commit, or the base
-- commit.
ALTER TABLE session_suspend ADD COLUMN head_commit TEXT NOT NULL DEFAULT '';
