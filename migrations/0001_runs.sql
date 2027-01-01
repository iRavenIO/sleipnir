-- A run, for lists and for the workers. What was asked and answered stands in the log of the run, in the object store.
-- phase: being_made until the log has begun, open, or being_removed until nothing is left of the run.
-- data_key is sealed by the key service. Whoever has only the object store can read no log.
CREATE TABLE sleipnir_runs (id TEXT NOT NULL, user_id TEXT NOT NULL, phase TEXT NOT NULL, state TEXT NOT NULL,
  cause TEXT NOT NULL DEFAULT '', data_key TEXT NOT NULL,
  turns INTEGER NOT NULL DEFAULT 0, model_calls INTEGER NOT NULL DEFAULT 0, tool_calls INTEGER NOT NULL DEFAULT 0,
  ended_at INTEGER NOT NULL DEFAULT 0,
  tenant_id TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, PRIMARY KEY (tenant_id, id)) STRICT;
CREATE INDEX sleipnir_runs_user ON sleipnir_runs (tenant_id, user_id, id);
CREATE INDEX sleipnir_runs_work ON sleipnir_runs (tenant_id, phase, state, updated_at);
-- The Idempotency-Key of a create (odin/pkg/once).
CREATE TABLE sleipnir_request_key (
  place TEXT PRIMARY KEY, user TEXT NOT NULL, request TEXT NOT NULL,
  run TEXT NOT NULL, claimed_until INTEGER NOT NULL,
  made TEXT NOT NULL DEFAULT '', answer TEXT, ends_at INTEGER NOT NULL
) STRICT;
CREATE INDEX sleipnir_request_key_end ON sleipnir_request_key (ends_at);
CREATE INDEX sleipnir_request_key_user ON sleipnir_request_key (user) WHERE user <> '';
