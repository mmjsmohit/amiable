-- 003_create_conversation_history.up.sql
CREATE TYPE conversation_type AS ENUM ('TOOL_CALL', 'TEXT_MESSAGE');
CREATE TYPE message_from AS ENUM ('USER', 'ASSISTANT');
CREATE TYPE tool_call_type AS ENUM ('READ_FILE', 'WRITE_FILE', 'DELETE_FILE', 'UPDATE_FILE');

CREATE TABLE conversation_history (
    id          TEXT PRIMARY KEY DEFAULT gen_random_uuid()::text,
    project_id  TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    type        conversation_type NOT NULL,
    "from"      message_from NOT NULL,
    contents    TEXT NOT NULL DEFAULT '',
    hidden      BOOLEAN NOT NULL DEFAULT FALSE,
    tool_call   tool_call_type,  -- nullable, only set when type = TOOL_CALL
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_conversation_history_project_id ON conversation_history(project_id);
