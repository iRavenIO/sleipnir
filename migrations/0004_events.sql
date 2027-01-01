-- told_seq: the last entry of the log whose events the queue has taken.
-- untold: the holder that left the run while events may not have been taken, or nothing.
ALTER TABLE sleipnir_runs ADD COLUMN told_seq INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sleipnir_runs ADD COLUMN untold TEXT NOT NULL DEFAULT '';
CREATE INDEX sleipnir_runs_untold ON sleipnir_runs (tenant_id, updated_at) WHERE untold <> '';
