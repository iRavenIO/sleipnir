-- told: how often a person has sent something to the run. A worker that leaves a run sees by it whether something came
-- after it looked last.
ALTER TABLE sleipnir_runs ADD COLUMN told INTEGER NOT NULL DEFAULT 0;
