# JetBridge runtime: relationships and invariants

Vocabulary: [`atc/worker/jetbridge/CONTEXT.md`](../../atc/worker/jetbridge/CONTEXT.md).

## Shape

```
Web node ──registers──▶ Synthetic worker (one per namespace)
Web node ──creates────▶ Step pod ──mounts──▶ Artifact daemon (one per node)
Step pod: [control init] [cleanup init] [fetch init] [managed-input init ×N] ──▶ step container + sidecars
```

- The **synthetic worker** is one record per namespace, named `k8s-<namespace>`,
  re-registered every fifteen seconds against a thirty-second TTL by writing
  to the store directly. It
  reports how many pods carry its label. Placement is Kubernetes's; the web
  expresses only affinity for the node holding a step's inputs.
- A **step pod** runs one step. Its init containers run in order: control
  init (only when a capture is selected), cleanup, fetch, then one
  managed-input init per tree input (a Hangar managed read under a read
  warrant). Sidecars share its network namespace.
- A task step with params has a **step params Secret**, `step-env-<handle>`,
  which its main container reads them from; the Secret exists before the pod
  (exec) or before the step Job is unsuspended (job), and is owned by that
  pod or Job ([ADR-0013](../adr/0013-a-task-steps-params-live-in-a-secret-of-its-own.md)).

## Container states

The store's container record moves `creating → created → destroying`, with
`failed` reachable from creating. Pod phase is a separate fact the runtime
maps onto that record: a running pod is reused, a terminal one replaced, a
looked-up one never recreated. Under the `granted` privilege mode a running
pod, or a running step Job, is reused only after it passes the privilege rule
again (re-admission, privilege only); one refused is deleted and its step
fails, except an exact execution's, which is left in place.

A looked-up container is what `fly intercept` is served from. On the exec
step runtime the web execs the intercept's command into the step's live pause
pod. On the job step runtime the web takes no intercept: the container's
runtime refuses it from the web's configuration alone, whichever runtime made
the pod (a web on `job` holds no exec transport), so the API answers
409 with the refusal before it opens a session, and a looked-up container's
`Run` returns the same refusal without reading the pod. The refusal names the
step namespace and the `concourse.ci/handle` label for `kubectl exec`.

## Pause pod and replacement

This is the `exec` step runtime, for every step under it. Under `job` no step
has a pause pod; an exact execution there is a step Job (below).

A pause pod is created first and the step's command is exec'd into it; the
supervisor makes the command survive a web restart. The command runs detached
in a session of its own, so the hangup of a dead web's exec session reaches
neither it nor anything it starts, and a new web re-execs the same supervisor
to take it over or read its recorded exit
([ADR-0006](../adr/0006-supervised-commands-leave-the-exec-session.md)). Under
exact execution
control the supervisor, and for a check, get or put the resource session,
keeps an exit journal the Run's node-acknowledged start names, so a lost web can be
recovered from and a Run can interrupt the command. The journal's start is
claimed atomically (an `O_EXCL` create), so of a delivery and a late second
one -- or a delivery and the closing of an undelivered start -- exactly one
owns it and the producer runs at most once. A start that no delivery claimed
is closed in the Pod as stopped by recovery or cancellation; nothing sends
the command again.

A finished step reserves nothing
([ADR-0014](../adr/0014-a-finished-step-reserves-nothing.md)). For a Run's
task without sidecars or a selected capture, the Wait that saw the node
acknowledge the outcome writes the exit status and
`concourse.ci/pause-finish-owed` in one patch and, only if that patch
succeeded, signals the pause shell, whose trap exits 0: the pod is Succeeded
and its requests stop counting. The pod object stays until the build ends.
The reaper of a web on `exec` signals a retained pod still running with the
owed mark; a web on `job` holds no exec transport, and such a pod left by a
runtime switch reserves its requests until its build ends. A
pod carrying both is answered from its exit status, by Attach and by Run,
whatever its phase, and never replaced. A capture-selected task's pod is deleted gracefully
instead; every other pause pod runs until its build ends.

Replacement of a dead pause pod happens at most once, and never when:

- the command has already started (the step, not the pod phase, decides);
- the pod is a finished Run task's, carrying its exit status;
- a capture's held step marker names the pod;
- the pod's own init container failed (kept for diagnosis);
- the one replacement was already spent, even by a failed attempt.

## Exact execution on a step Job

Under the `job` step runtime an exact execution is a step Job, like every
other step
([ADR-0018](../adr/0018-under-the-job-step-runtime-an-exact-execution-is-a-step-job.md)).
What the exec runtime does with the supervisor, the resource session and the
exit journal is done here with the step envelope, the launcher's record and
the pod's status, and nothing is exec'd:

```
Job created, unsuspended ─▶ pod admitted at the node ─▶ launcher asks for its envelope
   ─▶ START recorded at the node and retained in the Run ─▶ envelope served ─▶ command runs
   ─▶ main terminated + launcher record ─▶ OUTCOME recorded ─▶ answer read ─▶ result
```

- **The start gate is the envelope.** The launcher runs nothing without its
  step envelope. The web serves it to the Job's own pod only after the start,
  naming that pod and the process identity `job-v1:<Job UID>`, is recorded at
  the node and retained in the Run. A launcher that asks again is served the
  ledger's replay of the same start. Another pod, or a pod of an earlier Job
  of the same name, is refused and nothing is recorded for it.
- **The web is the only writer of the start and the outcome.** The pod
  records neither. The outcome is main's terminated status corroborated by
  the launcher's record in its termination message; a status with no record,
  or a record that disagrees, is an unresolved outcome.
- **A command told to stop is never a success.** The launcher's record names
  the signal it forwarded before it collected the exit (`stopped_by`). Such a
  command's exit 0 is recorded as 128 plus the signal; its own non-zero exit
  is kept.
- **A stop does not delete.** An aborted or timed-out step asks the node to
  stop the execution, cuts the pod's `activeDeadlineSeconds` to now, and
  records the outcome from the status the kubelet leaves. Run cancellation
  from another web does the same from the node's start, which names the Job.
- **The Job is the witness.** It is made with a plain create; a Job of the
  step's name that is already there is resumed, for this execution only, and
  never replaced. It is deleted only when the gate shut with no start in it
  and the node says never-started. A pod that died before any start is
  replaced once; a pod never bound to its pinned node is relocated.
- **A web restart asks the ledger.** Never-started: the gate serves as usual.
  Executing: the node's start must name this Job's pod and process, then the
  pod is followed. Closed: the outcome is reported, with a resource command's
  answer read from the answer directory, and nothing is followed. A finished
  Job whose pod is gone is answered from the node the Run bound it to.
- **An undelivered start** is a launcher that exited saying it never received
  its envelope: the start is closed as stopped (143 for a task, 130 for a
  resource command).
- **Capture and sidecars.** A capture-selected execution's pod carries the
  control init and ends by itself, which is what the seal waits for; nothing
  deletes it, the reaper included. Sidecars are native sidecars; the outcome
  is recorded when the command exits, without waiting for them.
- **A finished step reserves nothing** by construction: the pod is terminal.
  No pause-finish mark is written and none is acted on.

## Switching step runtime

A step belongs to the step runtime that started it. A web that finds, under a
step's name, a pause pod (the web runs `job`) or a step Job (the web runs
`exec`) makes nothing for the step and deletes nothing. A second pod of the
same handle would mount the same step host path, and its cleanup init
container would empty it under a command that may still be running; and the
other runtime's pod is the only witness of its command.

A step that had finished is reported from its durable result, where that
needs nothing from the other runtime's transport; any other step ends with an
error that names the runtime it belongs to (`runtime_switch.go`).

| The step | What is on record | The web |
|---|---|---|
| ordinary, finished | the exit status on its pod | reports it |
| ordinary, not finished | nothing | errors the step |
| exact, ledger closed (finish or stop) | the outcome | reports it; the Run retains it. A get or put the `exec` runtime finished successfully errors instead: its answer is read by exec |
| exact, a step Job whose command has ended | the launcher record on its pod | records the outcome from it, then reports it |
| exact, never started | nothing ran | errors the step; aborting the build closes the execution |
| exact, anything else, or no answer | nothing provable here | errors the step, outcome unresolved; the execution is open |

An open execution keeps its build unfinished and its Run running. It is
closed by the runtime that started it, or by aborting the build: the Run's
cancellation goes by the process identity the start names, not by the web's
runtime (`output_source.go`).

| The start is | Stop and outcome are | Aborting the build closes it |
|---|---|---|
| a step Job's (`job-v1:`) | Kubernetes API calls | on a web of either runtime |
| a pause pod's (`supervisor-v1:`, `resource-v1:`) | an exec into the pause pod | only on a web on `exec`, and only while the pause container lives: 24 hours from the pod's creation |

Only a web on `exec` holds an exec transport. A web on `job` constructs
none: it leaves a pause pod's execution unresolved and logs
`execution-needs-the-exec-step-runtime`, at most once per execution every ten
minutes, with the execution, its node and the remedy. Past the pause
container's 24 hours the journal cannot be read by anyone and the execution
cannot be closed; no closure is recorded that was not observed.

So a deployment drains its builds before it changes `kubernetes.stepRuntime`
(`deploy/chart/MIGRATING.md`). The other runtime's pod or Job is left to the
reaper, which collects it when its build is over.

## Interruption

A step whose pod is lost independently of its command ends with an
interruption: a typed error carrying the reason (`pod_deleted`, `evicted`,
`preempted`, `node_lost`), the pod, the node and whether the command had
started. The reason is read from structured pod state only: the pod's status
reason (`Evicted`; `Terminated`, `Shutdown`, `NodeShutdown` and `NodeLost`
for a node that shut down or went), its `DisruptionTarget` condition, its
deletion, and a preemption notice, which turns any of those into
`preempted`: the web reads the lost pod's Node once, and a Node that carries
its daemon's notice annotation or the cloud's termination taint is one that
was being taken (below). An exit of 143 or 137 beside one of those signs is the signal's,
not the command's, whatever phase the pod reports. With none of them the exit
stands.

- **Job step runtime.** The web follows the Job's pod. A pod that turns
  Failed with one of those signs, or that a watch sees deleted, is an
  interruption. The step Job has `backoffLimit: 0` and a pod failure policy
  that fails the Job on a disrupted pod, so Kubernetes makes no second pod. A
  web that restarted reads the same from the pod it finds, and from a Job its
  pod failure policy failed whose pod is gone (reported `evicted`: which
  disruption, and the node, went with the pod); it reports the interruption
  and does not replace the Job. One that finds no Job and a pod of the step
  still there (an interrupted wait deletes its Job on the way out, and the
  pod terminates for as long as its node takes) makes no Job beside it: the
  Job it created suspended is deleted again and the step ends with that
  pod's interruption. A pod of the step that is running with no deletion
  asked of it, met only by the step's handle (a pause pod from before the
  step runtime was changed, or a Job's pod whose Job is gone), cannot be
  followed: the web deletes it by its UID and then reports `pod_deleted`,
  naming no node. The same holds on the exec step runtime for a Job's pod.
  A Job is unsuspended, and a finished Job replaced, by its UID.
- **Exec step runtime.** Before the command starts, a pause pod a watch sees
  deleted is an interruption whose command had not started; one that died is
  replaced once, as below. While the command runs, a watch on the pause pod
  runs beside the exec: a pod that is deleted, being deleted or terminal
  is lost, and the step reports the interruption instead of waiting for the
  stream to die. A web that restarted runs no command in a pause pod that is
  being deleted and does not replace one an interruption ended with no exit
  recorded: both are interruptions. The exec is given three seconds to end on its own first,
  since a pod that is going closes its stream within moments and the stream
  still carries the command's last output and its exit; one that stays open
  is then ended. An exec that ended like a killed command (an
  exit of 143 or 137, or no exit status) gives the pod three seconds to say
  what happened before the exit is believed, because the stream carries the
  signal's exit out before the kubelet's status reaches the API server.
- **Exact execution.** Nothing runs the command again, and what the ledger
  holds is only what is proven. On a pause pod the exit journal goes with the
  pod: the pod's loss is not reported as an interruption, the ledger is
  asked, and the outcome stays unresolved. On a step Job the launcher's
  record can outlive the command. When it says the launcher forwarded the
  pod's termination signal and the pod shows what took it, the stopped exit
  is recorded, the execution is closed, and the step's error is the
  interruption, not a failure with exit 143; a web that resumes the Job
  while the pod is there says the same, and once the pod is gone the
  recorded exit is all that is left to report. With no record, or no pod, the
  outcome is unresolved and the error carries the interruption too. A
  command that ended by itself before its pod was taken keeps its result. A
  step that was itself being aborted reports its own stop.

An interrupted task, get, put or check is run again in place, on another
node, up to two times (ADR-0015). The build stays started and the step's log
says so once per repeat: which pod, which node, why, and `repeat n of 2`. The
engine decides it, around the step and inside each attempt of `attempts:`, so
a repeat spends no attempt; the runtime only does what the repeat needs:

- **The earlier run is known dead first.** The lost run's Job (job step
  runtime) and every pod that carries the step's handle label, whichever
  step runtime made it and whether or not a Job still owns it, are deleted by
  UID, without force.
  The repeat goes on only when the earlier pod is terminal or has left the
  API. Kubernetes decides both: the kubelet confirms the containers ended,
  or the pod garbage collector removes the pod of a node that no longer
  exists (within about 80 seconds of the Node object going), or an operator
  forces the pod. The web removes with no grace only a terminal pod, and
  does not take a missing Node object as proof of anything. A pod that is
  neither terminal nor gone after two minutes is never forced away: the
  repeat is not started and the step ends errored, saying the node may still
  be running the command. A Node object deleted by hand while its machine
  runs is the case this cannot see: the collector removes the pod and the
  repeat runs.
- **The repeat is told apart by its ID.** It has the same handle and the same
  Job and pod name. Its Job or pod is labelled
  `concourse.ci/interruption-repeat=<n>` and
  `concourse.ci/interruption-repeat-id=<id>`; the ID is unique to that run in
  that web process, and a repeat replaces any Job or pod without its ID. A
  step run inside another has its own repeats, not the outer step's. The
  number is what a restarted web counts on from: the interruption it reports
  for a Job or pod it found carries that Job's or pod's number.
- **A step with no repeat asks what earlier runs left before it makes
  anything.** A step whose container was found already made (a web before
  this one had it, or it is a check's) lists the pods that carry its handle
  once, where it is about to make a Job or a pause pod. A pod of an earlier
  run that is not terminal, or that an interruption ended with no exit
  recorded, ends the step with that pod's interruption, at once and with
  nothing made; the repeat that follows disposes of it as above. A first
  run's handle is new, so it lists nothing and its pod is unchanged.
- **A build that was run before is asked about its pods.** A step that the
  plan does not reach this time (a fail-fast `in_parallel` that stopped
  scheduling, a sequence that ended earlier, an attempt replayed) never
  comes to the look above. `BuildPods` answers for the whole build: it lists
  the step Jobs and step pods that carry `concourse.ci/build-id`, and names
  one that is not known dead, waiting up to `interruptedRunGrace` for what
  is ending. A pause pod with its exit recorded has ended; one without has
  not. The engine asks it before an automatic rerun, and, narrowed by handle
  to the containers of one attempt, before the next attempt of `attempts:`.
  A failed list is no answer and nothing is run on it.
- **The repeat writes a step directory of its own.** A first run's is
  `steps/<handle>`; a repeat's is `steps/<handle>.repeat-<id>`, named on its
  Job and pod by the annotation `concourse.ci/step-directory`. A run that
  may not be the first and is not a repeat is named the same way, with an ID
  the runtime makes: the Job or pod of a container found already made (but
  not a check's), and the replacement of a pause pod that died before its
  command. Its volumes,
  its fetched inputs, its answer and its recorded outputs are all under that
  name; the volume keys (`<handle>-output-<name>`) are unchanged and are
  filed, by the run that finished, at the directory it wrote. The lost run's
  directory is a key no step is told to resolve. It is deleted from a lost
  node that still answers and otherwise left to that node's sweeper, which
  spares a directory while a pod that names it is on the node. A web that
  restarts and finds a Job or pod to follow reads the directory from the
  annotation. The Reaper deletes a repeat's directory with the container's.
- **The repeat keeps off the lost nodes when another node can take it.** Its
  pod carries a required node affinity term, `metadata.name NotIn` each node
  that took an earlier run. A node can take it when it exists, is Ready and
  schedulable, carries the required step node label if one is configured and
  has a ready artifact daemon. When only a lost node can, the term is left
  out. When no node can, the repeat is not started. A repeat's pod that is
  never scheduled ends at the scheduling timeout as a repeat not started.
- **A repeat that was not started keeps the interruption.** The step's error
  is the interruption with the reason the repeat did not run.
- **A check repeats its command, not itself.** The check step runs its
  command again under the lock it holds and tells the scope the check ended
  once, when the step ends.
- **Its inputs come from where they still are.** The repeat's fetch init
  container resolves each input through the daemons as any step does. If one
  was only on the lost node the repeat is not repeated again: the step ends
  errored, says the input was lost with the node, and keeps the interruption
  as its cause. A resource step's answer is read from the node the repeat ran
  on.
- **An exact execution is refused.** A repeat of a container under execution
  control is an error before anything is deleted, on a pause pod and on a
  step Job alike. No step of a Run's build is repeated in place.

Not repeated: a step of a job that sets `repeat_on_node_loss: false`, a step
of a build being aborted or past its `timeout:`, and anything that is not an
interruption. A step that is not repeated, or whose two repeats are spent,
ends the build errored. The build's `error` event states it in one sentence
(naming the node of every run when the repeats were spent) and carries an
`interruption` object (`reason`, `pod`, `node`, `command_started`). Repeats
are counted by `concourse.steps.interruption_repeats` (`interruption.reason`,
`step.type`).

A build that nothing but an interruption ended keeps it
(`builds.interruption`), and a job's build is then rerun: a new build of the
same original with the same inputs, created in the transaction that
completes the lost one, at most twice for one original (ADR-0016). The rerun
is an ordinary pending rerun and is scheduled as one. Not rerun: a job that
sets `repeat_on_node_loss: false`, a build with no job, a Run's build, an
aborted build, a paused or archived pipeline or a paused or removed job, a
build that also errored for another reason, and a build with a step whose
lost run is not known dead. A step that an interruption ended and that is
not run again shows its last lost run dead before it ends, by the rule
above (the error of an interrupted run carries the way to ask,
`runtime.ConfirmLostRunDead`), and so can hold its build's end for up to two
minutes; an aborted build does not wait. Reruns are counted by
`concourse.builds.interruption_reruns` (`interruption.reason`).

### Preemption notice

A node says when it is being taken, on its Node object (ADR-0018). A notice
is a state: the node's artifact daemon holds the node withdrawn while any of
its sources gives notice and puts it back when the last one takes it back.
Its sources are about its own node only:

- its own stop: on SIGTERM it reads its Node, and a Node whose `Ready`
  condition says it is shutting down makes the stop a notice. A rollout of
  the DaemonSet, on a Node that is Ready, does not;
- a termination taint on its Node
  (`cloud.google.com/impending-node-termination`), read about every 15
  seconds with `get`;
- where a metadata server answers as Google's and serves the keys, Compute
  Engine's `instance/preempted` (final) and `instance/maintenance-event`
  (while it reads `TERMINATE_ON_HOST_MAINTENANCE`), each read by a held
  request. Off Compute Engine, and behind GKE's Workload Identity metadata
  server, which does not serve them, nothing is watched.

When a notice begins the daemon does two things in parallel:

- one patch to its Node removes the artifact-cache ready label, which every
  step pod requires, and writes `concourse-ci.org/preemption-notice` with the
  time;
- it evacuates its mirror: every output it was asked to mirror and has not is
  sent at once, for up to 30 seconds, to peers that are ready and whose own
  Node carries no notice. A key no peer could be chosen for stays
  outstanding. A daemon told to stop evacuates in any case.

When the notice is over the daemon puts the label back and clears the
annotation. One goroutine of the daemon writes the Node, one patch at a time,
always to what the Node should say now; it writes that again every five
minutes, with a notice and without one, and tries a patch that fails again
for as long as it fails. A daemon that starts labels its node only if no source gives
notice. If every node of a pool is under notice at once, no node carries the
label and new step pods stay Pending until a notice is taken back or a
machine is replaced.

The web reads the notice in two places and watches nothing. A step pod lost
on a node that carries notice (the annotation, not older than 15 minutes and
not dated ahead, or the taint) is `preempted`. A repeat is kept off every
node that carries notice, is declared out of service, or is not Ready under
an unreachable or not-ready taint, a lost node included when the repeat is
let back onto another lost node. No repeat starts on a notice: the earlier
run must be known dead, as above, and on a node that is shutting down the
kubelet ends the pod at the moment of the notice. A job with
`repeat_on_node_loss: false` gets the same reason and the same evacuation,
and nothing of it is run again.

Not detected: a node that stops answering while its pod still reads Running.
Nothing watches nodes. On the job step runtime the step waits until
Kubernetes deletes or fails the pod; on the exec step runtime the stream
breaks first and the step ends with the transport's error, unclassified.

## Artifact lifecycle

```
step output ──register──▶ artifact key ──mirror──▶ peers
                             │
                             ├── read refreshes age
                             ├── a pass that sees the step pod object refreshes age
                             └── sweeper deletes after TTL (steps only)
resource cache ──register──▶ content key alias ──probe──▶ local holder or peer
```

- The daemon's registry is the node's source of truth. Keys from scanning
  the host path are recoverable and not persisted; aliases the web registers
  are persisted.
- Registering, remapping or replacing a key over a held source is refused
  after asking the source ledger. An unreadable ledger refuses too.
- Mirroring fans out after local data settles, to a bounded number of
  peers. Zero disables it; a negative count means every peer.
- The sweeper deletes expired step directories and their resource-cache
  aliases. Persisted aliases survive daemon restarts subject to that expiry.
  A step pod still on the node, running or finished, keeps its directory: the
  sweep lists this node's step pods by handle label and restarts the TTL of
  each one present, terminal or not, and a pass that cannot list them deletes
  no step directory. A finished step's directory therefore keeps its build's
  protection until the reaper deletes the pod, and then ages by TTL.
- Cache discovery probes ready local holders; a read can fall back to a peer.
  A cache miss reruns the get. There is no resource-cache object store.

## Task cache identity

A task cache lives on the node and survives the pod only when the step
carries a complete identity: a job, or a template plus run job name plus
team. Exactly one of those; anything else is per-pod. Its node directory is
also keyed on the task cache's `task_caches` row, which the worker finds or
makes for each container, so clearing the task cache (deleting the row)
starts the next build empty on every node without reaching any.

## The step channel

Under the `job` step runtime a step Job's pod calls the web for itself, on
three routes: the step envelope, and a Run's credential and its
acknowledgement. The pod proves itself with its step token. The web proves
itself with a certificate
([ADR-0019](../adr/0019-the-step-channel-is-the-webs-own-tls-listener.md)):

```
session signing key ─▶ (HKDF) ─▶ step channel CA key, never stored
        │                              │
        │                              ├─▶ trust anchor: one certificate, the same bytes in every
        │                              │   web process, vouching for the step envelope URL's host
        │                              └─▶ signs each web process's own leaf (random key, 30 days,
        │                                  replaced at half life)
        ▼
step Job ─▶ launcher init env JB_STEP_CA ─▶ /jb/step-ca.pem (main: read-only)
                                              ├─▶ launcher --ca-file          (step envelope)
                                              └─▶ JETBRIDGE_STEP_CA_FILE      (Run credential pull)
```

- **The listener is the web's own.** `--kubernetes-step-channel-bind-port`
  (8444): TLS 1.3, HTTP/1.1, the three routes and nothing else, with its own
  timeouts. The web logs `step-channel-listening` with the address, the host
  and the anchor's SHA-256 when it is up. Under `exec` nothing listens.
- **The anchor is stamped only for an https step envelope URL**, which is
  what the chart renders: the listener's own Service. A step Job sent to a
  plain-HTTP URL carries none and its pod verifies nothing; the web still
  serves it the three routes on its own port.
- **A certificate the pod's anchor does not accept ends the step at once**,
  by name: the launcher does not wait out its ten minutes, and a producer's
  handoff fails within its timeout naming the certificate. It happens to a
  pod created before the session signing key, or the step envelope URL's
  host, changed, and that has not yet called the web. A step already running
  its command is unaffected.
- **A web with a session signing key it generated for itself** cannot be on
  an https step envelope URL: it refuses to start.

## Run credential delivery

A Run's credential is delivered to one result producer after its command has
started, bound to the Run's retained start: the node by UID, the node's
ledger holding the execution as executing under that start, the start's pod
by UID, its main container running and never restarted. The pod is held to
the session lifetime, as its `activeDeadlineSeconds`, before a byte moves,
and all of it is checked again afterwards; readiness is recorded only on the
second check. The credential is never in a Kubernetes object.

The Run's claim on the delivery is one-use, so the handoff first looks at
that binding without writing anything (the start is inspected, not replayed;
no pod is patched) and without having read the credential. A producer that
fails the look is refused with the claim unspent and the handoff can be made
again. The look grants nothing: the delivery makes every check itself.

A web delivers by its step runtime's transport and checks it against the
start's process identity. A web on `exec` execs the worker image's handoff
helper into the pause pod with the credential on its stdin. A web on `job`
holds no exec transport and a step Job's pod has no exec, so its producer
pulls
([ADR-0017](../adr/0017-a-step-jobs-producer-pulls-its-run-credential.md)).
The runtime names the URL and the step token file in an exact task's main
container; the producer polls the web with the pod's step token, the look and the delivery each wait
for the pod to be asking before anything is patched, the delivery offers the
credential to the pod's next poll, and answers the producer's acknowledgement
with the second check's verdict. The offer lives in the memory of the web that
took the owner's request, so with several web replicas each of the producer's
requests reaches it only with probability; a miss refuses or fails the
handoff, which says so, and never misdelivers. The route is the step
channel's (above). Where the step envelope URL is https, as the chart
renders it, the producer is given the trust anchor's file and tells its
token, and takes a credential, only to and from a web the anchor vouches
for. Where a web was started with a plain-HTTP URL, the credential and the
step token are readable on the pod network and nothing proves the web to
the producer, so an answer can be substituted there (ADR-0017 says what
that costs). A start the other step runtime made, met after a runtime
switch, is refused by name.

A session deadline and a stop are the same field. A stop still cuts a pod
that carries a session deadline, and a pod the deadline ended is Failed with
main's terminated status: the command's own exit, not an interruption.

## Exact execution

Executions whose outcome matters are recorded before they are believed:
admitted, started, outcome. The classification vocabulary belongs to
Hangar's execution control; the runtime applies it. An unresolved outcome
is not a failure and not terminal; a lost one is both. A stall of the
ledger or the Run's witness is unresolved, never the step's own timeout.

A Run retains the node's start acknowledgement, answered over mTLS, before
any outcome is recorded. When it could not -- its database was down, or
cancellation closed admission first -- Run cancellation reads the start
from the node that acknowledged it, retains it, and interrupts and closes
the execution from the Pod's journal.
Aborting a Run build is scoped to that build and never cancels its Run. An
aborted build that cannot finish over an open execution or an unsettled
capture records a build closure. The cancellation worker converges it
with Run cancellation's own operations, lease and node protocol, restricted
to that build's captures and executions: classify first, ask
for a source-preserving stop of an executing producer, discard or settle a
capture row only on the node's exact finish or stop evidence, and finish
the build aborted once its execution is closed. It never touches another
build, scheduler debt, candidates or terminal publication. The closure closes
with its last operation; until then the build stays unfinished, the Run keeps
running, and neither terminal publication may proceed. A node that cannot
answer leaves the closure open. Run cancellation accepted meanwhile takes
over without repeating what the closure completed.
