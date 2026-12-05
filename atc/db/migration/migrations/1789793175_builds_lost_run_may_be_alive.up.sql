-- A build one of whose steps left a lost run that may still be running its
-- command says so here, whatever status it ends with and whoever finishes it
-- (ADR-0017). builds.interruption is kept for a build that nothing but an
-- interruption ended; this is a fact about any build, a succeeded or an
-- aborted one included, written when it is learnt and read by the build's
-- Run when the Run publishes.
ALTER TABLE builds
    ADD COLUMN lost_run_may_be_alive boolean NOT NULL DEFAULT false;
