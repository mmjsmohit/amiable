-- name: CreateConversationEntry :one
INSERT INTO conversation_history (project_id, type, "from", contents, hidden, tool_call)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: ListConversationByProjectID :many
SELECT * FROM conversation_history WHERE project_id = $1 ORDER BY created_at ASC;

-- name: CreateConversationEntriesBatch :copyfrom
INSERT INTO conversation_history (project_id, type, "from", contents, hidden, tool_call)
VALUES ($1, $2, $3, $4, $5, $6);
