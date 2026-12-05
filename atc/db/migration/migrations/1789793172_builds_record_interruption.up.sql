-- A build that ended errored because a step's pod was lost with its node
-- records that interruption (ADR-0016): reason, pod, node and whether the
-- command had started, as the build's error event says them. NULL for every
-- other build.
--
-- interrupted_build_id is set on a rerun that was created automatically for
-- such a build, and names it. At most one automatic rerun is ever created for
-- one interrupted build: the unique index is what two webs finishing the same
-- build cannot both pass. A rerun made by a person leaves it NULL.
--
-- Both columns are nullable with no default, so adding them rewrites nothing,
-- and a web that predates them neither reads nor writes them.
ALTER TABLE builds
    ADD COLUMN interruption jsonb,
    ADD COLUMN interrupted_build_id bigint;

CREATE UNIQUE INDEX builds_interrupted_build_id_key
    ON builds (interrupted_build_id)
    WHERE interrupted_build_id IS NOT NULL;
