-- A Run that ended errored with nothing but the loss of step pods with their
-- nodes as its cause is an interrupted Run (ADR-0017). Its terminal
-- publication records that: the reason, pod and node of the first lost
-- build, that build's job, and why no Run may be admitted automatically in
-- its place when one may not. NULL for every other Run. It is written with
-- the Run's status in the one terminal UPDATE and never afterwards.
ALTER TABLE pipeline_runs
    ADD COLUMN interruption jsonb;

-- A landing queue's gate admits another Run in place of an interrupted one
-- on a budget of its own. interruptions counts the Runs of the gate that
-- ended interrupted and were replaced; it is not no_verdicts, which those
-- Runs leave as it is.
--
-- Both columns add nothing to an existing row but a NULL and a constant
-- default, so nothing is rewritten, and a web that predates them neither
-- reads nor writes them.
ALTER TABLE landing_gates
    ADD COLUMN interruptions integer NOT NULL DEFAULT 0;
