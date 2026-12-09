-- name: EnsureMailboxState :exec
INSERT INTO mailbox_state (singleton_id, source_email, destination_email, mailbox)
VALUES (1, ?, ?, ?)
ON CONFLICT (singleton_id) DO NOTHING;

-- name: GetMailboxState :one
SELECT * FROM mailbox_state WHERE singleton_id = 1;

-- name: AdvanceCursor :execrows
UPDATE mailbox_state
SET uid_validity = sqlc.arg(new_uid_validity), last_uid = sqlc.arg(new_last_uid)
WHERE
    singleton_id = 1
    AND uid_validity = sqlc.arg(old_uid_validity)
    AND last_uid = sqlc.arg(old_last_uid);

-- name: InsertDelivery :execrows
INSERT INTO deliveries (uid_validity, uid)
VALUES (?, ?)
ON CONFLICT (uid_validity, uid) DO NOTHING;

-- name: GetDelivery :one
SELECT * FROM deliveries WHERE uid_validity = ? AND uid = ?;

-- name: FinishDelivery :execrows
UPDATE deliveries
SET status = sqlc.arg(status), reason = sqlc.arg(reason), finished_at = unixepoch()
WHERE
    uid_validity = sqlc.arg(uid_validity)
    AND uid = sqlc.arg(uid)
    AND status = 'pending';

-- name: CountDeliveriesByStatus :many
SELECT status, count(*) AS count FROM deliveries GROUP BY status;
