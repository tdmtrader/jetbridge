---
status: accepted
date: 2026-12-04
---

# A build lost with its node is rerun

ADR-0015 repeats a step in place when an interruption takes its pod. Some
interruptions it cannot absorb: the step's two repeats are spent, the repeat
could not be started (the earlier run could not be shown dead, no node could
take it), or an input was only on the lost node. The step then ends errored
with the interruption as its typed cause, the build ends `errored`, and on a
cluster of preemptible nodes someone reruns it by hand.

## Decision

A job's build whose only terminal cause is an interruption is rerun
automatically: a new build of the same original, with the inputs the
original had, made exactly as a rerun a person asks for.

- **What counts as ended by an interruption.** The error the build's plan
  ended with, read as a tree of causes (`exec.EndedByInterruption`): every
  cause must be an interruption. An `in_parallel` whose errored steps were
  all lost qualifies. One lost step beside a step, or an `ensure` or
  `on_error` hook, that errored for a reason of its own does not: the rerun
  would end on that reason, and it is what the reader of the build has to
  see. A step that *failed* is not an error and decides nothing: the rerun
  meets the failure again and ends `failed`, which is the truer status. With
  `attempts:`, the last attempt's error is the build's.
- **The cause is on the build.** `builds.interruption` (jsonb: `reason`,
  `pod`, `node`, `command_started`) is written with the build's terminal
  status, only for a build ended by an interruption, whether or not it is
  rerun. `db.Build.Interruption()` reads it and the build's API JSON carries
  it as `interruption`. Nothing about the rerun is held in a web's memory.
- **Where the rerun is made, and that it is made once.** In
  `db.Build.FinishInterrupted`, inside the transaction that completes the
  build (`build.finish`). A restart cannot fall between "the build ended" and
  "its rerun exists": both commit or neither does, and a build left `started`
  is picked up by the next web's tracker, whose step finds the lost pod
  again. The transaction takes the build's row before it decides, with the
  lock its own UPDATE of the row takes (`FOR NO KEY UPDATE`), and then the
  job's row: the order every finish has. A stronger lock on the build's row
  would block the foreign key check of a transaction that holds the job's
  row and points at this build (`jobs.next_build_id`, a rerun's `rerun_of`)
  and deadlock with it. A second
  finish of the same build (a second web, a repeated call) waits for the
  row, finds the build completed, and records and reruns nothing; a web
  holding a stale copy of the build then fails on the build's event
  sequence and its whole finish rolls back. Behind both, the rerun names the
  build it was made for in `builds.interrupted_build_id`, which has a unique
  index: no two reruns can name one interrupted build.
- **The budget.** Two automatic reruns of one original build
  (`db.InterruptionReruns`), counted as the reruns of that original with
  `interrupted_build_id` set, while holding the job's row, so two builds of
  one original that end together are counted one after the other. A rerun
  of a rerun is a rerun of the original,
  so the chain `5`, `5.1`, `5.2` is the whole of it: with the step's own two
  repeats, a step's command can run nine times, and more under `attempts:`.
  A rerun a person makes counts against nothing and resets nothing; if it is
  lost in turn it is rerun like any build, from the same budget of its
  original.
- **It is scheduled like any rerun.** The rerun is a pending build made by
  the function that makes a person's rerun (`createRerunBuild`). It takes the
  original's inputs when it is scheduled (`AdoptRerunInputsAndPipes`), sorts
  beside its original among the job's pending builds, and waits for
  `serial`, `serial_groups` and `max_in_flight` as they do. Nothing starts
  it early. Its plan is built from the job's config at that time, as a
  person's rerun's is.
- **What is never rerun automatically.**
  - A build of a job that says `repeat_on_node_loss: false`. One field
    governs both the step's repeat and the build's rerun (owner ruling 1).
    Read from the job's config when the build ends.
  - A build with no job: a one-off build has nothing to pin and nobody to
    rerun it for; a check runs again on its interval.
  - A Run's build (`builds.pipeline_run_id`, or a job of a Run's payload
    pipeline). A Run recovers as a Run (ADR-0006, owner ruling 3): by a
    re-admission (ADR-0017). The build still records its interruption, and
    with it whether a lost run may be alive and whether its job turned
    repeats off, which is what its Run reads.
  - A build its user aborted (`builds.aborted`), even when the step's error
    was the interruption and not the cancelled context.
  - A build whose job is paused or no longer in the pipeline, or whose
    pipeline is paused or archived, when the build ends. Nothing reruns it
    later either: unpausing starts no rerun. A person who wants it reruns
    it.
  - A build that also errored for another reason (above).
  - A build with a step whose lost run may still be running its command
    (`runtime.ErrEarlierRunMayBeAlive`). An interruption says the pod was
    being taken, not that its command has ended, and a rerun of the build
    would be a second command beside it. So no rerun is made until the lost
    run is known dead by ADR-0015's rule and nothing else: its pod is
    terminal, or its pod has left the API. A step that is repeated has that
    shown by the repeat's setup, which refuses the repeat otherwise. A step
    that is not run again (below) asks the same before it ends. Either way
    a run not known dead after two minutes leaves its pod as it is, the
    build gets no rerun, and its line says so. A person who knows the node
    is dead reruns it.
  - A build whose job's config cannot be read when it ends. The build is
    still finished errored, with the reason in its line; left `started` it
    would be tracked and lost again for as long as the config stayed
    unreadable.
- **The last lost run is shown dead before the build can be rerun.** The
  error a runtime returns for an interrupted run carries the way to show
  that run dead (`runtime.LostRunConfirmer`; in jetbridge the step's
  container, `confirmLostRunDead`): the ordinary deletion of the run's Job
  or pod, the wait, and the refusal of ADR-0015, applied to the run's own
  Job or pod as well as an earlier one's. A step that an interruption ended
  and that is not run again asks through it before it returns
  (`runtime.ConfirmLostRunDead`): `exec.repeatInterruptedRuns` when the
  repeats are spent, `exec.WithoutInterruptionRepeatsStep` for a step whose
  repeats are off. A task, a get, a put and a check all pass through one of
  the two. A refusal becomes the step's error, with
  `ErrEarlierRunMayBeAlive` in its chain. The runtime asks by the step's
  name, so a run is never asked about once a repeat of the step has been set
  up: the repeat's Job or pod then stands under that name, and would be taken
  for the lost one, its record of a finished command with it. A web that restarts in the middle tracks the build
  again; its step finds the lost pod, ends with the interruption and asks
  again. An exact execution's error carries no such way, so nothing of a
  Run's lost execution is removed.
- **The build is told, not only the error.** A step's error does not always
  reach the build's end: a `try` swallows it, a fail-fast `in_parallel` drops
  what a step it cancelled returns, `attempts:` goes on past it. So a step
  that leaves a lost run possibly alive also tells the build's own record
  (`exec.LostRuns`, in the build's context), and the rerun is refused when
  either the error or the record says so. A step that was cancelled with a
  run lost — this run, or the one before a repeat that was cancelled on its
  way to the runtime — waits on no pod, and is recorded as one whose run may
  be alive: it was never shown dead. `attempts:` makes no further attempt
  after one that ended beside such a run, which would be the command run
  beside it.
- **A build that was run before is asked about its pods.** What the steps
  tell the record is what they did, and a plan run again from the top by a
  web that restarted does not reach every step it reached before
  (ADR-0015). So when a build that already had a container when its tracking
  began ends by an interruption, the runtime is asked whether any step pod
  or step Job that carries the build's id is not known dead, before the
  rerun is decided. One that is not, or a list that fails, and the build is
  not rerun; its log names the pod, or says the pods could not be asked
  about. The question is asked only of a build that an interruption ended,
  so an aborted build is untouched, and it is asked after the record: a
  build already refused is not asked. `attempts:` asks the same of the pods
  of the attempt that just ended before it makes the next.
- **A timeout that drops an interruption tells the build first.** A step
  past its timeout ends as a timeout, with no error, whatever its error was
  (a check, a get and a put say so themselves; `timeout:` drops the error of
  the step under it), and it waits on no pod. A run lost as the timeout
  expired was therefore not shown dead, and is told to the build's record as
  one that may be alive before the error goes.
- **Every run a step lost is asked about, however the step ends.** The
  runtime shows an earlier run dead when it sets a repeat up, but the step
  cannot see that it did: a repeat can end without reaching the runtime, on
  an ordinary error (a config file that cannot be read), by a failure of a
  step it runs inside itself, or by succeeding (a get answered from a
  cache). So when a step that lost a run ends, in any way, each run it lost
  that nothing here showed dead is asked about, and one that cannot be shown
  dead is told to the build's record. The step's own result is not changed.
  A run that a repeat's setup disposed of is not asked about again: the
  setup says when it has (`runtime.LostRunsDisposed`), and from then on the
  step holds nothing against the runs before that repeat.
- **What the build shows.** The original stays in history as `errored`. Its
  step's error says what was lost, as before. One more `error` event,
  written before the build's status event, says what was done. It is an
  error of the lost step: the origin of the build's latest error event that
  carries an interruption, or the plan's root when no step said so. The web
  UI draws nothing for a plan's root that is an `in_parallel` or a hook, so
  a line at the root would show only in `fly watch`; and the UI now shows a
  step's second error under its first instead of in its place. The line: `this build was lost with node <node> (<reason>); rerun 5.1 was
  started automatically with the same inputs (automatic rerun 1 of 2)`, or
  `...; it is not rerun automatically: <why>`. When the budget is spent the
  last rerun's line names each run of the chain and the node it was lost
  with. A Run's build, an aborted build and a build with no job get no such
  line. The rerun's JSON says `automatic_rerun: true`.
  `concourse.builds.interruption_reruns` counts reruns by
  `interruption.reason`.

## The job's colour follows the rerun

Verified, and pinned by a spec (`atc/db/build_interruption_test.go`, "leaves
the job showing the original until the rerun ends, then the rerun").

The dashboard, `fly jobs` and the job page read a job's finished build from
`jobs.latest_completed_build_id` and its next build from
`jobs.next_build_id` (`atc/db/job_factory.go`, the joins on `builds l` and
`builds n`; `job.FinishedAndNextBuild`). Both are rewritten whenever a build
of the job finishes (`build.finish`):

- `updateLatestCompletedBuildForJob` takes the newest completed build that
  is not a rerun, and then the newest completed rerun of *that* build if it
  has one. So once `5.1` ends, the job's finished build is `5.1`, not `5`.
- `updateNextBuildForJob` takes the oldest pending or started build that is
  not a rerun or is a rerun of that same newest completed original. So while
  `5.1` waits or runs, the job shows `5` (errored) as finished with `5.1` as
  its running next build, and turns to `5.1`'s status when it ends.

Two things follow from the same rule and were left as they are, because they
are how a person's rerun behaves too. If a newer build of the job (`6`) has
already completed, the colour is `6`'s and the rerun of `5` does not change
it. And `fly builds` lists builds by id, so the errored original stays in
the list below its rerun.

## Consequences

- Migration 1789793172 adds two nullable columns and a partial unique index
  to `builds`. It rewrites nothing; an older web neither reads nor writes
  the columns, so the web may roll. It is forward-only like its neighbours.
- A build with a put is rerun, and the put runs again. The owner ruled that
  the default; `repeat_on_node_loss: false` is the way out.
- A rerun is a new build with the same inputs, not a continuation: steps
  that had finished run again.
- The web UI shows one error for a step, so it shows the line in place of
  the lost step's own error, which is why the line repeats what the build
  was lost with. Appending a step's later error to its earlier one is a
  separate change to the UI. It shows neither `interruption`
  nor `automatic_rerun` as fields of their own. `fly builds` shows them only
  with `--json`.
- An interrupted step that is not run again waits for its lost run to be
  known dead before it ends, and so can hold the end of its build for up to
  two minutes when the pod is stuck terminating on a node that does not
  answer. A terminal pod and a pod that has gone cost nothing. This also
  holds for a job that turned repeats off, a one-off build and a check,
  which are never rerun: the step asks without knowing what its build is.
  An aborted build and a step past its timeout do not wait.
- The lost pod of a step that is not run again is deleted by that step, on
  both step runtimes. On the exec step runtime the pause pod of such a step
  used to stay until the build's containers were collected; there is no
  longer anything of it to `fly intercept`.
- A node that stops answering while its pod still reads Running is still not
  an interruption (ADR-0015); nothing here is reached until Kubernetes
  deletes or fails the pod.
- The landing queue is untouched by this decision: its gates are Runs,
  which ADR-0017 recovers.
