-- name: ListConversationHistory :many
SELECT id, project_id, type, "from", contents, hidden, tool_call, created_at
FROM conversation_history
WHERE project_id = ?
ORDER BY created_at ASC;

-- name: CreateConversationEntry :one
INSERT INTO conversation_history (
    id, project_id, type, "from", contents, hidden, tool_call, created_at
) VALUES (
    ?, ?, ?, ?, ?, ?, ?, ?
) RETURNING id, project_id, type, "from", contents, hidden, tool_call, created_at;
