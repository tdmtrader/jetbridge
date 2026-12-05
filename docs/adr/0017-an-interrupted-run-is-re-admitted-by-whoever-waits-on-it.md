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
  engine's `CommandMayBeAlive` or `EarlierRunNotAsked`). A job's build used
  to be told that only in its log line; a Run's build was told nothing. A
  Run with such a build says `lost_run_may_be_alive` and is never
  re-admitted. A gate holds on it at once: the queue pauses naming it,
  without the no-verdict retry, because that retry would be a Run beside
  the command too. A person who knows the node is dead resumes the queue.
  A `run_pipeline` step admits nothing and fails.
- **The opt-out is the one there already is.** `repeat_on_node_loss: false`
  on a job (ADR-0015, owner ruling 1) now also means, for a job of a
  template, that a Run interrupted in that job is not re-admitted: the
  build's record says `repeat_off`, read from the job's config when the
  build ends (an unreadable config counts as off), and the Run says so in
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
  nothing.
- **A Run nobody waits on** (admitted through the API or `fly`, or by a
  `run_pipeline` without `wait`) is not re-admitted. It carries its
  interruption for whoever reads it.

## What this does not reach: a started exact execution

A Run ends interrupted only when its build ends by an interruption, and for
the commonest loss it does not end at all. An exact execution whose pod is
lost after its command started is not reported as an interruption: its
outcome is unresolved (ADR-0006, the runtime model's "Exact execution"),
its build cannot finish while the execution has no closure
(`atc.ErrRunExecutionOpen`), and a closure is only ever an authoritative
finish, an authoritative stop or a never-started cancellation. Nothing
records one for an execution whose ledger went with its node, so that build
stays `started` and its Run `running`. A gate then sees a Run that overruns
its `wait`: no verdict, the cancellation it asks for stays pending, one
retry, pause.

Closing that needs a decision this one does not make: when the web may call
an exact execution **lost** (Hangar's terminal `lost` classification, which
no code records today) and close it, and what proves it. ADR-0015 refused a
missing Node object as proof that a command ended; the proof that a ledger
is gone cannot be weaker. Until that is ruled, re-admission covers a Run
whose build was able to end by an interruption, and a Run lost under a
started exact execution waits out its gate as before.

## Consequences

- Migration 1789793173 adds `pipeline_runs.interruption` (nullable jsonb)
  and `landing_gates.interruptions` (integer, default 0). Nothing is
  rewritten; an older web ignores both, so the web may roll. A gate Run
  that an older web settles during the roll is settled the old way.
- An interrupted gate Run that is re-admitted runs the gate's work again
  from the start, up to three times for one gate of one candidate, and the
  `wait` of each Run is its own. A queue's worst case for one gate grows
  from two Runs to four before it pauses (two re-admissions, then the
  no-verdict retry).
- A gate Run that left a lost run possibly alive now pauses the queue on
  the first such Run. Before, it was an errored Run and got a retry beside
  that command.
- A build's API JSON gains `lost_run_may_be_alive` and `repeat_off` inside
  `interruption`; a Run's gains `interruption`; a landing gate's gains
  `interruptions`. No `fly` table and no page of the web UI shows them: an
  interrupted Run reads `errored` there, and a gate says what happened in
  its `last_error`.
- A re-admitted `run_pipeline` child leaves the interrupted Run in the
  template's history beside the one that replaced it; the build's log names
  both.
