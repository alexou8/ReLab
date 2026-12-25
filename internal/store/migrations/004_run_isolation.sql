-- 004_run_isolation.sql: keep an experiment's run and its workers to each other.
--
-- A worker used to claim any runnable task in the database. A scenario run
-- could therefore be executed by an ordinary worker that knew nothing about its
-- faults, and a scenario's own worker, which is about to be killed on purpose,
-- could be holding somebody else's task when it died.
--
-- Everything here is one transaction, and a lock taken is held to its end. The
-- table every claim and every event needs is runs, so it comes last, and nothing
-- done to it depends on how many runs there have ever been.

-- An execution the downstream reported as a repeat of one it had already
-- accepted. The body ran twice and the effect happened once, which neither
-- PERFORMED nor FAILED says. The rows there are satisfied the narrower check, so
-- they are not read again to satisfy this one.
ALTER TABLE effect_executions DROP CONSTRAINT effect_executions_status_check;
ALTER TABLE effect_executions ADD CONSTRAINT effect_executions_status_check
    CHECK (status IN ('STARTED', 'PERFORMED', 'FAILED', 'DEDUPLICATED')) NOT VALID;

-- The payment stand-in, for a client that sends an idempotency key. Without one
-- it still accepts every charge it is sent.
ALTER TABLE payment_sink_charges ADD COLUMN idempotency_key text;
CREATE UNIQUE INDEX payment_sink_charges_key_idx
    ON payment_sink_charges (idempotency_key) WHERE idempotency_key IS NOT NULL;

-- Both at once and in the order the engine takes them, because acquiring them one
-- statement at a time could deadlock with a sweep or a claim in progress.
LOCK TABLE workers, runs IN ACCESS EXCLUSIVE MODE;

-- The one run a worker may claim from. NULL is an ordinary worker, which claims
-- from every run that is not exclusive. A bound worker goes with its run: with
-- the run gone it could only be mistaken for an ordinary one.
ALTER TABLE workers ADD COLUMN run_id uuid REFERENCES runs (id) ON DELETE CASCADE;

CREATE INDEX workers_run_idx ON workers (run_id) WHERE run_id IS NOT NULL;

-- exclusive: the run is executed only by workers bound to it.
--
-- scenario_hash was recorded only in the RUN_CREATED payload, where no claim
-- could check it.
ALTER TABLE runs
    ADD COLUMN exclusive boolean NOT NULL DEFAULT false,
    ADD COLUMN scenario_hash text;

-- Only for runs that can still be claimed from. One that has ended never will
-- be, its journal has the hash, and there may be any number of them.
UPDATE runs r
SET scenario_hash = e.payload ->> 'scenario_hash'
FROM events e
WHERE r.status IN ('CREATED', 'QUEUED', 'RUNNING')
  AND r.scenario_name IS NOT NULL
  AND e.run_id = r.id AND e.seq = 1;
