-- A chat can now serve a preview from its own VM. Such a row names the chat,
-- and its ref is only the branch the chat started from: two chats on one
-- branch, and a ref preview of that branch, are three previews. So the rule
-- of one preview per ref now applies to ref previews only.
ALTER TABLE previews ADD COLUMN interactive_session_id TEXT NOT NULL DEFAULT '';

DROP INDEX idx_previews_project_ref;
CREATE UNIQUE INDEX idx_previews_project_ref ON previews (project, ref)
    WHERE interactive_session_id = '';
