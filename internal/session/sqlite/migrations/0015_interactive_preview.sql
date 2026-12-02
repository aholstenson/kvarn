-- An interactive session can serve a preview of its work from its own VM.
-- preview_request is what the submission asked for ('' follows kvarn.yml,
-- 'on', 'off'). preview_decision is what the first boot decided ('' until
-- then), and preview_label the short label of the preview hostnames. The
-- decision is on the row because every resume reads it: a resume must use
-- the same egress as the first boot, whatever the agent did to kvarn.yml.
ALTER TABLE sessions ADD COLUMN preview_request TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN preview_decision TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN preview_label TEXT NOT NULL DEFAULT '';
