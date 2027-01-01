-- due_at: when a worker may take a run that waits.
-- holder: the worker that took the run last. Only it writes how the run goes on.
-- unsafe_seq: how far the log of the run is known to have come (log.HeadKeeper). It only rises.
ALTER TABLE sleipnir_runs ADD COLUMN due_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sleipnir_runs ADD COLUMN holder TEXT NOT NULL DEFAULT '';
ALTER TABLE sleipnir_runs ADD COLUMN unsafe_seq INTEGER;
-- When an administrator last said that the stores were put back from a copy.
CREATE TABLE sleipnir_restored (tenant_id TEXT PRIMARY KEY, restored_at INTEGER NOT NULL) STRICT;
