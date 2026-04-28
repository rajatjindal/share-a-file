-- name: CreateShare :exec
INSERT INTO shares (id, token, filename, content_type, size, expires_at, delete_after_download, downloaded, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?);

-- name: GetShareByToken :one
SELECT * FROM shares WHERE token = ?;

-- name: MarkDownloaded :exec
UPDATE shares SET downloaded = 1 WHERE token = ?;

-- name: DeleteShare :exec
DELETE FROM shares WHERE id = ?;

-- name: DeleteExpiredShares :many
DELETE FROM shares WHERE expires_at < ? RETURNING id;

-- name: GetShareByID :one
SELECT * FROM shares WHERE id = ?;
