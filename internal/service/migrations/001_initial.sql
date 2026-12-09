CREATE TABLE mailbox_state (
    singleton_id INTEGER PRIMARY KEY CHECK (singleton_id = 1),
    source_email TEXT NOT NULL,
    destination_email TEXT NOT NULL,
    mailbox TEXT NOT NULL,
    uid_validity INTEGER NOT NULL DEFAULT 0 CHECK (uid_validity BETWEEN 0 AND 4294967295),
    last_uid INTEGER NOT NULL DEFAULT 0 CHECK (last_uid BETWEEN 0 AND 4294967295)
);

-- Only the server's message identifiers and transfer metadata are persisted.
CREATE TABLE deliveries (
    uid_validity INTEGER NOT NULL CHECK (uid_validity BETWEEN 1 AND 4294967295),
    uid INTEGER NOT NULL CHECK (uid BETWEEN 1 AND 4294967295),
    status TEXT NOT NULL DEFAULT 'pending' CHECK (
        status IN ('pending', 'forwarded', 'skipped', 'failed')
    ),
    reason TEXT NOT NULL DEFAULT '' CHECK (
        reason IN (
            '',
            'message_gone',
            'uid_validity_changed',
            'message_too_large',
            'fetch_failed',
            'smtp_failed'
        )
    ),
    created_at INTEGER NOT NULL DEFAULT (unixepoch()),
    finished_at INTEGER,
    PRIMARY KEY (uid_validity, uid)
);
