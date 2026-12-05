---
status: accepted
date: 2026-12-05
---

# An interrupted Run is re-admitted by whoever waits on it

ADR-0015 repeats a step in place and ADR-0016 reruns a job's build when an
interruption takes a pod. Neither applies to a Run: no step of a Run's build
is repeated (its executions are exact, ADR-0006) and a Run's build is never
rerun. So a Run that lost a node ended `errored` like any broken Run. A
landing queue's gate took that for no verdict, spent its one retry on it,
and paused the queue on the second; a waited `run_pipeline` step failed its
build. On preemptible nodes both happen without anything being wrong with
the candidate or the template.

## Decision

A Run whose terminal cause is an interruption is an **interrupted Run**, and
whoever admitted it and waits on it admits another Run in its place: a
**re-admission**. The Run itself is never continued.

- **One budget, at one level.** A Run recovers as a Run and nowhere below
  it. Its steps are not repeated in place and its builds are not rerun
  automatically (ADR-0015, ADR-0016: both already say so, and neither
  changes). The only automatic recovery a Run has is its re-admission, on a
  budget of two (`atc.InterruptedRunReadmissions`), held by the one thing
  that waits on it: a gate of one candidate, or one waited `run_pipeline`
  step of one build. Three Runs in all. Nothing stacks on it: a Run admitted
  in place of another is an ordinary Run, whose own builds are again never
  rerun.
- **What an interrupted Run is.** The Run's status stays `errored`. The
  terminal publication (`FinalizeOutputRun`) also writes
  `pipeline_runs.interruption` when every build that decided the status as
  errored records an interruption (`builds.interruption`, which ADR-0016
  writes only for a build that nothing but an interruption ended) and no
  deciding build was aborted. A build that failed decides nothing, as in
  ADR-0016. The record (`atc.RunInterruption`) is the reason, pod and node
  of the first lost build by id, that build's job, and, when no Run may be
  admitted in its place, why (`not_repeated`). `db.PipelineRun.Interruption()`
  reads it, the Run's API JSON carries it as `interruption`, and the run
  admission port's `ObserveRun` answers with it. It is written once, with
  the status, and nothing is held in a web's memory.
- **Why not a sixth Run status.** `interrupted` as a status would have been
  the plainer model. It is not one because the status is a closed set in
  three places that cannot move together here: a `CHECK` on
  `pipeline_runs.status` and every query that lists the terminal statuses,
  `fly`, and the web UI's decoder, which fails the whole Run list on a
  status it does not know. A Run that reads `errored` with an interruption
  beside it is read correctly by all three as they are. It is also how a
  build says it (ADR-0016): `errored`, with `interruption`.
- **Nothing is run beside a command that may still be alive.** The build's
  record now says, for any build ended by an interruption, whether a lost
  run of one of its steps was not shown dead (`lost_run_may_be_alive`: the
  engine's `CommandMayBeAlive` or `EarlierPodMayBeAlive`). A job's build used
  to be told that only in its log line; a Run's build was told nothing. A
  Run with such a build says `lost_run_may_be_alive` and is never
  re-admitted. A gate holds on it at once: the queue pauses naming it,
  without the no-verdict retry, because that retry would be a Run beside
  the command too. A person who knows the node is dead resumes the queue.
  A `run_pipeline` step admits nothing and fails.
- **That word does not depend on what ended the build or the Run.** A
  lost run that may be alive is a fact about a build and about its Run
  whichever status they end with, and everything that would admit a Run in
  the Run's place reads it first: a gate, the queue's compose and land, a
  waited `run_pipeline` step, and `attempts:` over one. So:
  - A build that something else ended too (it errored for a reason of its
    own, or failed) while a step of it left a lost run possibly alive, or
    while an exact execution of it was closed as lost with its pod not shown
    dead, ends with the status it has and keeps a record all the same:
    `interruption` with `lost_run_may_be_alive: true` and
    `ended_otherwise: true`
    (`db.InterruptedBuild.EndedOtherwise`). It is not a build ended by an
    interruption: it is not rerun, it is not counted in a rerun chain, and
    its Run is not an interrupted Run on its account.
  - A Run says `lost_run_may_be_alive` when *any* build of it says so, when
    any exact execution of it has a lost closure with `pod_known_dead:
    false`, or when a build's record does not say either way (below). That
    is read from every build and every closure of the Run at its terminal
    publication, not from the builds that decided its status and not from
    what one web's finish happened to see. A Run that also ended for another
    reason (errored on its own, failed, aborted) keeps
    `pipeline_runs.interruption` with `ended_otherwise: true` for that one
    word; `atc.RunInterruption.Interrupted()` is false for it and
    `MayBeAlive()` true.
  - Every waiter holds on it before it reads the status as anything else: a
    gate pauses the queue instead of taking the no-verdict retry (also for a
    gate Run that was aborted); compose pauses the queue instead of ejecting
    and composing the next entry; land pauses instead of the land Run a
    failed land is given at once; a `run_pipeline` step admits nothing,
    fails, and tells its build (`exec.NoteLostRunMayBeAlive`), which stops
    `attempts:` from making its next attempt (a call of its own, with a
    child Run of its own) and makes the parent build say the word in turn. A
    gate Run that *failed* still ejects its entry: a red verdict admits
    nothing in the Run's place.
  - **A record that does not say.** `lost_run_may_be_alive` is always
    written, true or false. A build's record without it was written by a web
    built before this decision (ADR-0016 as it first reached `core`), which
    recorded the interruption and not whether the lost run had ended. A Run with such a build is read as one whose lost run may be
    alive, and says that its record did not say. This is what lets the web
    roll: a multi-job Run one of whose builds an older web finished during
    the roll pauses its queue instead of being re-admitted on a `false`
    nobody wrote.
- **The opt-out is the one there already is.** `repeat_on_node_loss: false`
  on a job (ADR-0015, owner ruling 1) now also means, for a job of a
  template, that a Run interrupted in that job is not re-admitted: the
  build's record says `repeat_off`, read from the job's config when the
  build ends (an unreadable config counts as off, and so does a job that is
  no longer in its pipeline), and the Run says so in
  `not_repeated`. And on the job that holds a waited `run_pipeline` step it
  means that step re-admits nothing (`RunPipelinePlan.NoRepeatOnNodeLoss`,
  set with the task's, get's and put's). No field was added to a landing
  queue's gate, to the `run_pipeline` step or to the chart: a template that
  must not run twice says so where its work is declared, and that covers
  every caller of it. An interrupted Run that opted out is treated as an
  errored Run was before this decision.
- **A gate.** `landing.Engine.settleGate` reads the Run. Interrupted, with
  no `not_repeated`, and fewer than two re-admissions so far
  (`landing_gates.interruptions`): the gate is made due another Run
  (`ReadmitGate`), which the same pass admits bound to the same composition
  under the next attempt's contract key. `no_verdicts` is not touched and
  the queue is not paused. With the budget spent, or the template opted
  out, the Run is a no verdict as any errored Run is: one retry, then the
  queue pauses. Resuming a paused queue gives the held gate its retry and
  its two re-admissions back. Every write is in the settle transaction
  keyed by the gate's row and its Run, so a restart replays nothing
  (ADR-0011).
- **A waited `run_pipeline` step.** The step asks the port for the same
  call again under the next readmission
  (`exec.ChildRunRequest.Readmission`). The agentic context's composition
  service keys it `build.<id>.plan.<id>.again.<n>` and records it as the
  call's next **composition iteration** (ordinal n+1); it refuses a
  readmission whose previous iteration was never recorded and one whose
  input digest is not the call's. The step asks only after it has observed
  the Run before it terminal, so one child of a call runs at a time. A web
  that restarts runs the step from the top and re-attaches to each
  iteration in turn; the count is the iteration's ordinal, not memory. The
  last Run's id is the step's result, which later `inputs:` bind. With the
  budget spent the step fails, as it does for any child that did not
  succeed. A step that does not wait observes nothing and re-admits
  nothing. Under `attempts:` each attempt is a call of its own, counted
  from zero at the port, but the budget is the step's: the Runs admitted in
  place of interrupted ones are counted across the attempts, by template,
  in the build's memory, and rebuilt by a web that restarts as it runs the
  attempts again in order. An attempt made after the budget is spent gets
  its one child and none in place of an interrupted one.
- **A Run nobody waits on** (admitted through the API or `fly`, or by a
  `run_pipeline` without `wait`) is not re-admitted. It carries its
  interruption for whoever reads it.

## An exact execution lost with its node has a lost outcome

A Run ends interrupted only when its build ends by an interruption, and a
build cannot end while an execution of it has no closure
(`atc.ErrRunExecutionOpen`). An exact execution whose pod is lost after its
command started is not reported as an interruption: its outcome is unresolved
(ADR-0006, the runtime model's "Exact execution"). A closure used to be an
authoritative finish, an authoritative stop or a never-started cancellation,
and none of them can be had from a node that is gone. That build stayed
`started` and its Run `running` until its gate's `wait` ran out. Most node
losses are of this kind.

So a fourth closure exists: **lost** (Hangar's `lost` classification, used
as the closure's; migration 1789793174). The web writes it. The execution is
never run again, by anyone; its build ends by the interruption, its Run
publishes as interrupted, and the Run is what repeats, as a new Run with new
exact executions that reuses nothing of the lost one.

**Who decides, and when.** A Run build that ended `errored` and cannot
finish over an open execution asks, once, at its finish
(`engine.LostExecutionCloser`, `runs.LostExecutions`). For each open
execution of the build:

- *Its pod is not known dead and nothing is taking it.* It is not lost. It
  stays open and the build is left to the tracker, as before. An unresolved
  outcome on a pod that simply runs is not a lost node.
- *Its pod is known dead* by the rule of ADR-0015, unchanged: the pod is
  terminal, or it has left the API. A Node object that is gone proves nothing,
  and a pod stuck terminating is not dead. The pod is the one the retained
  start names; with no start retained, every pod of the step. The web only
  reads: it removes nothing of an exact execution, a terminal pod included.
  Then the node's ledger is asked, and:
  - an outcome there is the execution's outcome. It is retained and the
    execution is closed by what happened. This includes the outcome a dead
    pod left that the node had not yet been told (the same recovery a
    cancellation uses);
  - the node answers and holds no outcome: lost;
  - Kubernetes shows that the node no longer exists (its Node object is gone
    or the name belongs to another node): lost. The ledger went with it.
    Only Kubernetes shows that. The node plane's own not-found and its
    refusal of an identity are also what a node that is there answers about
    other things, and a lost closure taken on one would refuse the outcome
    that node holds, so they count as a ledger that did not answer;
  - the node exists and its ledger does not answer: it is asked again, every
    second, for two minutes (`runs.LostExecutionGrace`, the grace a repeat
    gives a lost run's pod), and is then lost;
  - the node says it never started: not lost. Closing a start that never
    happened is the cancellation worker's, by the node's stop fence.
- *Its pod is being taken and is still not dead after the same two minutes.*
  It is closed as lost with `pod_known_dead: false`. The build ends as one
  whose lost run may be alive, so its Run says `lost_run_may_be_alive`: a
  gate pauses the queue and nothing is admitted in its place. Before, such a
  Run waited out its gate and got the no-verdict retry beside the command.

A build whose plan ended on nothing but unresolved exact outcomes and
interruptions (`exec.EndedOnLostExecutions`) is then finished by the
interruption of the first execution closed as lost. One that also errored
for a reason of its own has its executions closed and is errored like any
other: its Run is not interrupted. If one of those closures has
`pod_known_dead: false` the build still says that a lost run of it may be
alive (above), and so does its Run.

Whether a lost run may be alive is decided from **every lost closure the
build has**, read back from the Run's rows, and from what the plan's error and
the build's own record said, not from the closures one asking happened to
write. A web that closed one execution with its pod not shown dead and
restarted while it waited on a second is followed by a web that closes only
the second; that web reads the first closure too, and the step it ran again
over the first one says so in its error.

**When every open execution turns out to have an outcome.** A step can end on
an unresolved outcome that exists: its budget for the ledger ran out, or a
journal read failed, under a pod that ended normally (on the job runtime a
finished command leaves a terminal pod). The asking then finds the pod dead,
finds the outcome on the node and retains it; nothing is lost and nothing is
open. The build is **not** finished: its step never took that outcome, and
its error says only that the outcome was unresolved, whatever the exit code
was. The build is left `started`, and the tracker runs its plan again, as it
did before this decision; the step attaches to its closed execution and takes
the real outcome. Finishing there would have ended a land Run `errored` over a
push that succeeded, and the land Run admitted in its place would have read
the trunk as moved and composed a landed entry again. When some executions
are lost and others turned out to have an outcome, the build ends by the
loss; the outcomes are retained in the Run.

**The outcome may exist and not be recorded yet.** An exact execution's
outcome is recorded by the web at the node's ledger, from what the command's
supervisor left in its pod (the exit journal, or a step Job's launcher
record), and only then retained in the Run (ADR-0006). The daemon never calls
the web (ADR-0009), so nothing arrives unasked: an outcome is only ever
learnt by asking. A terminal pod was reported by a living kubelet, so its
node may still hold or yield the outcome. That is why a dead pod alone
closes nothing: the node is asked first, what the dead pod left is read
through it, and an outcome found either way is retained. What bounds the wait
on a node that exists and does not answer is the two-minute grace. After it
the execution is lost although an outcome may sit in that ledger. That is
accepted because the command is known dead, so nothing runs beside it, and
because of what happens to that outcome next.

**A late outcome.** A closure is immutable and there is one per execution. A
node that was partitioned and comes back can only deliver its outcome if a
web asks, and where the answer is retained (`RecordRunExecutionWitness`) a
finish for an execution closed as lost is refused with a conflict: the lost
closure stands. The interrupted Run is terminal, and a terminal Run's status
and result manifest are immutable; its gate already points at the Run
admitted in its place. Nothing of the superseded Run is read again, so a
candidate cannot land on it. The replacement Run has its own executions and
is not touched.

**A web restart between "pod known dead" and "recorded lost".** Nothing is
held in memory. The build is still `started`, the tracker runs its plan
again, the plan ends again on the unresolved execution, and the finish asks
again from the top: Kubernetes, the node, the Run's rows. A restart after the
closure and before the build finished is the same from the other side: the
step, run again, finds its execution closed as lost and ends by the
interruption the closure records, before any node is asked or any pod made
(`runs.ExecutionStarter.PrepareContainer`). A step run again whose
execution's node is gone ends by the loss of that node. The two-minute grace
starts again with each ask.

**A capture.** A capturing execution that is lost leaves its capture row
pending. Nothing here fails it: the capture deadline does, as for any
capture whose step never sealed, and the build's finish waits for that as it
always has. A lost task with a Run result therefore ends its Run when its
capture deadline passes, not two minutes after the loss.

## The landing queue's compose and land Runs

- **A compose Run** changes nothing outside itself: it reads the trunk and
  the submit ref and publishes a composition. An interrupted one is composed
  again in its place, at most twice for one entry
  (`landing_entries.compose_interruptions`), and the entry is not ejected
  for the node its compose happened to be on. One that left a lost run
  possibly alive pauses the queue naming it and is composed again when a
  person resumes. With the budget spent, or a compose template that opted out,
  the entry is ejected as for any compose Run that did not succeed.
- **A land Run is not re-admitted.** The land step pushes the trunk, and it is
  not idempotent in the way that matters: it compares the trunk with the
  candidate's base, so a trunk that a lost land Run of this candidate already
  moved reads to the next land Run exactly as a trunk something else moved,
  and its verdict is `moved`. The engine would compose again an entry that
  has landed. So an interrupted land Run pauses the queue, naming the
  interruption and saying what to look at; the intent is freed for another
  land Run of the same candidate, which the resumed queue admits. It is not
  ejected, and it is not the ordinary failed land, which is given another
  land Run at once. (That ordinary path has the same blind spot for a land
  Run that pushed and then errored some other way; this decision does not
  change it.)
- **Either, ended for another reason beside a lost run that may be alive,**
  pauses the queue too, whatever its status: nothing is composed in a
  compose Run's place, and a land Run is not given the land Run a failed land
  gets at once.

## What this decision does not close

- **An overdue gate Run.** A gate Run still `running` when its `wait` runs
  out is asked to stop and its gate is given the no-verdict retry in the same
  transaction. A request to stop is not a stop: the new gate Run is admitted
  while the commands of the old one may still be running, on a node that
  answers or on one that does not. This predates the decision and is
  unchanged. It is not closed here because the only safe form is to wait
  for the old Run to be terminal before the retry, and a Run whose
  cancellation cannot reach its node never becomes terminal: the gate would
  stall with the queue neither advancing nor paused. Where a gate's work
  must not overlap itself, its template has to make it safe to.
- **A build an older web finished beside a lost run that may be alive, for
  another reason.** A web built before this decision wrote no record for
  such a build, and nothing
  distinguishes it from any errored build. Its Run is retried as before.
- **The cancellation worker and a lost closure.** A closed execution is
  done for the cancellation worker, a lost one included: it stops nothing
  more. For a closure with `pod_known_dead: false` that leaves the command
  to Kubernetes: its pod was being deleted or evicted when it was closed,
  and the kubelet ends it when its node returns. A cancellation that raced
  the closure and brings a finish is refused by the closure, retried, and
  then finds the execution closed.


## Consequences

- Migration 1789793173 adds `pipeline_runs.interruption` (nullable jsonb)
  and `landing_gates.interruptions` (integer, default 0). Migration
  1789793174 lets a Run execution's closure be `lost` and adds
  `landing_entries.compose_interruptions` (integer, default 0). Nothing is
  rewritten; an older web ignores the columns, so the web may roll. A gate
  Run that an older web settles during the roll is settled the old way, and
  an older web that meets a `lost` closure reads it as a closure, which is
  all it asks of one. A build an older web finished by an interruption has
  no `lost_run_may_be_alive` in its record, and a Run finalised by a new web
  over such a build is held, not re-admitted (above): a queue can pause
  during the roll on a Run whose lost run had in fact ended.
- A Run build that ends over an open execution now holds its finish for up
  to two minutes per open execution while a pod is being taken or a ledger
  does not answer. Before, it returned at once and the tracker ran the plan
  again.
- An execution on a node that stays registered but never answers again is
  closed as lost after two minutes although its ledger still exists. Its
  outcome, if it had one, is refused when it turns up.
- A queue now pauses on an interrupted land Run, where it used to admit
  another at once. That costs a person's look at the trunk for every land Run
  lost to a node.
- An interrupted gate Run that is re-admitted runs the gate's work again
  from the start, up to three times for one gate of one candidate, and the
  `wait` of each Run is its own. A queue's worst case for one gate grows
  from two Runs to four before it pauses (two re-admissions, then the
  no-verdict retry).
- A gate Run that left a lost run possibly alive now pauses the queue on
  the first such Run. Before, it was an errored Run and got a retry beside
  that command.
- A build that errored for a reason of its own, or failed, beside a lost
  run that may be alive now carries `interruption` in its API JSON, with
  `ended_otherwise: true`. A reader that took any `interruption` to mean
  "ended by an interruption" has to read that field; so does a reader of a
  Run's.
- A queue now pauses on a compose, gate or land Run that failed, errored on
  its own or was aborted beside a lost run that may be alive. Before, the
  entry was ejected, retried or landed again at once.
- A build's API JSON gains `lost_run_may_be_alive` (always present),
  `repeat_off` and `ended_otherwise` inside `interruption`; a Run's gains
  `interruption`; a landing gate's gains
  `interruptions`. No `fly` table and no page of the web UI shows them: an
  interrupted Run reads `errored` there, and a gate says what happened in
  its `last_error`.
- A re-admitted `run_pipeline` child leaves the interrupted Run in the
  template's history beside the one that replaced it; the build's log names
  both.
