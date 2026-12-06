-- F-117: every message an admin sent through send_message to a recipient who
-- never wrote first. It feeds the hourly rate limit and the audit of what was
-- sent; the text is kept as a hash only.
CREATE TABLE proactive_sends (
    id          TEXT PRIMARY KEY,
    created_at  INTEGER NOT NULL,
    profile_id  TEXT NOT NULL,
    principal_id TEXT NOT NULL,
    channel     TEXT NOT NULL,
    account     TEXT NOT NULL,
    chat_id     TEXT NOT NULL,
    text_sha    TEXT NOT NULL,
    state       TEXT NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'refused'))
);

CREATE INDEX proactive_sends_created ON proactive_sends(created_at);
