-- 003_effect_executions.sql: measure effects instead of inferring them.
--
-- side_effects holds one row per idempotency key by construction, so it can say
-- that an effect was recorded and can never say that it happened twice. The
-- duplicate_effects assertion used to work the difference out from task
-- attempts, which is wrong in both directions: an attempt that failed before
-- its effect looked like a duplicate, and an attempt with several effects hid
-- one. These rows are written around each execution instead.

CREATE TABLE effect_executions (
    id          uuid        PRIMARY KEY,
    run_id      uuid        NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
    task_name   text        NOT NULL,
    -- The effect's identity, in the ledger's own key format. Deliberately not
    -- unique: a second row under one key is the finding this table exists for.
    effect_key  text        NOT NULL,
    attempt     integer     NOT NULL CHECK (attempt > 0),
    -- Not a foreign key, for the reason given on events.worker_id.
    worker_id   uuid        NOT NULL,
    -- Whether the execution went through the idempotency ledger.
    protected   boolean     NOT NULL,
    -- STARTED is written before the effect runs, so a process killed inside the
    -- effect leaves evidence that it may have happened.
    status      text        NOT NULL CHECK (status IN ('STARTED', 'PERFORMED', 'FAILED')),
    started_at  timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz,

    CHECK ((status = 'STARTED') = (finished_at IS NULL))
);

CREATE INDEX effect_executions_run_idx ON effect_executions (run_id, effect_key);

-- The payment provider the example workflows charge. It stands in for a system
-- ReLab does not control, so nothing in ReLab's recovery path reads it and it
-- does not deduplicate: it counts the requests that reached it.
CREATE TABLE payment_sink_charges (
    id         uuid        PRIMARY KEY,
    run_id     uuid        NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
    task_name  text        NOT NULL,
    effect_key text        NOT NULL,
    attempt    integer     NOT NULL CHECK (attempt > 0),
    charged_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX payment_sink_charges_run_idx ON payment_sink_charges (run_id, charged_at);
