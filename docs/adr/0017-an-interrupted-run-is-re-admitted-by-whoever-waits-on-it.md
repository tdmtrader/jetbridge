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
  - **The build's row says it, whatever the build ends as.** A build a
    step of which left a lost run possibly alive, or an exact execution of
    which was closed as lost with its pod not shown dead, says so in a
    column of its own, `builds.lost_run_may_be_alive` (migration
    `1789793175`), and ends with the status it has: succeeded, failed,
    errored for a reason of its own, aborted. `builds.interruption` stays
    what ADR-0016 made it, the record of a build that nothing but an
    interruption ended; a build that ended any other way has none, so it is
    not rerun, not counted in a rerun chain, and every reader of
    `builds.interruption` (the build's API JSON, `fly`, the rerun chain)
    reads what it read before. A succeeded build is not shown as
    interrupted.
  - **It is written when it is learnt, not with the status.** The engine
    writes the column the moment a step tells the build
    (`exec.LostRuns.OnMayBeAlive`, `db.Build.NoteLostRunMayBeAlive`), on the
    step's goroutine. So it holds for a build that succeeds past a `try`
    around a waited `run_pipeline` step, one that is aborted, one that a
    Run's cancellation finishes outside the engine, and one the web leaves
    started for the next web. Before any finish the engine makes sure of it
    again, and a build whose row could not be told is not finished: its
    finish is what lets something be admitted in its Run's place. A write
    that fails is made again every second until it lands or the web lets
    the build go, when it is made one last time; a web that drains waits
    for that last write before it exits. (A step that says the word after
    the web has let its build go gets one write and no retry: the web no
    longer tracks that build.) A web
    that runs a build again reads the column first and takes it as said,
    and tells the build's steps: what the engine keeps in memory ends with
    the web, a plan run again may find nothing of what the run before it
    could not show dead, and the row does not say which step left the run,
    so no `attempts:` of such a build makes a further attempt.
  - **The word means a lost run, and is written on an answer only.** It
    blocks automatic recovery for good and can pause a queue, so it is
    never written for a question nobody answered or for a cancellation that
    is still in progress. Where the engine cannot tell, it leaves the build
    unfinished and asks again.
  - **A Run's build that was run before is asked about its pods as it
    ends, however it ends** (succeeded, failed, errored on its own, or by an
    interruption alone), as a job's build ended by an interruption already
    was (ADR-0016): a step the plan did not reach this time has the pod a
    web before made for it, and a pod of an earlier run that is not known
    dead is such a run. A job's build that ends for a reason of its own is
    not asked: nothing reads the word of one.
  - **"Nobody answered" and "a lost run may be alive" are two facts, and
    stay two all the way down.** An answer that names a pod is the word: it
    is written on the build's row at once (the build may yet be finished by
    an abort) and, for a build an interruption ends, in the interruption's
    record (`lost_run_may_be_alive`). A question that got no answer (the
    list failed, or the web has no runtime to ask) is recorded as only that
    (`db.InterruptedBuild.EarlierPodsUnanswered`, the record's
    `earlier_pods_unanswered`): it is not written to the column, and a Run
    does not read it as the word. What follows from it differs by build:
    - *A job's build ended by an interruption* is asked once. Unanswered, it
      is not rerun automatically, as in ADR-0016, and its log says that its
      pods could not be asked about. Nothing else follows. A web that
      drains while it asks ends the question unanswered the same way, as it
      did before this decision.
    - *A Run's build*, however it ends, asks again every five seconds for
      two minutes. Still unanswered then, it is finished as it would have
      been and says nothing of a lost run: an interrupted Run with such a
      build is re-admitted like any other. A web that drains while it asks
      leaves the build started for the next web.
    A build aborted while it is asked about is finished aborted, whichever
    it is: the question, which waits up to two minutes for a pod that is
    ending, reads the abort flag every two seconds.
    The split is made where the build finishes, not at each step. A step
    under `attempts:` that cannot ask about the pods of the attempt that
    just ended still makes no further attempt (ADR-0016's ruling: the next
    attempt would run a command beside them), and writes no word for it
    either. That is acceptable because all it costs is the further attempt
    of that one build.
    While a Run's build asks again it also reads the abort flag, after each
    ask and every two seconds between them, and once more on an answer
    before it is finished: a list that fails or answers at once returns
    before the question's own watch has looked.
  - **The pods are asked about only once the build is known to end.** A
    Run's build does not end while an exact execution of it has no closure
    (`db.Build.HasOpenRunExecution`, `atc.ErrRunExecutionOpen`). Such a
    build may be left open and end later as any other build does, and the
    open execution's own pod, which may simply be running, is the closer's
    question, settled in the closure (below). So nothing is asked and
    nothing written while an execution is open: the finish first lets the
    closer close what is lost, and asks about the pods only then. Asked
    earlier, the build named its own live execution and kept the word after
    it ended normally; and a pod that died while the closer waited was
    marked here and then closed as known dead, the column refusing a
    re-admission the closure allows.
  - **A pod whose exact execution has an outcome is not asked about.** The
    exec step runtime's pause pod outlives its command, and one whose task
    a web recovered after a restart has no exit recorded on it, so it reads
    as running. A closure with an outcome, a stop or as never started says
    the command ended (`db.Build.EndedRunExecutionPlans`). So does a
    closure as lost with `pod_known_dead: true`: it was written on the pod
    the command ran in being terminal or gone, and a pod of that step which
    is there afterwards is a pause pod in which the execution was not
    started: its start is retained. An older web made one when it ran the
    step again; a step run again over an execution that started now makes
    none ("The plan run again while the execution's pod is ending", below),
    and one whose execution is closed as lost never did. The
    closer already reads only the pod the start names
    (`runtime.ExecutionPods`); asked about here, the replacement pod read
    as a lost run that may be alive, and a Run whose command was known dead
    paused its queue instead of being admitted again. A closure as lost
    with `pod_known_dead: false` says nothing of the command, and its pod
    is asked about.
  - A Run says `lost_run_may_be_alive` when *any* build of it says so (the
    column, or an interruption's record), when
    any exact execution of it has a lost closure with `pod_known_dead:
    false`, or when a build's record does not say either way (below). That
    is read from every build and every closure of the Run at its terminal
    publication, not from the builds that decided its status and not from
    what one web's finish happened to see. A Run that also ended for another
    reason (errored on its own, failed, aborted) keeps
    `pipeline_runs.interruption` with `ended_otherwise: true` for that one
    word; `atc.RunInterruption.Interrupted()` is false for it and
    `MayBeAlive()` true. A Run that *succeeded* with such a build keeps the
    record too and is a succeeded Run to everyone who waits on it: nothing
    is admitted in a succeeded Run's place. The one waiter that does admit
    something after a succeeded Run reads the word first: a land Run that
    succeeded and did not land (the landing queue's compose and land Runs,
    below).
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
  - **A step that swallows the call's outcome does not swallow the word.**
    The build is told through its context, not through the step's result,
    so `try`, `ensure` and the `on_*` hooks, an `in_parallel`, an `across`
    and `attempts:` change nothing of it.
  - **A child that is stopping is not a lost run.** A wait that is cut
    short (a `timeout` over the step, a sibling's failure in a fail-fast
    `in_parallel`, an abort) asks the child to stop and returns. A child
    Run becomes terminal only once its cancellation is worked through, its
    pods' grace periods pass and its captures settle, which is rarely
    within seconds. Nothing is said of it while it stops: not to the build,
    not to its Run, not to `attempts:`. Only what the child says of itself
    when it ends counts, and two things hear it:
    - *The next attempt of the step.* One child of a step runs at a time,
      across its attempts too. A call names the calls the same step made in
      earlier attempts (`exec.ChildRunRequest.After`), and the composition
      service admits no Run for it while the last Run of one of them has
      not ended, or beside one that ended saying a lost run of it may be
      alive; it answers with that Run and admits nothing
      (`composition.Request.After`, read from the calls it recorded, so it
      holds whichever web asks and however often the plan is run again; a
      call that already has its Run re-attaches regardless). The step waits
      for the earlier Run for as long as its own attempt may run (its
      `timeout:`, an abort) and asks again; when the earlier Run says the
      word the step admits nothing, fails and tells its build, which ends
      the attempts.
    - *An attempt that is over admits nothing more.* A web that restarts
      runs the attempts again from the top. An earlier attempt whose child
      was lost with its node as its wait was cut short, before the step saw
      it end, finds that child interrupted with nothing spent, and would
      admit another in its place while the later attempt's child runs. So a
      call also names the calls the step makes in later attempts
      (`exec.ChildRunRequest.Before`), and once one of them has a Run the
      service admits nothing for the earlier call that it does not already
      have (`composition.Result.Superseded`, read in the admitting
      transaction from the calls it recorded). The step fails without a
      Run, and the later attempt is come to and attaches to its own. (A
      child that was asked to stop can only end aborted, never interrupted,
      so this is the case of a stop request that did not land in time.)
      Nothing is counted against the step's two re-admissions, and nothing
      announced, for a Run the port did not admit.
    - *Two webs asking at once.* A build's tracking lock is released while a
      draining web's goroutine is still live, so an earlier attempt's
      re-admission and a later attempt's first Run can be asked for by two
      webs at the same moment, under different contract keys. A request
      that names other attempts therefore takes a lock on its build in the
      admitting transaction (`pg_advisory_xact_lock`, keyed on the build)
      and holds it to commit. Under it the service reads the earlier calls'
      last Runs again, whether a later call has a Run, and how many Runs
      the earlier calls were given in place of interrupted ones
      (`composition.Result.EarlierReadmissions`), so one of the two is
      admitted and the other is told of it, and the count a later attempt
      is told is final. One thing is read before the lock, because the port
      must not be observed inside its own transaction: that each earlier
      Run has ended and does not say a lost run of it may be alive. A
      terminal status does not change, and the Runs observed are matched by
      id under the lock; if they moved, the reading is made again. The lock
      is per build, not per step: the service is told the plans of a step's
      other attempts, not which step they are.
    - *The build, before it finishes.* The engine waits for each child a
      step of the build asked to stop to end before any finish, aborted
      included, for two minutes in all. Each asking is a request to the
      database and is given the same two minutes and no more, and is given
      up when the web lets the build go: one that does not answer holds
      neither the build's finish nor a web that drains. One that ends saying
      the word makes the build say it. Which children those are is read from two places.
      The step leaves its child with the build
      (`exec.LostRuns.StoppedChildRuns`); that is in the engine's memory,
      ends with the web, and is not always rebuilt, because a plan run again
      does not always reach the step: one cancelled by a failed sibling
      before it asked the port for anything leaves nothing. So the engine
      also reads the port's own record of the build's calls as the build
      finishes (`exec.BuildChildRuns`, `composition.Service.RunsOfBuild`:
      the last Run of each call, read through the port as the build), and
      waits for those that were asked to stop. That record is written with
      each admission and does not depend on what the plan reached. A Run
      nobody asked to stop is not waited for: a call that does not wait
      leaves its child running by design. A web that drains meanwhile
      leaves the build started, and the next web reads the record again;
      that holds for an aborted build too.
      It holds as well for a build the web finishes without running a
      step, because its plan cannot be made into steps or its variables
      cannot be resolved (after a restart, say): the build's record of lost
      runs exists before either of those finishes, so a child that ended
      saying the word is heard and the row is told before the build is
      errored.
      One that was not seen to end in the two minutes says nothing. A
      build that ends any way but by an interruption then writes the word
      on its row, the one thing its Run reads of it whatever it ends as (a
      stopped child that has not ended, below); a job's build ended by an
      interruption is then **not rerun automatically**
      (`db.InterruptedBuild.StoppedChildRun`, the record's
      `stopped_child_run_not_seen_to_end`). The rerun is a new build, its
      `run_pipeline` step a new call that no earlier call stands before, and
      it would admit a new child beside the one that never ended; a child
      whose cancellation cannot reach a lost node is exactly the child that
      does not end. A record that could not be read for the two minutes
      refuses the rerun the same way, and is recorded or written the same
      way.
      Core reads none of this from the agentic context's tables (the
      boundary `architecture_test.go` states): it asks the port. That is
      also why the Run's publication does not read its builds' children
      itself, and a child that has not ended has nothing to read yet.
  - **An abort wins over an interruption.** A build its user aborted is
    not finished by an interruption, and a Run with a build that was is not
    an interrupted Run: the terminal publication reads `builds.aborted` of
    every build that decided the status. The finish that asks whether a
    build's exact executions are lost can wait minutes (below); it reads
    the abort flag while it waits and stops waiting on one, and reads it
    again after the asking and before the terminal write, whatever was
    closed. Such a build is finished aborted. The question about a build's
    pods is cut short by an abort the same way.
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
  succeed. A child that succeeded and says a lost run of it may be alive
  is the step's success, and the build is told that word all the same. A
  step that does not wait observes nothing, re-admits nothing, and is not
  ordered among the attempts of its step: it is held for no earlier
  attempt's child. Under `attempts:` each attempt is a call of its own, counted
  from zero at the port, but the budget is the step's: the Runs admitted in
  place of interrupted ones are counted across the attempts, in the build's
  memory, and rebuilt by a web that restarts as it runs the attempts again
  in order. That memory alone can hold fewer than were spent: an attempt
  run again is not always run to its end (a step beside it that fails fast,
  or a timeout, cuts it short before it has followed its Runs again), and
  the attempt after it would then be given the two again. So the port says,
  with every Run it answers a call with, how many Runs its record holds
  that the step's earlier calls were given in place of interrupted ones
  (`exec.ChildRun.EarlierReadmissions`: the iterations after the first of
  each call named in `After`), and the step keeps the budget by whichever
  is more, that plus its own call's or the build's memory. An attempt made
  after the budget is spent gets
  its one child and none in place of an interrupted one. The count is one
  step's and no other's: two `run_pipeline` steps under the same
  `attempts:` are told apart by where each one's plan is among its
  attempt's plans, the same place in every attempt, and not by the template
  they run. The attempts of one step run one after another, so what a step
  counts does not depend on the order its siblings are replayed in.
- **The budget limits what a step admits, never what it is attached to.**
  A step that would admit no further Run still asks the port for the one
  already admitted for the next readmission, and for nothing else
  (`exec.ChildRunRequest.ReattachOnly`, `composition.Request.ExistingOnly`:
  the call's next iteration if it is recorded, `Absent` if it is not, and
  no Run is admitted by the asking). A Run a web before this one admitted
  is found and followed to its end; only when there is none does the step
  fail on the budget. A Run of the call is never left unwatched because
  this web counted otherwise.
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

**Who decides, and when.** A Run build that cannot finish over an open
execution asks, once, at its finish (`engine.LostExecutionCloser`,
`runs.LostExecutions`), whatever its plan ended as. Mostly that is
`errored`. A plan also ends succeeded or failed over an open execution: a
`try` or a `timeout` took the error of the step that lost its pod, or a
step run again ended failed by its recorded outcome and a fail-fast
`in_parallel` cancelled a sibling before it reattached to its own
execution. Run again, such a plan ends the same way, so a finish that asked
only for an errored build left the build started and its Run running until
its gate's `wait` ran out. Closing the execution does not change what the
plan ended as: the build is finished succeeded or failed, with no
interruption, and its Run is not an interrupted Run; a closure with
`pod_known_dead: false` still makes the build, and its Run, say that a lost
run may be alive. For each open execution of the build:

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
  The ledger of its node is asked once first, where Kubernetes still shows
  the node: the command can have ended with its outcome on the node while
  the pod is still terminating and the web never heard (a lost
  acknowledgement), and a lost closure, being immutable, would refuse that
  outcome when it came. An outcome there is retained and the execution is
  closed by what happened. With no outcome, no answer, or no node,
  it is closed as lost with `pod_known_dead: false`. The build ends as one
  whose lost run may be alive, so its Run says `lost_run_may_be_alive`: a
  gate pauses the queue and nothing is admitted in its place. Before, such a
  Run waited out its gate and got the no-verdict retry beside the command.

The two minutes bound the asking itself, not only the time between asks:
each request to Kubernetes and to the node is given what is left of them
(ten seconds at least, for one made as they run out), so a request that is
accepted and never answered comes back as no answer. What is decided is
recorded under the finish's own context.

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

**The plan run again while the execution's pod is ending.** A web that
drains while a step's pod is being taken leaves the build started: its
closer is cancelled with it, and the execution stays open. The next web runs
the plan again within a second, and the step, with no exit recorded on its
pod, comes to the runtime to be run. The runtime used to make a pause pod
there whatever had run in the one before: it deleted a pod that had ended
and created its replacement at once, and created one in place of a pod that
had gone. A pod that ended under a deletion keeps its name until the kubelet
confirms, for about a second, and a creation under that name is refused
(`object is being deleted: pods "…" already exists`). The step ended on that
refusal, which read as a reason of the build's own: the finish closed the
execution as lost and finished the build errored like any other, and its Run
published no interruption. A gate spent its one retry for a Run with no
verdict on a node loss; a compose Run would have ejected its entry and a
waited `run_pipeline` step failed. Seen on one web restart of six on a
three-node simulation, in a window 0.85 s wide.

The runtime now asks the node's ledger, before it deletes or makes anything,
whether the execution's command had started (`Container.Run`,
`exact_ended_pod.go`):

- *It started.* No pod is made and none is deleted: the command is never run
  again, and the pod it ran in keeps the last state that says what it was
  lost with. The step ends by what is durably known, the outcome the ledger
  holds or an unresolved one (`runtime.ErrExactOutcomeUnresolved`), as it
  does when it finds the pod still running. The build is then one that
  nothing but lost executions ended, and its finish closes the execution and
  finishes it by the interruption.
- *It never started.* The pod is made, or replaced once the ended one has
  left the API, as before. An ended pod that does not leave in fifteen
  seconds ends the step by that pod's interruption, and nothing is made over
  it.
- *The ledger cannot be asked.* Unresolved, and nothing is touched; the
  finish asks again.

This holds for a pod that has ended and not been deleted, and for one that
has gone, as well as for the window above. The second mattered apart from
the refusal: a pod made on the node the execution was admitted on is never
scheduled when that node is cordoned, a started execution is not relocated,
and the step ended on the scheduling timeout, a reason of the build's own
again. The engine's rule is unchanged, and on purpose: a finish that closes
an execution as lost still finishes the build by that interruption only when
nothing else ended it. A build that errored for a reason of its own beside a
loss is errored, so the step has to end on what it knows and not on what
the runtime tripped over.

**A step run again over an execution whose outcome is recorded.** The web
retains an outcome and can restart before it finishes the build; and a
finish that found an outcome on the node retains it and leaves the plan to
be run again (above). Either way a step is run again over an execution
closed by an outcome, and normally it attaches to the node and takes that
outcome from the ledger. If the node has gone meanwhile, or is there and
cannot be asked, the step used to end by the loss of the node like a step
whose execution is open. No execution of the build was open, so the finish
asked nothing, the build was finished by the interruption and its Run was
admitted again over a command whose success or failure was on record. Now
the closure is read before the node's absence is taken for anything
(`runs.ExecutionStarter.replayFailure`, `db.RunExecutionClosure`), and a
closure wins:

- *The command failed.* The step ends by the recorded exit
  (`runtime.RecordedOutcomeError`), which is neither an interruption nor an
  unresolved outcome. A task is a failed task by it, with the exit it had,
  and the plan goes on as it does past any failed task; its Run is not
  interrupted. A get, put or check has no way to end failed without the
  node's answer, and errors for a reason of its own.
- *The command succeeded.* The exit can be replayed and nothing else can:
  what the step left on its node for the steps after it (a task's outputs, a
  resource's version and its volume) went with the node, and the web keeps
  no copy. The plan cannot go on from there, so the step still ends by the
  loss of the node, and its error says the outcome is recorded. That
  interruption says nothing of the build by itself. Before the build is
  finished by it the build's executions are asked
  (`engine.interruptionOverRecordedOutcome`, through the same closer): if
  one of them is closed as lost, now or by an earlier web, a command of the
  build was lost with a node and the build ends by the interruption, as
  before. If none is lost and none is open, every command the build started
  has an outcome and nothing was interrupted: the build is errored for a
  reason of its own, its log says why, and nobody admits a Run in its
  place. One still open, or one whose outcome its step has not taken,
  leaves the build started as any other finish does. A web with no closer
  to ask does not take the interruption either.
- *The execution was stopped or cancelled before it started.* An error of
  the step's own; its Run was cancelled, and an abort wins anyway.

This is the common case and the rare one told apart. Common: a build whose
first steps finished on a node that is then lost under a later step, with
the plan run again from the top. The later step's execution is lost, and the
Run is interrupted and re-admitted as before. Rare: the web restarted
between retaining the last outcome and finishing the build, and the node
went before the plan was run again. That build is no longer interrupted.

**The plan run again while the node is still there and cannot be asked.** A
node under notice of its preemption stops answering before its Node object
goes: the kubelet ends the pod and the daemon exits, and the cloud removes
the Node tens of seconds to minutes later. A finish that asks in that window
can find the pod not yet terminal, leaves the execution open, and the
tracker runs the plan again without any web restart. The step then asks the
node about the execution it admitted there and gets no answer. It asks
again, every second, until `runs.LostExecutionGrace` has passed
(`runs.askNode`): an upgrade restarts the web and every artifact daemon at
once, and a daemon that is restarting answers within it, so one refused
connection is not the loss of the node. A step whose context ends while it
waits ends by its context. Still no answer is an
unresolved outcome of the same execution, and the step ends on it
(`runtime.ErrExactOutcomeUnresolved`), so the build is still one that
nothing but lost executions ended and its finish asks again. It used to end
on the transport error, which read as a reason of the build's own: the
execution was closed as lost two minutes later, the build was errored like
any other, and its Run was not interrupted. The rule is narrow on purpose:

- only a step run again, over an execution the Run had already admitted. A
  step run for the first time whose node cannot be asked asks it again for
  the same grace, then errors as before.
  A task with a Run result meets its node earlier than any other step, when
  its capture is prepared (`runs.ExecutionStarter.PrepareTask`, before
  `PrepareContainer`), and the same holds there: with an execution the Run
  admitted, a closure as lost ends it by the closure's interruption before
  the capture is read or the node asked, a node that is gone ends it by the
  loss of the node, and a node that cannot be asked leaves its outcome
  unresolved. It used to end on the node plane's error there, which read
  as a reason of the build's own: the execution was closed as lost and the
  Run was errored with no interruption, so a compose Run was ejected and a
  land Run was given another at once. A capture whose node was chosen and
  whose execution the Run never admitted is a first preparation, and its
  error is its own;
- only what the node plane answered when asked for the node. The same
  not-found and the same refusal of an identity from the database, about a
  capture or an admission, are the build's own error;
- only a request that got no answer. A node that answers and refuses has
  answered, and that error is the build's own;
- not a step whose own context has ended: an abort is an abort and a
  `timeout:` a timeout;
- it closes nothing and decides nothing. Whether the execution is lost, and
  whether its pod is known dead, is still decided only by the finish
  (`runs.LostExecutions`), from the pod and the ledger. A pod that simply
  runs under a daemon that is restarting leaves the execution open, as
  before, and one whose outcome the node yields later is retained.

**The exit a taken pod's signal left is not recorded.** Every exact
execution runs on a pause pod the web execs into. A pod taken with its node
kills the command, and the exec stream carries the signal's exit (137, or
143) out before the kubelet's word reaches the API server. The web is what
records an outcome at the node's ledger, and it recorded that exit at once:
an ordinary step's exec gives the pod three seconds to say what happened
before such an exit is believed (ADR-0015), and an exact execution's did not,
on the ground that its outcome is the ledger's and never an interruption. But
the ledger holds what the web tells it. A daemon outlives the command on a
node that is shutting down, by milliseconds when it is idle and by up to its
evacuation window when it is not, and one that still answered acknowledged
the 137. The task was then a failed task, the build `failed`, the Run
terminal `failed` with no interruption, and nothing was admitted in its
place; a gate read it as a red verdict. On a three-node cluster on
2026-12-12 that was two preemptions of three.

So an exact execution's exec that ended on 137 or 143 waits the same three
seconds for its pod, and reads the pod once more after them, before anything
is recorded:

- a pod that is being deleted, is gone, or shows one of the signs ADR-0015
  reads (a status reason or a disruption condition that says it was taken) is
  a lost pod. The exit is not recorded. The ledger is asked, as for any pod
  lost under an exact execution, and with no outcome there the execution is
  unresolved and the finish closes it as above;
- a pod that shows none of them leaves the exit the command's own, recorded
  as before, three seconds later than it was;
- a pod that only ended (a terminal phase, its container terminated on 137
  or 143 for whatever reason the runtime gives) and shows none of those
  signs is the second case, not the first. Taken rests on a sign, never on
  the pod having ended: a container killed for memory ends its pod `Failed`
  on a healthy node, and the runtime does not always say `OOMKilled` (one
  such kill of seven read `Error` on 2026-12-12). The command failed by
  itself and its exit is recorded. Left unresolved it was closed as lost
  and its Run admitted again, to be killed for memory each time;
- an exec stream that ended with no exit waits for nothing: it was already
  asked of the ledger whatever the pod said.

Nothing is run again on any of these paths, and an outcome the ledger
already holds is returned as it is; the ledger refuses a second one.

What this does not close:

- **A pod that says nothing in time.** The evidence is the pod's alone, read
  for three seconds and once after. A kubelet that killed the command and
  could not tell the API server before its machine went leaves a pod that
  reads Running; if the node's daemon still answers after the three seconds
  the 137 is recorded and the Run is `failed`. The Node is not read for
  this. ADR-0018 has the web read a Node only once a pod is lost, and a
  notice can stand on a Node for as long as a maintenance event is
  announced, beside a command that fails on its own.
- **A recorded outcome is not taken back.** A web that restarts reads the
  acknowledged 137 as the outcome; nothing remembers what the pod said.
- **A recorded success on a node that is gone is not replayed as a
  success.** A build whose every command has a recorded outcome, run again
  after its node went, ends errored for a reason of its own and not
  succeeded: the plan cannot be walked to its end without what the steps
  left on the node. Its Run is errored, not interrupted. For a land Run
  whose push succeeded that is the ordinary failed land, which is given
  another land Run at once and reads the trunk as moved (the blind spot
  below). The window is a web restart between the last outcome being
  retained and the build being finished, with the node lost before the plan
  is run again.
- **A step never admitted whose inputs went with a node.** Where every
  earlier step's node is still there this cannot happen. Where a step run
  again ends by the loss of a node over a recorded success, and no execution
  of the build is lost because the next step had not been admitted yet, the
  build is errored for a reason of its own although a node's loss is what
  stopped it. Nothing is admitted in its Run's place by the interruption
  rule; a gate takes it as no verdict.
- **A recorded failure of a get, put or check on a node that is gone**
  errors the build instead of failing it. No interruption is recorded
  either way.
- **A managed input read whose node goes between the two asks.** A task's
  input reads are admitted at its node after `PrepareContainer` has asked
  that node (`PrepareInputs`). A node lost in the milliseconds between ends
  the step on the read admission's error, which is the build's own, and the
  execution is then closed as lost under an errored build.
- **An exit the command's own supervisor journaled.** An outcome read from
  the journal in the pod (the recovery path, and the finish's asking of the
  node) is believed whatever it is. A command that exits non-zero because it
  was itself told to stop, in a pod that outlives it, is a failed command.
  On the pause pod the kubelet's signal reaches the pause process and not
  the command, which dies with the container, so no such exit was seen.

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
  land Run at once. A person who finds the trunk already holds the candidate
  ejects the entry, as the pause says, and that eject is accepted: an entry
  is refused as landing only while a land Run of it is admitted
  (`db.ErrLandingEntryLanding`), and a held one has none. Until this was
  said in `Eject` the held intent, still `landing`, was refused with a 409
  and the only way on was to resume, which admits another land Run. The
  eject clears the pause, as it does for a gate with no verdict; where the
  pause also says a lost run may be alive, the person ejecting is the one
  who has to know its node is gone first, as for a resume. (That ordinary path has the same blind spot for a land
  Run that pushed and then errored some other way; this decision does not
  change it.)

  Since KOI-22 the land step closes that blind spot, for both paths: a
  trunk that already holds the candidate (compose's sha in its history, and
  the rebuild is deterministic) is the verdict `landed`, not `moved`. The
  pause on an interrupted land Run stands; resuming is now right whether or
  not the lost Run pushed.
- **Either, ended for another reason beside a lost run that may be alive,**
  pauses the queue too, whatever its status: nothing is composed in a
  compose Run's place, and a land Run is not given the land Run a failed land
  gets at once.
- **A land Run that succeeded did not thereby land.** Its verdict says
  whether it did, and a verdict of `failed` or `moved`, or one that cannot
  be read, is followed by more work: another land Run at once, or the entry
  composed again and its gates and land Run after that. A land Run that
  succeeded beside a lost run that may be alive (a `try` over the step that
  left it) and did not land therefore pauses the queue too, before any of
  those (`landing.Engine.settleLand`). A verdict of `landed` settles the
  entry as it always did: nothing is admitted in the Run's place. A compose
  Run or a gate Run that succeeded with the word is a succeeded Run: what
  follows it (the gates, the land Run) is the next stage of the entry, not a
  Run in its place, and is admitted as before.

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
  another reason.** A web built before this decision wrote nothing for
  such a build (its `builds.lost_run_may_be_alive` is the default, false),
  and nothing distinguishes it from any other build. Its Run is retried as
  before.
- **A call that does not wait.** A `run_pipeline` step without `wait`
  observes nothing, so what its child says of a lost run reaches no build.
  Nothing waits on that child and nothing is admitted in its place; the
  parent build's Run can be admitted again while it runs, as it could
  before.
- **A stopped child that has not ended after two minutes.** A job's build
  ended by an interruption is not rerun (above). A Run's build is finished
  all the same. One ended by an interruption records
  `stopped_child_run_not_seen_to_end`; one that ended any other way
  (succeeded behind a `try`, failed, aborted, errored for a reason of its
  own) has no record, and its row says `lost_run_may_be_alive` instead,
  written before it is finished. The Run reads either as it reads a lost
  run that may be alive: it says `lost_run_may_be_alive`, with
  `not_repeated` naming the job, so a waited `run_pipeline` step admits
  nothing in its place and a gate pauses its queue at once, without its
  no-verdict retry, whichever job's build ended the Run. Nothing is
  admitted until a person has seen the child end and resumed the queue.
  The row's word is the lost run's word, so for such a build `not_repeated`
  speaks of a lost run rather than of a stopped child; the web's log names
  the child. Not closed: if that child later ends saying a lost run of it
  may be alive, nobody hears. The same holds when the replayed plan does
  not reach the step again after a web restart.
- **Calls inside calls hold for the same two minutes at every level.** A
  child Run whose own build is holding its finish for a grandchild does not
  end inside its parent's two minutes, which started at about the same
  time. The parent then takes the child as not seen to end: a job's build
  ended by an interruption is not rerun, though the child would have ended
  seconds later, and any other build finishes without having heard what the
  child goes on to say. The holds are not staggered and a level does not
  tell the one above how long it will be: a child's finish can also be held
  by its pods' question and by its lost executions, each for minutes, so no
  fixed margin covers it. An `attempts:` is not affected, because the next
  attempt waits for the earlier child for as long as the attempt may run.
- **A child whose stop request never landed.** The durable record knows a
  stopped child by the request to stop it. A step whose request failed, or
  one cancelled before it could ask, leaves a running child nobody asked to
  stop, which reads like the child of a call that does not wait. The web
  that made the failed request still holds the child in memory and waits
  for it; a web after it does not, and a job's build is then rerun beside
  it.
- **A later attempt's Run can be left unwatched after a restart.** An
  earlier attempt that the port answers `Superseded` fails so that
  `attempts:` goes on to the later attempt, which re-attaches to its Run.
  `attempts:` does not always go on: it stops when the build's row already
  says a lost run may be alive, and when the pods of the attempt that just
  ended are not known dead or cannot be asked about. The later attempt's
  Run then runs on with no step following it while the build ends failed.
  Going on regardless was not chosen: the later attempt, once attached,
  may admit a Run in place of an interrupted one, which is what those two
  stops exist to prevent.
- **A cancelled Run does not wait for the child runs of its builds, and
  does not carry their word.** This is known, it is real, and it is not
  closed here. What happens, and where:
  - A Run's cancellation is worked through by the cancellation worker, not
    by the engine. For each build it sets the abort flag and finishes the
    build aborted in one transaction (`runCancellationCommit.perform` and
    `prepareBuild` in `atc/db/pipeline_run_cancel_finality.go`), as soon as
    the build's own exact executions are closed and its captures settled.
    It then publishes the Run aborted (`finalizeOutputRun`). It reads
    nothing of the build's calls: no file of the cancellation path names a
    child run, and core may not read the agentic context's tables (the
    boundary `architecture_test.go` states).
  - A build held only by a waited `run_pipeline` step has no open execution
    of its own, so it is finished at once. Its step learns of the abort
    from the flag that was written with the finish, and only then asks its
    child to stop. Whatever the engine goes on to hear from that child
    (`hearStoppedChildRuns`) it cannot write: its finish finds the build
    completed, and the Run's record was written at publication
    (`runInterruption` reads `builds.lost_run_may_be_alive` and each
    build's record then, once). So the reviewer's case, a cancellation
    that lands while the engine waits for a stopped child, is the narrow
    form of this; the wide form is that the child has not even been asked
    to stop when its parent Run is published.
  - An aborted Run is never an *interrupted* Run (an abort wins, above), so
    nothing is admitted in its place by the re-admission rule. That does
    not cover a gate's no-verdict retry: `settleGate` takes an aborted Run
    that carries no word as no verdict (`atc/landing/gates.go`, its default
    case) and gives the gate its one retry, whose build makes the call
    again and admits a child beside the one still stopping. A compose Run
    that was aborted ejects its entry, and a land Run that was aborted is
    given another at once (`failLand`). A waited `run_pipeline` step whose
    child Run was aborted fails and admits nothing.
  - What cancels a gate Run: a person, through the API; the queue, for a
    gate that ran past its `wait` (the retry is then given in the same
    transaction as the request to stop, whatever the Run says later: "An
    overdue gate Run", above); and the queue, for the other gates of an
    entry a red verdict ejected, which get no retry.
  - Why it is not closed by a check in the cancellation worker: the worker
    finishes the build before the step has asked the child to stop, so
    there is no stopped child to find in the port's record at that moment,
    and the record does not say which calls wait (a running child nobody
    asked to stop reads like the child of a call that does not wait,
    "A child whose stop request never landed", above). Closing it needs a
    cancellation that descends: a waited call recorded as waited, the
    cancellation of a Run asking the children of its builds' waited calls
    to stop, and the Run's publication held until they end or, past a
    bound, published saying a run of it may be alive. That is a change to
    the composition record and to cancellation finality across the two
    contexts, and a child whose node is lost never ends, so the bound and
    what a queue does at it are decisions of their own.
  - A Run's own exact executions are not affected: their lost closures are
    read at publication from the database, whoever finishes the build. The
    engine's probe for an open execution and its finish are separate
    statements, so the worker can also finish the build between them; the
    engine's finish then finds the build completed and writes nothing.
- **A web that dies before the word is written.** The write is retried
  until the web lets the build go; a web killed before any write lands
  leaves no word, and the next web learns it only if its run of the plan
  finds the same thing again.
- **Pods that could not be asked about for two minutes.** A Run's build is
  then finished without the word, however it ended. Where an interruption
  ended it, its Run is re-admitted without anyone having said whether a pod
  of an earlier run of that build is still running. This is the price of
  the word meaning an answer: a cluster whose API refuses the web's list
  for two minutes would otherwise pause every queue with a Run on it.
- **The word is never taken back.** `builds.lost_run_may_be_alive` is set
  once. A web that restarts and runs the build again takes it as said, even
  where the plan, run again, would have found the lost pod gone. A build
  ended by an interruption in that state is not rerun, and its Run is held:
  a person who knows the node is dead reruns it or resumes the queue.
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
- An exact execution whose command exits 137 or 143 with its pod untouched
  is finished three seconds later than before.
- An execution on a node that stays registered but never answers again is
  closed as lost after two minutes although its ledger still exists. Its
  outcome, if it had one, is refused when it turns up.
- A step whose node stays registered and does not answer, run for the first
  time or again, asks it again for `runs.LostExecutionGrace` before it ends.
  Such a node therefore costs up to that grace in the step before the
  finish's own grace.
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
- Migration 1789793175 adds `builds.lost_run_may_be_alive` (boolean, not
  null, default false). Nothing is rewritten and an older web ignores it. A
  build an older web finishes during the roll says nothing in it; where an
  interruption alone ended that build, its record is read as before
  (a record that does not say).
- **During the roll an older web can drop the word.** A Run's terminal
  publication is one web's write. An older web that publishes a Run writes
  no `pipeline_runs.interruption` at all, so a word a newer web wrote on
  one of that Run's builds is not carried to the Run: its gate, settled by
  either web, reads an errored Run and gives it the no-verdict retry. The
  builds' rows keep the word; nothing re-reads them after publication. This
  lasts as long as the two versions run side by side.
- Migration 1789793174 replaces the closure's classification check with a
  wider one and adds it `NOT VALID`: every existing row satisfied the
  narrower check in the same transaction, and reading them all under the
  `ALTER`'s exclusive lock would stall every Run for the length of a scan
  of `pipeline_run_execution_closures`. Migration 1789793176 validates the
  check in its own transaction, under a lock readers and writers pass.
- A build's `interruption` still means one thing, that an interruption and
  nothing else ended it. A Run's does not: a Run that ended for another
  reason beside a lost run that may be alive carries `interruption` with
  `ended_otherwise: true`, and a reader of a Run's `interruption` has to
  read that field. `builds.lost_run_may_be_alive` is not in the build's API
  JSON: for a build that ended some other way the word is read from its
  Run, or from the build's log.
- A Run's build that was run before (a web restarted under it) now has
  its pods listed once more when it ends succeeded, failed or errored on
  its own, and that finish waits up to two minutes for a pod that is
  ending, as the finish of a build ended by an interruption already did; up
  to two minutes more when the list keeps failing, which now holds for a
  Run's build ended by an interruption too.
- A job's build ended by an interruption whose pods could not be listed is
  still not rerun, and its log now says so in those words; it no longer
  carries `lost_run_may_be_alive`.
- A job's build ended by an interruption is no longer rerun when a child
  run its `run_pipeline` step asked to stop was not seen to end within two
  minutes. A person reruns it once the child has ended.
- A build whose waited `run_pipeline` step was cut short now holds its
  finish until the child it asked to stop has ended, for up to two minutes.
  An abort of such a build shows as aborting for that long.
- Under `attempts:`, an attempt of a waited `run_pipeline` step now waits
  for the previous attempt's child to end before it admits its own, inside
  its own `timeout:`. Before, the two could run side by side.
- A build aborted while its finish asks whether its exact executions are
  lost is finished aborted within about two seconds of the abort. Before,
  it could be finished errored, by the interruption, minutes later, and its
  Run admitted again.
- A queue now pauses on a compose, gate or land Run that failed, errored on
  its own or was aborted beside a lost run that may be alive. Before, the
  entry was ejected, retried or landed again at once.
- A build's API JSON gains `lost_run_may_be_alive` (always present),
  `repeat_off`, `earlier_pods_unanswered` and
  `stopped_child_run_not_seen_to_end` inside `interruption`; a Run's gains
  `interruption`; a landing gate's gains
  `interruptions`. No `fly` table and no page of the web UI shows them: an
  interrupted Run reads `errored` there, and a gate says what happened in
  its `last_error`.
- A re-admitted `run_pipeline` child leaves the interrupted Run in the
  template's history beside the one that replaced it; the build's log names
  both.
