---
status: accepted
date: 2026-12-05
amends: ADR-0014 (the premise that a Run's steps always run on pause pods), ADR-0006 (scope: the exec step runtime)
---

# Under the job step runtime an exact execution is a step Job

`--kubernetes-step-runtime=job` runs a step as a suspended `batch/v1` Job
whose pod carries the command, so admission control sees every command and the
web execs into nothing. Until now that held for an ordinary build's steps
only. A Run's exact executions -- the landing queue's gates, review and
implement workloads -- stayed on a pause pod under either value, because the
exact contract was built on things only an exec gives: the supervisor and the
resource session the web execs, and the exit journal they keep inside the pod,
which names the start, fences a second delivery and outlives the web. So a
`job` deployment still needed `pods/exec`, still ran commands no admission
controller saw, and had two runtimes to reason about at once.

## Decision

Under the `job` step runtime every step the web runs is a step Job, a Run's
exact executions included. The `exec` step runtime is unchanged. The exact
contract -- admitted, started, outcome, each durable before it is believed;
the command runs at most once; an unprovable fate is unresolved, never
inferred -- is kept by four rules.

- **The start gate is the step envelope.** The launcher runs nothing without
  its envelope. The web serves it to the Job's own pod, identified by its
  pod-bound token, only after the start is recorded at the node and retained
  in the Run, naming that pod and the process identity `job-v1:<Job UID>`. A
  launcher that asks again is served the ledger's replay of that start, never
  a second one; another pod, or a pod of an earlier Job of the same name, is
  refused. This does what the exit journal's atomic claim does on a pause
  pod. Shut with no start in it, and with the node's never-started, the gate
  is the proof the command never ran, and the only ground on which the web
  deletes an exact execution's Job. A launcher that exits without its
  envelope says so in its record, and that closes an undelivered start as
  stopped.
- **The web is the only writer of the start and the outcome.** Nothing in the
  pod records either at the node. The outcome is the terminated status of the
  command's container, corroborated by the record the launcher leaves in its
  termination message; a status with no record, or a record that disagrees,
  is unresolved. The witness is therefore read from the API server, by the
  step's own Wait or by Run cancellation on another web, and needs no exec.
  The Job is that witness's holder: made with a plain create, resumed by a
  later web for the same execution and never replaced once a start may exist,
  stopped by cutting its pod's `activeDeadlineSeconds` and never by deleting
  it.
- **The stopped-by rule.** A stop on this runtime is the pod's termination
  signal, which the launcher forwards and the command may trap. Whether the
  stop or the command's own end came first is known only inside the pod, so
  the launcher's record says it (`stopped_by`: the signal it forwarded before
  it collected the exit). A command that was told to stop is never recorded
  as a success: its exit 0 is recorded as 128 plus the signal, its own
  non-zero exit is kept. The rule is fail-closed and applies to any
  termination signal, the web's own stop or a node's.

  When the signal was not the step's own stop -- the pod was taken by a node
  shutdown, an eviction, a preemption or a deletion, read from the pod's
  lifecycle state exactly as ADR-0015 reads it -- the outcome is still
  recorded, because it is proven, and the step's error is the interruption,
  because that is what happened: the build ends errored with the interruption
  as its cause, not failed with an exit of 143. The two do not compete. The
  ledger holds what the command did; the step says why. A command that ended
  by itself before its pod was taken (no `stopped_by`) keeps its result: an
  exact command runs at most once, so a finish that happened is not thrown
  away for an interruption nothing may repeat. A pod lost with no readable
  record leaves the outcome unresolved, and the error carries the
  interruption as well. An exact execution is still never repeated in place
  (ADR-0015); the runtime refuses it before it touches the Job.
- **The transition rule.** A step belongs to the step runtime that started
  it. A web that finds, under a step's name, a pause pod (it runs `job`) or a
  step Job (it runs `exec`) makes nothing for that step, execs into nothing,
  deletes nothing, and ends the step with an error naming the runtime it
  belongs to. For an exact execution the ledger is asked once: a closed
  outcome is retained in the Run and the build ends errored; a never-started
  execution stays admitted and unstarted, which aborting its build closes;
  anything else is an unresolved outcome that only a web on the runtime that
  started it can read. Operators drain builds before changing the value.

## Why the transition rule refuses

Before this, a web under one runtime that met a step the other had started
made a second pod beside the first: same handle, same step host path, whose
cleanup init container empties that path under a command that may still be
running, and a second chance for a command that may already have run.

The alternatives were each worse for an exact execution:

- **Delete the other runtime's pod and start over.** The pause pod's exit
  journal is the only witness of a command the exec runtime started. Deleted,
  the ledger says executing for ever and nothing can close it.
- **Delete it and record a stopped outcome.** That is an outcome by
  inference. A put may have completed.
- **Prove never-started, delete, then run it as a Job.** A terminating pod
  still mounts the step host path, and a web still on the old runtime during
  a rollout may be exec'ing into it.
- **Follow the other runtime's pod.** A `job` web is to hold no exec
  transport, and an `exec` web's Role cannot get, watch or patch a Job and has
  no envelope store to serve one.
- **Close the execution as lost.** The ledger has a lost classification and
  nothing in production writes it; using it here would be a new terminal
  state decided by a deployment change.

Refusing loses nothing that can still be proven, and the cost is stated: a
switch made without draining errors the steps that were mid-command, and a
Run whose exact execution is left open stays running until the execution is
closed, by the runtime that started it or by an abort that can reach its
witness.

Amended 2026-12-05: refusal is for a step whose result cannot be read. A
step that had finished under the other runtime is reported from its durable
result -- the exit status on an ordinary step's pod, the ledger's closed
outcome for an exact execution, and for a step Job whose command has ended,
the outcome its launcher record proves -- because reading it needs neither
the other runtime's pod process nor an exec. A get or put the `exec` runtime
finished successfully still errors on a `job` web: its answer is in the
pause pod's journal.

## Consequences

- Under `job` the web runs, follows, stops and recovers every step without
  the exec transport, and constructs none. Three things used to exec there,
  and each now stops on purpose, listed with its reason beside the code
  (`execSitesUnderJobRuntime`): `fly intercept` into a looked-up container
  is refused; a Run's credential is pulled
  ([ADR-0019](0019-a-step-jobs-producer-pulls-its-run-credential.md)); and
  reads and stops of a start whose process identity is the exec runtime's,
  which only a step left over from a runtime switch has, are left to a web
  on `exec`. A web on `job` therefore uses no `pods/exec`, and creates no
  pod, and the chart's Role under `job` grants neither. That Role change is
  made apart from the code and deployed after the image: a web from before
  this decision, on `job`, needs both grants (`deploy/chart/MIGRATING.md`).
- A finished exact step reserves nothing by construction, since its pod is
  terminal. ADR-0014's mechanism -- the exit status and owed mark in one
  patch, the signal to the pause shell, the reaper's retry -- is the `exec`
  runtime's only; a `job` web writes no owed mark for a step of its own, and
  its reaper, with no exec transport, ends no pause pod the `exec` runtime
  left owed its end: that pod reserves its requests until its build ends and
  the reaper deletes it.
- A capture-selected execution's pod ends by itself, which is what the seal
  waits for. Nothing deletes it to make it terminal, and the reaper's capture
  release leaves a Job-owned pod alone.
- Sidecars are native sidecars. The outcome is recorded when the command
  exits, without waiting for them; the kubelet killing one is not a failed
  init container.
- A stopped command that trapped the signal and exited 0 is recorded as
  stopped here, where the `exec` runtime's supervisor journals the
  command's own status. The two runtimes differ on purpose; the job rule is
  the stricter one.
- After a web restart the pod, while it exists, still says whether its
  command was stopped with it, and the resumed web reports the same
  interruption. The interruption is also noted on the Job when it is first
  established, so a web that resumes after the pod is gone reports it too.
  Where that note could not be written, the ledger's outcome is an exit and
  nothing more, and that exit is the step's result.
- The launcher's `stopped_by` is the proof a command was killed. A pod taken
  with its command is an interruption whatever the pod's phase and the
  command's exit: a handler that exits 0, or 3, after the signal is still a
  command that was being stopped.
- A deployment that switches runtime with a Run mid-execution has a Run that
  does not finish until the execution is closed: by switching back, or by
  aborting its build where the cancellation can reach a witness. A step
  Job's witness is the API, on either runtime. A pause pod's is an exec, so
  it needs a web on `exec`, and the pause container's 24 hours; a web on
  `job` holds no exec transport and says so in its log.
  `deploy/chart/MIGRATING.md` says to drain first.
- Upgrading a deployment that already runs `job` is a runtime switch for its
  Runs: their exact executions in flight are on pause pods, which the new web
  refuses. Runs are drained before that upgrade, or finished afterwards under
  `exec` on the new image.
- Exercised by unit and component tests against a fake API server and a real
  artifact daemon's ledger. Not yet exercised on a cluster with a Run.
