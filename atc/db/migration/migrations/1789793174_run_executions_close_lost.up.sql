-- An exact execution whose pod is gone and whose outcome nobody recorded is
-- closed as lost (ADR-0017): the Run stops waiting on it, it is never run
-- again, and an outcome that turns up later is refused by the closure, which
-- is immutable like every other. A lost closure says nothing of a start: the
-- execution may have started, or its node may have gone before anyone could
-- ask.
--
-- The check is replaced by a wider one in this one transaction, so every row
-- there is already satisfies it and none can arrive that does not. It is
-- added NOT VALID so that the table, which has a row for every exact
-- execution of every Run not yet purged, is not read while this ALTER holds
-- it against all readers and writers. New rows are checked all the same. The
-- next migration validates it, in a transaction of its own and under a lock
-- that readers and writers pass.
ALTER TABLE pipeline_run_execution_closures
    DROP CONSTRAINT pipeline_run_execution_closures_classification_check;
ALTER TABLE pipeline_run_execution_closures
    ADD CONSTRAINT pipeline_run_execution_closures_classification_check
    CHECK (classification IN ('authoritative_finish', 'authoritative_stop', 'never_started', 'lost')) NOT VALID;

-- A landing entry whose compose Run was interrupted is composed again,
-- counted here (a gate counts its own on landing_gates).
ALTER TABLE landing_entries
    ADD COLUMN compose_interruptions integer NOT NULL DEFAULT 0;
