-- owner_kind: user, or client for the client of an installation key. Nobody is at the screen of such a run.
-- owner_id: the id of the user or of the client.
-- ceiling_credits: the most that a run of a client may cost, and 0 for the run of a user.
ALTER TABLE sleipnir_runs RENAME COLUMN user_id TO owner_id;
ALTER TABLE sleipnir_runs ADD COLUMN owner_kind TEXT NOT NULL DEFAULT 'user';
ALTER TABLE sleipnir_runs ADD COLUMN ceiling_credits INTEGER NOT NULL DEFAULT 0;
CREATE INDEX sleipnir_runs_kind ON sleipnir_runs (tenant_id, owner_kind, id) WHERE owner_kind <> 'user';
