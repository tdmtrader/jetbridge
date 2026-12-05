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
  daemon. When only a lost node can (one node, back and ready) the repeat is
  let back onto it. When no node can, the repeat is not started and the step
  ends at once. Taints and capacity are not judged: a repeat's pod that is
  never scheduled waits out the scheduling timeout and ends the same way.
- **One command at a time.** The earlier run's Job (`job` step runtime) or
  pause pod (`exec` step runtime) is deleted, without force, and the repeat
  runs only once that run is known dead: its pod is terminal; or its pod has
  left the API, which an unforced deletion does only when the kubelet
  confirms the containers ended; or its Node object no longer exists. Only a
  terminal pod or one whose node is gone is removed by force. A pod that has
  not ended after its termination grace and fifteen seconds, on a node that
  still exists, is left as it is and the step is not run again: it ends
  errored and says the node may still be running the command.
- **A repeat that was not started keeps the cause.** In each of those cases,
  and when what the earlier run left cannot be removed, the step's error is
  still the interruption (`runtime.InterruptionOf`), with why the repeat did
  not run.
- **Whose Job it is.** The repeat has the same handle, names and step
  directory as the run it replaces. Each run of a repeat has an ID of its
  own, carried on its Job or pod, and a repeat replaces any Job or pod that
  does not carry its ID, whatever repeat number that one has: a web that
  restarted counts from 1 again. A step that runs inside another (a task's
  image check) has repeats of its own and never the outer step's. The lost
  run's step directory is deleted from a lost node that still answers.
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
ended: a pause pod being deleted on a node that stopped answering is an
interruption while the command may still run. So the repeat does not take the
interruption as the proof. It deletes the earlier pod without force and runs
only when the pod is terminal, has left the API, or has no node left to run
on; it never forces away a pod whose node still exists, and when it cannot
show the first command dead it does not run. The repeat is a second command,
never a second copy of a live one.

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
- The repeat count is held in memory by the running step. A web that restarts
  mid-step resumes the step with a new budget.
- A node that stops answering without being removed leaves its pod neither
  terminal nor gone. The step waits out the grace and ends errored; nothing
  is repeated until the Node object is deleted. On clouds that remove a
  preempted node this is the short window before removal.
- Each run has the step's own `timeout:`; three runs can take three times as
  long as one.
- A lost node that is unreachable when the repeat is set up keeps the lost
  run's partial step directory until the daemon's sweeper removes it. If the
  node comes back with its disk first, its daemon serves that directory for
  the step's key ahead of a peer's copy.
- A node that stops answering while its pod still reads Running is not an
  interruption until Kubernetes deletes or fails the pod (phase 1's limit),
  so nothing is repeated until then.
- Later phases of the same plan build on this. Phase 3 reruns a build whose
  step could not be repeated or spent its repeats, with the same inputs, and
  reads the same `repeat_on_node_loss` field. Phase 4 recovers a Run at the
  Run level: an interrupted Run is re-admitted by its gate or by a waiting
  `run_pipeline`, and no exact execution is run again. Phase 5 uses the
  preemption notice to start the repeat before the node is gone and to mirror
  outputs off it first.
