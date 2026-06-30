-- name: CreateProject :one
INSERT INTO projects (title, initial_prompt, user_id)
VALUES ($1, $2, $3)
RETURNING *;

-- name: FindProjectByID :one
SELECT * FROM projects WHERE id = $1;

-- name: ListProjectsByUserID :many
SELECT * FROM projects WHERE user_id = $1 ORDER BY created_at DESC;

-- name: UpdateProjectTitle :one
UPDATE projects SET title = $2, updated_at = NOW() WHERE id = $1
RETURNING *;

-- name: DeleteProject :exec
DELETE FROM projects WHERE id = $1 AND user_id = $2;

