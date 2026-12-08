DROP INDEX IF EXISTS idx_commands_agent_ready;
ALTER TABLE commands DROP COLUMN IF EXISTS not_before;
