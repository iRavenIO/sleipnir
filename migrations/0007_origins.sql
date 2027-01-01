-- An origin is why a program started a run: a firing of a schedule, for example. One origin gives one run.
-- product: the short name of the program, from the setting sleipnir.origin.clients. id: its id for the origin.
-- state: run, or closed when no create with this origin can give a run any more. ends_at: when a closed one is forgotten.
CREATE TABLE sleipnir_origins (product TEXT NOT NULL, id TEXT NOT NULL, run_id TEXT NOT NULL, state TEXT NOT NULL,
  ends_at INTEGER NOT NULL DEFAULT 0, tenant_id TEXT NOT NULL, created_at INTEGER NOT NULL,
  PRIMARY KEY (tenant_id, product, id)) STRICT;
CREATE INDEX sleipnir_origins_run ON sleipnir_origins (tenant_id, run_id) WHERE run_id <> '';
CREATE INDEX sleipnir_origins_end ON sleipnir_origins (ends_at) WHERE ends_at > 0;
ALTER TABLE sleipnir_runs ADD COLUMN origin_id TEXT NOT NULL DEFAULT '';
