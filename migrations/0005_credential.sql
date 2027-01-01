-- credential: what the run shows at the other products of Odin, sealed by the key service.
-- credential_ends: when it ends.
ALTER TABLE sleipnir_runs ADD COLUMN credential TEXT NOT NULL DEFAULT '';
ALTER TABLE sleipnir_runs ADD COLUMN credential_ends INTEGER NOT NULL DEFAULT 0;
CREATE INDEX sleipnir_runs_credential ON sleipnir_runs (tenant_id, ended_at) WHERE credential <> '';
