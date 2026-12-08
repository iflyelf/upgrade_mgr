-- 自升级错峰下发：超过阈值的批量升级在 not_before 之前不会被 Agent 取走，
-- 避免上万台主机在同一时刻下载新二进制并重启。
ALTER TABLE commands ADD COLUMN IF NOT EXISTS not_before TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_commands_agent_ready
    ON commands(agent_id, status, not_before);
