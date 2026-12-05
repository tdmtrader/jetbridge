-- An exact execution whose pod is gone and whose outcome nobody recorded is
-- closed as lost (ADR-0017): the Run stops waiting on it, it is never run
-- again, and an outcome that turns up later is refused by the closure, which
-- is immutable like every other. A lost closure says nothing of a start: the
-- execution may have started, or its node may have gone before anyone could
-- ask.
ALTER TABLE pipeline_run_execution_closures
    DROP CONSTRAINT pipeline_run_execution_closures_classification_check;
ALTER TABLE pipeline_run_execution_closures
    ADD CONSTRAINT pipeline_run_execution_closures_classification_check
    CHECK (classification IN ('authoritative_finish', 'authoritative_stop', 'never_started', 'lost'));

-- A landing entry whose compose Run was interrupted is composed again,
-- counted here (a gate counts its own on landing_gates).
ALTER TABLE landing_entries
    ADD COLUMN compose_interruptions integer NOT NULL DEFAULT 0;
