---
status: accepted
date: 2026-12-04
---

# A step lost with its node is repeated in place

A step whose pod is lost independently of its command (the pod was deleted,
evicted or preempted, or its node shut down or went) ends with an
interruption: a typed error with the reason, the pod, the node and whether the
command had started (`runtime.InterruptionError`). Until now that was all: the
build ended `errored` and said why. On a cluster of preemptible nodes that is
every build that was running when a node went, and someone triggers each of
them again by hand.

An earlier version did run such a step again, and commit `2e935dda26` removed
it. That code retried on the text of transport errors, in the runtime, and the
engine left the build `started` for a tracker to pick up; it could re-issue a
command whose first run was still alive, and nothing said which steps were
safe. The removal's stance was that a command that had started is never run
again, and the glossary's **Interruption** entry said so: an interruption says
what happened, never that the step is safe to run again.

## Decision

A step that ends with an interruption is run again, in place, on another node.
The build stays `started` and goes on with the result of the run that was not
interrupted.

- **What is repeated.** A task, a get, a put and a check, in a job's build, a
  one-off build and a resource check, whether or not the command had started.
- **What is never repeated in place.** A Run's exact execution: no step of a
  Run's build is wrapped, and the runtime refuses a repeat of a container
  under execution control. One lost with its node stays unresolved (ADR-0006)
  and the Run is what repeats. A step under a build that is being aborted or
  past its `timeout:`. A failure, and any error that is not an interruption.
- **The budget.** Two repeats for a step: three runs. The budget is the
  step's own. `attempts:` wraps the repeating step, so an interrupted run
  spends no attempt and is not a failed attempt; an attempt whose repeats are
  spent is one errored attempt, and the next attempt starts with two repeats
  again. A step that runs other steps inside itself (a task fetching its
  image) does not multiply the budget: the inner step's spent repeats end the
  outer one.
- **Another node.** The repeat's pod is required, by node affinity, to keep
  off every node that took an earlier run, when another node can take it. A
  node can take it when it exists, is Ready and schedulable, carries the
  required step node label if one is configured, and has a ready artifact
  daemon, and is not being terminated (ADR-0018): a node that carries a
  preemption notice or a taint of a node Kubernetes has lost is kept off as
  well. When only a lost node can (one node, back and ready) the repeat is
  let back onto it. When no node can, the repeat is not started and the step
  ends at once. Taints and capacity are not judged: a repeat's pod that is
  never scheduled waits out the scheduling timeout and ends the same way.
- **One command at a time.** The earlier run's Job (`job` step runtime) or
  pause pod (`exec` step runtime) is deleted, without force, and the repeat
  runs only once that run is known dead: its pod is terminal, or its pod has
  left the API. Both are Kubernetes' word, never the web's own judgement of
  the node. A pod leaves the API when its kubelet confirms the containers
  ended; when it was never bound to a node; when Kubernetes' pod garbage
  collector removes the pod of a node that no longer exists; or when an
  operator forces it. The web forces away only a terminal pod, which runs
  nothing. A missing Node object is not taken as proof: deleting the object
  stops no machine. A pod that is neither terminal nor gone after two minutes
  is left as it is and the step is not run again: it ends errored and says
  the node may still be running the command.
- **A pod marked for deletion is lost, whatever it still reports.** A step's
  pod that has a deletion timestamp and no exit recorded for its command
  ends the step with the interruption, on both step runtimes: nothing takes
  a deletion back. On a node that stopped answering no kubelet ends the pod,
  and it reads Running for as long as its Node object stands; a step that
  waited for the pod to end would wait with it. The interruption says the
  pod is being taken, not that its command ended, and the rule above decides
  what runs next. A command whose exit is already on the pod keeps it. An
  exact execution on the `job` step runtime is the exception: its pod is
  followed until it is terminal or gone.
- **A repeat that was not started keeps the cause.** In each of those cases,
  and when what the earlier run left cannot be removed, the step's error is
  still the interruption (`runtime.InterruptionOf`), with why the repeat did
  not run.
- **Whose Job it is.** The repeat has the same handle and the same Job and
  pod name as the run it replaces. Each run of a repeat has an ID of its
  own, carried on its Job or pod, and a repeat replaces any Job or pod that
  does not carry its ID, whatever repeat number that one has. A step that
  runs inside another (a task's image check) has repeats of its own and never
  the outer step's.
- **What an earlier run left is found by the step's handle.** Every pod of a
  step carries the step's handle as a label, on either step runtime, whether
  or not a Job still owns it. A repeat's setup disposes of every such pod,
  not only of the Job or pause pod under the step's name. A step that is
  about to make a Job or a pod with no repeat (a web that restarted runs the
  step from the top; a check reuses its container) asks the same list first.
  If a pod of an earlier run is there and is being deleted, or is terminal
  because an interruption took it and has no exit recorded, the step makes
  nothing and ends with that pod's interruption. It is then repeated like any
  interrupted step, by the rule above: the pod is deleted without force, the
  repeat waits until it is known dead and is refused when it is not. Nothing
  waits where the earlier run is found, so an aborted build and a step past
  its `timeout:` end at once.
- **A pod of an earlier run that is merely alive is followed, or deleted
  before it is said to be.** A step follows its earlier run by its own Job or
  pause pod name, and a live Job or pause pod under that name is followed as
  before. A pause pod whose read failed is not taken for one that is gone:
  only the API's "not found" makes a pod, and any other read error is the
  step's error, a transient one tried again. A pod that is running, with no
  deletion asked of it, and that the step meets only by its handle cannot be
  followed: it is a Job's pod met by the `exec` step runtime or a pause pod
  met by the `job` step runtime (the step runtime was changed under the
  build), or a Job's pod whose Job is gone and that the garbage collector
  has not reached. No wait of this web can read its outcome, and nothing is
  run beside it. The web deletes it, without force and by its UID, and only
  then reports `pod_deleted`, in words that say the web deleted it. That
  interruption names no node: the pod was not lost with its node, and the
  repeat is not kept off it. If the delete fails the step ends with that
  error and no interruption.
- **Before anything is run beside a build that was run before, its pods
  are asked about.** The look above is the only thing by which a step finds
  a pod a web before this one made, and a plan that is run again from the
  top does not bring every step to it. A sibling of a fail-fast
  `in_parallel` is cancelled while it fetches its image; with a limit, the
  `in_parallel` stops scheduling and never runs the step at all; a sequence
  ends at an earlier step; a hook is not due this time; an `across` stops; a
  `timeout:` expires above a step not yet started; an attempt of `attempts:`
  is replayed and ends before it reaches the step. In each the step says
  nothing, because it did nothing, and its pod from before is still there.
  Nothing inferred from what the steps did can cover every such path, so the
  web does not infer. Every step pod and step Job carries its build's id
  (`concourse.ci/build-id`) and its container's handle, on both step
  runtimes, and the engine notes, when it starts a build's plan, whether the
  build already has a container for a step: such a build was run before, by
  a web before this one or by this one on an earlier tracking. Of such a
  build the runtime is asked (`jetbridge.BuildPods`) whether any pod that
  carries the build's id is not known dead, at the two places where
  something is about to be run beside the build's pods: the automatic rerun
  of the build (ADR-0016), and the next attempt of `attempts:`.

  Known dead is the rule above: terminal, or gone from the API. A pod that
  is being deleted is not dead. A step Job that is unsuspended, unfinished
  and not being deleted counts with the pods, since its controller may still
  make one. The question waits up to two minutes for what it finds to end,
  so a sibling that was just cancelled, whose pod is ending, costs nothing.
  A list that fails (the API, or a Role that does not grant it) is no
  answer, and nothing is run on it: no rerun, no further attempt. That holds
  on the `exec` step runtime as well, which makes no step Job: a Job a web
  left under `job` before it was switched may have no pod yet, and a refused
  list of Jobs does not show there is none. It changes
  nothing else about how the build ends, and a build that is aborted while
  the question waits ends by its cancellation. A build with no container
  when its tracking began is asked nothing and lists nothing.

  On the `exec` step runtime a pause pod outlives its command until the
  build ends. One with the command's exit recorded on it is taken as ended;
  one without is counted as running its command, whether or not a command
  was ever exec'd into it, because the pod does not say. This is
  conservative, and its cost is below.
- **`attempts:` asks about the attempt's pods only.** The next attempt runs
  in containers of its own, so what it must not run beside is a pod of the
  attempt that just ended. A pod carries no plan, but it carries its
  container's handle, and the container's row says which plan it was made
  for. Every attempt is planned with ids of its own, and a plan made while
  the build runs (a step's image check and get, the steps an `across` makes)
  has the id of the plan it was made under, then a `/`. So the pods of an
  attempt are those whose handle belongs to a container of the build made
  for a plan inside the attempt, or for a plan whose id begins with one of
  those and a `/`. A sibling step that is still running beside the attempts,
  and a later attempt's own pod from before the restart, are not asked
  about. A pod whose handle has no container row is counted as the
  attempt's: the row is written before the pod is made, so such a pod is of
  nothing the build knows. An attempt that failed and whose pods are all
  known dead is followed by the next attempt, as before; a replayed attempt
  is not judged by its result.
- **A lost run is asked about by its number.** The error of a lost run
  carries the way to show that run dead, and it asks by the step's name and
  handle, where a repeat's Job and pod also stand. The step does not ask
  once a repeat's setup has disposed of the earlier runs (ADR-0016), and the
  runtime does not rely on that: a Job or pod that carries a repeat number
  greater than that of the run asked about is a later run's, nothing of it
  is deleted, and finding one is taken as proof the run asked about is dead,
  since a repeat makes nothing before its setup has disposed of every run
  before it. A check is not bound this way: the number on a pod it finds is
  that of a check before it.
- **The count survives a restart where the lost run's Job or pod does.** The
  repeat number is a label on the Job and pod of each repeat. The
  interruption a web reports for a Job or pod it found says that number, and
  the step counts its repeats on from it. A step whose count came from a pod
  says so when its repeats are spent: which repeat the lost pod was, and how
  many times this web saw the step's pod lost. It does not say this web ran
  the step three times. A check is never counted from a pod it finds: a
  check reuses its container, and a pod it meets there was made for a check
  before it.
- **A step directory of its own.** A first run writes `steps/<handle>` on
  its node, as before. Each repeat writes `steps/<handle>.repeat-<id>`, and
  its pod says so in the annotation `concourse.ci/step-directory`. So does
  every other run that may not be the step's first: a Job or pod made for a
  container that a web before this one already had, and the one replacement
  of a pause pod that died before its command started. A check is the
  exception: no later step reads a check's directory, and every check of a
  resource reuses the one container. Only a
  run that finished files its outputs, under the directory it wrote, so a
  later step is told to resolve the finished run's directory and no other.
  What an interrupted run left is under a name nothing asks for. It is
  deleted from a lost node that still answers, as disk hygiene; where that
  fails, the node's sweeper removes it.
- **A check.** A check runs its command again inside the step, holding the
  check lock and past the interval gate it passed once, and tells the
  resource's scope the check ended once, when the step ends. Run again from
  the top it would find a check that had just ended and run nothing.
- **An input lost with the node.** A repeat whose inputs cannot be fetched,
  because the only copy was on the lost node, is not repeated further. The
  step ends errored, says the input was lost with the node, and keeps the
  interruption as its typed cause.
- **Opting out.** A job that sets `repeat_on_node_loss: false` has no step of
  its builds repeated. The interrupted step ends errored with the
  interruption as its cause, as before this decision. The field is on the job
  because whether its steps stand a second run is a property of what the job
  does; it defaults to true. A build with no job always repeats.
- **What the build shows.** One line in the step's log for each repeat:
  `the step's pod <pod> was lost: node <node> was preempted; ...; running the
  step again on another node (repeat 1 of 2)`. A step whose repeats are spent
  ends errored with a line that names the node of every run, and its `error`
  event still carries the `interruption` object.

## Why a command that had started is repeated

The removed retry inferred a lost pod from an error's text and could not tell
a dead command from a slow one. An interruption is read from structured pod
state only. That state says the pod was being taken, not that its command has
ended: a pod being deleted on a node that stopped answering is an
interruption while the command may still run. So the repeat does not take the
interruption as the proof. It deletes the earlier pod without force and runs
only when the pod is terminal or has left the API; it never forces away a pod
that is not terminal, and when Kubernetes has not said the first command is
dead it does not run. The repeat is a second command, never a second copy of
a live one, to the extent Kubernetes knows.

The web does not judge the node itself. An earlier version took a missing
Node object as proof and forced the pod away. A Node object can be deleted
while its machine runs on, cut off from the API server, and its containers
with it. The web now waits for the pod to become terminal or leave the API.

The wait is two minutes because of the machine that is taken with no notice:
a spot VM killed before its kubelet wrote anything. Its pod stays Running in
the API until the cloud's controller deletes the Node object and the pod
garbage collector removes the pod. The collector runs every 20 seconds,
quarantines a node it finds missing for 40 seconds, and removes its pods on
the next pass: up to 80 seconds after the Node object went
(kube-controller-manager `podgc`: `gcCheckPeriod`, `quarantineTime`). A pod
deleted on a live node needs its 30-second termination grace. Two minutes
covers both with margin.

**The limit that remains.** The pod garbage collector removes the pods of a
node whose Node object is gone without asking the machine. If someone deletes
a Node object by hand while its machine still runs, the collector removes the
pod, the web sees the pod gone, and the repeat runs beside a command that may
still be alive. Nothing inside Kubernetes tells that case from a machine that
is gone. An operator who removes a Node object must have stopped the machine
first.

What the proof does not cover is what the first command did before it died. A
put may have pushed; a task may have deployed. The owner ruled that the
default is to repeat anyway: most steps are safe to run twice, a build errored
by a preemption is rerun by hand today with the same effect, and a job that
cannot stand it says `repeat_on_node_loss: false`. An exact execution is the
exception because its contract is that the command runs at most once and its
outcome is asked of the ledger, not inferred.

## Consequences

- This reverses part of `2e935dda26`: a step is run again after its pod is
  lost. It does not restore that commit's mechanism. Nothing retries on an
  error's text, the runtime never repeats by itself (`recreatePausePod` and
  the `job` step runtime's reattach still report an interruption and replace
  nothing), and the engine does not leave a build `started` for a tracker: the
  repeat happens inside the step, in the web process that is running it.
- The repeat count is held in memory by the running step, and a web that
  restarts mid-step reads it back from the lost run's Job or pod. Where that
  run left neither (its pod had already left the API when the web came
  back), the web cannot know a run was lost: the step runs as a first run,
  with two repeats, in a step directory of its own. A check is not counted
  from a pod it finds on either step runtime, by its name or by its handle:
  that pod's label is the number of the check it was made for.
- Asking about a build's pods costs a build that was run before two lists
  (its step Jobs and its step pods, by the build's label) when it ends by an
  interruption, and the same, with a read of its container rows, after each
  attempt of `attempts:` that is to be followed by another. A build that one
  web runs from start to end pays nothing. Where a pod is not known dead the
  question waits up to two minutes before it answers, and the rerun or the
  next attempt is then not made; a person can still rerun the build. On the
  `job` step runtime that is a pod that really may be running. On the `exec`
  step runtime it is also every pause pod of the build, or of the attempt,
  with no exit recorded: a step that failed before its command was exec'd
  (an image that could not be pulled), a step that was cancelled, a step past
  its timeout. So on `exec`, in a build a web picked up after a restart, an
  attempt that ended in one of those ways is the last, and a build lost
  beside such a pod is not rerun. A web that is draining does not wait for
  the answer: a build that ends by an interruption during the drain, while a
  pod of it is still ending, is finished without its rerun.
- The question trusts the `concourse.ci/build-id` label. A pod of the build
  without it is not found. Every step pod and Job of a build gets it where
  it is made; a check that no build runs has none and is never asked about.
- Deleting a running pod that cannot be followed stops a command that may
  have been healthy. That is what changing the step runtime under a running
  build costs: the step is repeated under the new runtime, or, for a job
  that says `repeat_on_node_loss: false`, ends with the interruption.
- The Job a step starts and the finished Job it replaces are named by UID
  in the patch that unsuspends and in the delete, so a Job made under the
  step's name in between is neither started nor deleted.
- An interrupted `Wait` on the `job` step runtime still deletes its Job on
  the way out. Keeping the Job as the record of the lost run was weighed and
  rejected: a Job left alive is one whose controller may answer a deleted pod
  with another, deleting it is how an aborted step's command is stopped, and
  a Job can go for other reasons (the Reaper, an operator), so the pods would
  have to be asked about in any case. The pods are asked about instead, and
  that covers the `exec` step runtime and a web switched from one step
  runtime to the other as well.
- A step whose container was found already made lists the step's pods by
  label once before it makes a Job or a pause pod. A first run does not: its
  handle is new, so no pod can carry it.
- A web switched between step runtimes with a step in flight finds that
  step's pod under the other runtime's name. It ends the step with an
  interruption (`pod_deleted`) and the repeat deletes that pod: the command
  running in it is stopped and run again.
- A node that stops answering without being removed leaves its pod neither
  terminal nor gone. Once Kubernetes has marked the pod for deletion (its
  toleration of the unreachable node ran out, five minutes by default) the
  step ends with the interruption, waits two minutes and ends errored. On
  clouds that remove a preempted node, the Node object goes and the pod
  garbage collector removes the pod within the wait.
- On the `job` step runtime a pod deleted on a live node ends its step when
  the deletion is asked, not when the kubelet has killed the command. What
  the command writes during its termination grace is not in the step's log,
  and a command that would have ended by itself inside the grace is
  repeated, after it has ended.
- A Node object deleted by hand while its machine still runs leads the pod
  garbage collector to remove the pod, and the repeat then runs beside a
  command that may still be alive (above).
- Each run has the step's own `timeout:`; three runs can take three times as
  long as one.
- A lost node that is unreachable when the repeat is set up keeps the lost
  run's partial step directory until the daemon's sweeper removes it. If the
  node comes back with its disk first, that directory is still there and
  nothing reads it: the repeat's outputs are under the repeat's directory,
  which the returned node fetches from a peer like any output it does not
  hold.
- The artifact daemon's sweeper learns a repeat's directory from the pod
  annotation. A daemon older than this change does not read it and may sweep
  the directory of a repeat that has run longer than the sweep TTL, so the
  daemons are upgraded with the web.
- A web that restarts mid-step runs the step with no repeat. If it finds a
  Job or pod to follow it takes that pod's step directory. If it finds none
  and makes one, that pod writes a directory of its own, so a partial
  `steps/<handle>` that a run before it left on another node is read by no
  later step.
- A terminal pause pod with no exit recorded that an interruption did not
  take (its pause process was killed for memory, or ran out its day) is
  still replaced without a repeat, as before; the replacement writes a
  directory of its own.
- A node that stops answering while its pod still reads Running is not an
  interruption until Kubernetes marks the pod for deletion or fails it
  (phase 1's limit), so nothing is repeated until then.
- Later phases of the same plan build on this. A build whose step could not
  be repeated or spent its repeats is rerun with the same inputs, under the
  same `repeat_on_node_loss` field (ADR-0016). Phase 4 recovers a Run at the
  Run level: an interrupted Run is re-admitted by its gate or by a waiting
  `run_pipeline`, and no exact execution is run again. Phase 5 uses the
  preemption notice to keep steps and repeats off a node that is going, to
  mirror outputs off it first and to name the loss a preemption; it starts
  no repeat sooner than the rule above allows (ADR-0018).
