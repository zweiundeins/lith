-- Follow-ups for another database, and those of other databases that ran
-- here (the tenants example).
CREATE TABLE relay (
    id      INTEGER PRIMARY KEY, -- grows with time
    target  TEXT NOT NULL,       -- an account's key, or 'shared'
    command TEXT NOT NULL,       -- the follow-up's name
    args    TEXT NOT NULL,       -- its fields as JSON
    sent    INTEGER              -- unix seconds, NULL until delivered
);
CREATE INDEX relay_unsent ON relay (sent, id);

CREATE TABLE relay_done (
    source TEXT NOT NULL,
    id     INTEGER NOT NULL,
    PRIMARY KEY (source, id)
) WITHOUT ROWID;
