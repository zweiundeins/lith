CREATE TABLE accounts (
    key    TEXT PRIMARY KEY,
    plan   TEXT NOT NULL,
    boards INTEGER NOT NULL DEFAULT 0 -- counted by BoardCreated
) WITHOUT ROWID;

-- The accounts erased for good: App.Erase records a key before the files
-- go, and Start erases every key again.
CREATE TABLE erased (
    key TEXT PRIMARY KEY,
    at  INTEGER NOT NULL -- unix seconds
) WITHOUT ROWID;

-- A tab's own state, as in an account's file: board.Act writes it in the
-- database its command runs in.
CREATE TABLE tab_state (
    sid    TEXT NOT NULL,
    tab_id TEXT NOT NULL,
    data   TEXT NOT NULL,    -- JSON of board.TabState
    seen   INTEGER NOT NULL, -- unix seconds, for the sweep
    PRIMARY KEY (sid, tab_id)
) WITHOUT ROWID;
