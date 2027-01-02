-- What a run with a form has handed in. outcome: form or cannot, and nothing for any other run or end.
-- outcome_blob: the digest of the value, which lies sealed with the log. tries: how often the run tried to hand in.
ALTER TABLE sleipnir_runs ADD COLUMN outcome TEXT NOT NULL DEFAULT '';
ALTER TABLE sleipnir_runs ADD COLUMN outcome_blob TEXT NOT NULL DEFAULT '';
ALTER TABLE sleipnir_runs ADD COLUMN tries INTEGER NOT NULL DEFAULT 0;
