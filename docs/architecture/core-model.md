# Core: relationships and invariants

Vocabulary: [`atc/CONTEXT.md`](../../atc/CONTEXT.md). This file records how
the terms relate, which identities are stable, and what the store refuses.

## Ownership

```
Team ─┬─ Pipeline ─┬─ Job ─── Build
      │            └─ Resource ─── Resource config scope ─── Version
      ├─ One-off build
      └─ Worker, Container
```

- A **team** owns pipelines, one-off builds and workers. Deleting a team is
  the only thing allowed to delete a run payload that still has builds.
- A **job** is identified by its name within its pipeline. Re-setting the
  pipeline updates the job row in place; builds keep pointing at it. A job
  absent from the new config becomes inactive, not deleted.
- A **build** belongs to a job, or to a team alone (one-off), or to a
  resource (check). Exactly one of those.
- A **resource config** is one identity (type plus source) shared by every
  pipeline resource, resource type and task image that hashes the same. A
  custom type's config is created under the resource cache of its fetched
  image; a type declared with a direct `image:` is created under the cache of
  its pinned image (`db.PinnedImage`, a `registry-image` get of that exact
  reference). So two teams' types of the same name pinned to different images
  share no config, cache or history, and a type whose image moves (a new
  digest from lidar's native resolution) gives its resources a new config and
  scope, as a custom type does on a new image version. A reference pinned by
  tag alone stays one cache as the tag moves, as a moving tag always has.
- A **resource config scope** owns version history, and belongs to one team
  (ADR-0012). A resource with private history gets a scope of its own; a
  resource with shared history uses its team's one scope of the config that
  has no owning resource, shared across every pipeline of that team that
  hashes the same. A resource type reads that same team scope of its config.
  This is the only way version history crosses pipelines, and it never
  crosses teams: the store refuses a resource pointing at another team's
  scope.
- A resource moving to a new scope because its type's image moved within the
  same repository (or, for a type fetched by check and get, to a new image
  version with the same type source and params) carries its old history
  into the new scope. Both scopes are the resource's team's, so neither the
  carry nor `copy-resource-versions` writes into another team's history. A
  check embedded in a build (a task `image_resource`) never attaches; it
  reads and writes its build's team's scope of the config.
- A **resource cache** is identified by config, version and params. It is
  cluster-wide, team-blind and pipeline-blind. Its content key names the runtime's
  node-local aliases independently of the database row ID.

## Build lifecycle

```
pending ──▶ started ──▶ succeeded | failed | errored | aborted
```

- Abort is a request flag, not a status. A pending build that is aborted is
  re-scheduled so the scheduler can settle it; the terminal status is
  written by finishing.
- Finishing a build that belongs to a pipeline run takes the run lock
  first, so run completion and build completion never race.
- Aborting requires pipeline-operator on any team the build is associated
  with.
- Aborting a v2 run build is scoped to that build. If it cannot finish over
  an open execution or an unsettled capture, finishing records its
  build closure and leaves it unfinished; the run keeps running and a rerun
  of its job is admitted. The build finishes aborted when the closure has
  settled that work, and the run completes through ordinary completion.

## Checks

A check is a build in every way but two: it belongs to a resource rather
than a job, and it usually lives in memory rather than the store. Duplicate
checks are suppressed per resource config scope in process, so two teams
sharing a config each run their own check; the scope records check timing,
and checking is serialized per config, so those checks take turns. Checks skip entirely until
the scope's interval has elapsed unless triggered by hand.

A check of a v2 run's payload is always a stored build, owned by the run. It
is collected by the same rules as any other check: a resource keeps its
scope's last check, and a resource type its newest. An executed check goes
with its execution evidence, and only once every execution is closed: a check
produces no run result, so a closed check execution is inert. So is a closed
get inside the check build, which fetched the check's custom image on a
resource cache miss. An executed check is also kept while it is its
resource's newest check. An open execution, and a build a run output start
names, is never collected.

## Pipeline runs

```
Template ──1:n──▶ Pipeline run ──1:1──▶ Payload ──▶ Jobs ──▶ Builds
              (run header)          (instanced pipeline, instance var `run`)
```

Creation, under a lock on the template:

1. Refuse if the template is instanced, not a template, archived or paused.
2. Normalize run params against the param schema.
3. Allocate the run number and run id; materialize the template's config
   against them; hash it.
4. Insert the run header as running; save the payload as an instanced
   pipeline bound to the run.
5. Create one pending, manually-triggered build per entry job and request
   scheduling.

Completion, under the run lock, whenever a run build finishes:

1. Only a running run completes.
2. Blocked while any run build is pending or started, while any build
   closure of the run is open, or while the payload has a job with
   scheduling requested and not yet performed.
3. Take the latest terminal build of each job. Status is the worst of them:
   errored over aborted over failed over succeeded.
4. A would-be success is refused while any expected job has no terminal
   build in this run. Any other status settles immediately.
5. Write the status, pause the payload as run-completed, and announce.
   Announcement is a wake-up, not delivery. An errored run whose errored
   deciding builds all record an interruption, with no aborted build among
   the deciding ones, also writes its interruption in the same statement: it
   is an interrupted run (ADR-0017). It is errored all the same.
   A run of any terminal status one of whose builds, or one of whose lost
   exact executions, left a lost run that may be alive writes that too, in
   the same record, marked as ended otherwise when it is not an interrupted
   run. So does one with a build whose record does not say either way.
   A build says it on its own row (`builds.lost_run_may_be_alive`), written
   when a step of it says so and not with its status, so a build that
   succeeded, was aborted or was finished by the run's cancellation says it
   as one ended by an interruption does. An errored build that was aborted
   is not one an interruption ended.

A run is never continued, its steps are never repeated in place and its
builds are never rerun automatically. An interrupted run is recovered by a
re-admission: whoever admitted it and waits on it (a landing queue's gate, a
waited `run_pipeline` step) admits another run in its place, at most twice,
unless the run says a lost run of one of its steps may still be running its
command or a job of its template says `repeat_on_node_loss: false`.

A lost run that may be alive holds whatever ended the run. A gate, the
queue's compose and land, a waited `run_pipeline` step and `attempts:` over
one all read it before they admit anything in the run's place, and admit
nothing: the queue pauses, and the step fails and tells its build. A waited
step whose wait is cut short asks its child to stop and leaves it with the
build. A run that is stopping is not a lost run and nothing is said of it;
the build waits for it before it finishes, two minutes at most, and says a
lost run may be alive only if the child ends saying so. A job's build ended
by an interruption is not rerun while such a child was not seen to end. The
build learns of such children from its steps and, as it finishes, from the
admission port's record of its calls, so the answer does not depend on what
a plan run again happened to reach. The
word is written on an answer and never for a question nobody answered. Pods
that could not be asked about are recorded as that and nothing more: a job's
build is not rerun on it, and a run's build asks again for two minutes and
is then finished unmarked. A build is asked about its pods only once it is
known to end, so not while an execution of it has no closure. A run that succeeded goes on as
a succeeded run; it keeps the record.

A run build cannot end while an execution of it has no closure. One that
ended errored over such an execution asks, at its finish, whether the
execution is lost: its pod known dead (terminal, or gone from the API) and no
outcome held by its node, or its node gone. A lost execution is closed as
lost and never run again, the build ends by that interruption, and the run is
interrupted. One whose pod was being taken and was not shown dead in two
minutes is closed as lost too, and its run says a lost run may be alive. An
outcome the node delivers afterwards is refused: the closure is immutable
(ADR-0017). When every execution the build ended over turns out to have an
outcome on its node, nothing is lost and the build is not finished: the
tracker runs its plan again and the step takes the real outcome. A build
aborted while that asking waits is finished aborted: the asking stops on the
abort, and the abort is read again before the terminal write.

The landing queue applies the same rule to its other Runs with one
difference. An interrupted compose Run is composed again, at most twice for
an entry. An interrupted land Run pauses the queue: it may have pushed the
trunk. The land Run the resumed queue admits reports `landed` if the trunk
already holds the candidate.

Reclamation, when a run is terminal and past its retention:

1. Refuse if the run is running or any run build is still pending or
   started.
2. Delete the run's checks, as deleting a pipeline deletes its checks; an
   executed check goes with its closed execution evidence. Detach the job
   builds (and any check whose execution is somehow still open) from their
   job, pipeline, resource or resource type.
3. Delete the payload. The header and detached builds stay.

### What a run fixes, and what it does not

A run's reproducibility is deliberately bounded. It fixes, for the life
of its header: the retained definition revision it was admitted against,
the explicit params and the defaults applied to them, its exact named
Hangar inputs and their routes to task slots, and its immutable terminal
result manifest. Nothing else. Ordinary resource versions, registry tags,
task images, credentials and any other ambient input are not pinned, and
are not recoverable after the payload is reclaimed. Re-running the same
definition, params and inputs is not a claim to reproduce the same result.

### Lock order

Everything that touches a run locks in one order: the team, then the
template, then the run, then the payload and its jobs, then the run's
builds, taking only the ones it needs. The Hangar claim suffix comes after
the run's locks. Run paths take the team `FOR SHARE`. Deleting a team
takes it first, `FOR NO KEY UPDATE` so that run creation's payload insert
(whose team foreign key takes `KEY SHARE`) is not blocked under the template
lock. Destroying a template with its run history takes the team `FOR
SHARE`, then the template `FOR UPDATE`, then its runs in id order. Both
purges and reclamation lock the run's builds before deleting any evidence,
because check collection locks a check build (`SKIP LOCKED`) and then
deletes its executions.

## Invariants the store enforces

- A template is never an instance; a payload is always one.
- A run has exactly one payload while running, and at most one ever.
- Run number is unique per template. Header fields (template, number,
  params, creator, config hash) are immutable once written.
- Run metadata on a job (expected, job key) exists only on payloads and is
  immutable.
- A build's run identity (run, run job name, run job key) is all present or
  all absent, and immutable.
- A task cache belongs to a job, or to a template plus run job name, never
  both.
- A payload cannot be deleted while it still has attached builds, except
  by a run history purge.
- A run's evidence (execution attributions and witnesses, output starts and
  their decisions, cancellation work, credential handoffs, bound inputs) is
  immutable and cannot be deleted, again except by a run history purge by
  its owner: deleting the team, or destroying the template with its run
  history (`purge_run_history`). Both set the one transaction-scoped marker
  (`concourse.pipeline_run_team_purge`, despite its name) that the evidence
  triggers honour; the triggers do not tell the two apart, the purge's own
  scope does. A purge also releases the Hangar claims its runs and input
  uploads held, leaving the claim rows as Hangar's tombstones.
- A template with run history cannot be destroyed by an ordinary destroy.
  Destroying it with its run history refuses while any of its runs is
  running, or while the cancellation worker still holds one of its
  cancellation operations within that operation's term, or while a landing
  queue entry that has not settled names one of its runs or owns an intent
  that does. A settled entry keeps its outcome and loses its run links.
- The one narrower exception is check collection: under its own
  transaction-local allowance it may delete a closed check execution of a
  completed run check build (or a closed get an older check build left
  behind fetching its image), whose witnesses go with it.
  Task and put evidence, any job build's evidence, open executions, anything
  a run output start names, and a lone witness are refused.
- Run retention counts are positive; run status is one of the five.

## The run admission port

The one seam through which anything outside core creates a run. Its method
signatures name no store types. An admission is refused before any row is
touched if the contract key is outside the invocation alphabet; authorization
runs against the reference's team before the template is resolved, so an
unauthorized caller learns nothing about existence. The scoped replay lookup
comes next; a matching invocation replays its original run even if the
template has since changed or Hangar is draining. The caller's hook runs after the run and
payload exist and before commit; its error aborts the whole creation.

Every run is admitted as v2, through the port's one admission: the v2
create route and the `run_pipeline` step both call it. Terminal publication
has one writer, the Run result finalizer (component `run_results`); build
completion only wakes it.

Admission has no operator hold. Authorized callers can create runs of runnable
templates; operators control availability by installing and pausing templates.
Every run requires the Hangar output plane in service (`hangar_enabled`,
written from `hangarOutput.webEnabled`); without it creation is refused.
New captures, credential delivery and input uploads also require that plane.
Executing any run requires its execution control and the warrant key
(`hangar.key`, `--kubernetes-hangar-key`).
Finalization and invocation replay do not require Hangar to remain in service.
A prior run's result can bind as an input while that run succeeded and its
claim is live.
