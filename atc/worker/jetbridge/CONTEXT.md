# JetBridge runtime

The Kubernetes execution plane that replaces Concourse's Garden and
BaggageClaim workers: the web node talks to the Kubernetes API directly and
every step becomes a pod. It includes the per-node artifact daemon that holds
step outputs and resource caches. Durable tree storage is not this
context; it is [Hangar](../../../hangar/CONTEXT.md).

## Language

### Execution

**JetBridge**:
The fork and its Kubernetes runtime. Used for the whole product and, when
qualified, for this plane.
_Avoid_: K8s runtime, K8s backend

**Synthetic worker**:
The one worker record per namespace that the web node registers and
heartbeats, standing in for every node of the cluster. Named after the
namespace, not the web node.
_Avoid_: K8s worker, K8s-backed worker

**Registrar**:
The component that writes and heartbeats the synthetic worker.

**Step pod**:
The pod that runs one step's container, its init containers and its
sidecars.
_Avoid_: task pod (a step pod may be running a check or a get)

**Step pod grant**:
An operator-set mapping from a build's authoritative owner (an exact
team/pipeline/job of a non-instanced pipeline, or a one-off build of team
`main`) to the step pod identity its pods run under. A step pod grant names a
ServiceAccount, declares `privileged=true`, or both; the step pod identity
carries that declaration, and the privilege gate reads it under the
`granted` privilege mode only (see **Privilege gate**).
A check is owned instead by the resource type whose image it runs, in its own
non-instanced pipeline (`<team>/<pipeline>/resource-type/<type>`, see **Check
eligibility**); such a grant declares `privileged=true` and nothing else.
Only web's configuration sets one; instanced pipelines, Runs and other teams'
builds match none, and nothing a pipeline or API caller supplies can select
one.
_Avoid_: grant (alone; that is the agentic context's MCP authorization),
service account mapping

**Trusted reader**:
An identity allowed to read a bootstrap inventory Secret, create a pod that
mounts one, or reach the node: the bootstrap inventory's consumers, web, the
cluster administrators the operator lists, and every identity a step pod grant
gives privilege or `pods create`. No pipeline can join it through a
ServiceAccount, a capability or a host namespace. Privilege is gated only
under the `granted` privilege mode (see **Privilege gate**); under `any`, the
default, a task that sets `privileged:`, or a step whose resource type does,
runs privileged without a step pod grant.

**Privilege gate**:
The rule that a step pod holds privilege only where the operator allowed it.
No step configuration can add a capability or join a host namespace: nothing
that builds a step pod sets one, and
`TestNoStepPodCodeSetsACapabilityOrAHostNamespace` keeps it so, and the step
pod admission refuses such a pod in every privilege mode and under every
grant, naming what it found: a host namespace or a capability is a different
power from `privileged`, and no grant admits one. A step pod's security
context follows the task's `privileged:` or, for a get, put or check, its
resource type's `privileged:`, and whether that is admitted is the privilege
mode's. Under the `granted` privilege mode the step pod admission refuses, at
creation, a pod with a privileged container or init container unless its step
pod identity's grant declares `privileged=true`; the refusal names the owner
and the grant it lacks, and no Pod or Job is made. A build that can hold no
grant (an instanced pipeline's job, another team's one-off, a Run, a build
not found) is refused the same way, and a failed build lookup refuses any
step. The pod's identity is resolved once, and each step runtime admits the
pod it submits exactly once: the exec runtime's pod, or the finished step
Job template. A privileged check is admitted in that mode only through
**Check eligibility**. Sidecars are never privileged.
A step that comes back to a step pod or step Job that already exists -- a live
pause pod reused, a step a restarted web reattaches to, a running step Job
resumed -- has it pass the privilege rule again, under the identity and the
mode the web resolves now (**Re-admission**).

**Re-admission**:
The privilege gate applied again to a step pod or step Job a step comes back
to rather than creates, under the `granted` privilege mode: a privileged
container in a pod made under `any`, or under a step pod grant since removed,
is refused as it would be at creation. It judges privilege only: the
capability, host-namespace and host-path rules judged the composed pod at
creation, and what a mutating webhook added to the stored one, or a host path
moved across a restart, deletes nothing. A refused pod is never handed back
and never replaced by a fresh one, since its command may have begun: it is
deleted (a step Job by its UID) and the step fails naming the grant it lacks.
A step Job the step comes back to gets its step envelope only once it has
passed, so a pod waiting for one starts nothing before re-admission decides; a
new step Job gets it before it is unsuspended. A Run-owned exact execution
is refused the same way but neither deleted nor replaced; a resumed exact
step Job gets no step envelope, so its launcher gives up without running the
command unless a later web admits it. A step that finished keeps its result
with no admission: nothing runs. Under `any` nothing is re-admitted or looked
up. `fly intercept` is not a step and is not re-admitted: on the `exec` step
runtime it execs into a live pod as it stands, and on `job` it is refused
whatever the pod (see **Step runtime**).
_Avoid_: re-check (of a step pod's privilege)

**Check eligibility**:
How a check's pod can hold a step pod grant under the `granted` privilege mode.
A check build is not a job's (a resource's check runs in memory with no builds
row; a resource type's check and a manual check have one), so its pods are
owned by the resource type whose image they run, in the checked pipeline:
exactly one owner, `<team>/<pipeline>/resource-type/<type>`. The type is the
one the step's plan runs, which the engine sets on the container spec: a check
of resource R runs R's type; the check of resource type T, and the fetch of
T's image, run T's type, so a type built on a privileged type needs the grant
of the privileged one; a task's `image_resource` check runs the image
resource's type. A check container in a job build is owned the same way, so a
privileged custom-type task image needs the job's grant for its get and the
resource-type grant for its check. The
type must be a lowercase identifier for a grant to name it. Only a privileged
grant of that owner admits the pod privileged; the pod keeps the default step
pod identity and is annotated `concourse.dev/step-pod-grant=<grant>`.
Ungrantable, with a refusal saying why: a check in a one-off, Run or
instanced pipeline's build, an instanced or Run pipeline's check, a pod with
no pipeline or no type, and a base type. Only a privileged pod is resolved
this way: an unprivileged check, and any check under `any`, costs no lookup.

**Privilege mode**:
The operator's choice of what the privilege gate enforces, one value per web
(`--kubernetes-step-privilege`, `kubernetes.stepPrivilege`): `any`, the
default, admits privilege as the task or resource type asks, whatever step pod
grants declare, so a deployment that already set `privileged=true` on a grant
sees no change on upgrade; `granted` admits it only under a step pod grant
that declares `privileged=true`. The mode is set explicitly, never inferred
from a grant; unset is `any`, as an unset step runtime is `exec`, and an
unknown mode stops the web at startup (a worker handed one enforces it as
`granted`). `granted` with no privileged grant is legal: nothing runs
privileged.
_Avoid_: privilege flag, strict mode

**Default step pod identity**:
What a step pod outside every step pod grant runs as: the configured
ServiceAccount, with no Kubernetes permissions and no API token mounted. A
privilege-only grant (one that names no ServiceAccount) keeps this account and
its token-less state; only a grant's own ServiceAccount carries a token.

**Step runtime**:
The operator's choice of how a step's command reaches its pod:
`exec`, a pause pod the web execs into, or `job`, a step Job whose pod runs
the command from its own spec under the launcher. One value per web
(`--kubernetes-step-runtime`), for every step it runs, a Run's exact
executions included: under `job` an exact execution is a step Job
([ADR-0018](../../../docs/adr/0018-under-the-job-step-runtime-an-exact-execution-is-a-step-job.md)).
A step belongs to the step runtime that started it (see **Runtime switch**).
Only a web on `exec` holds an exec transport; a web on `job` constructs
none, creates no pod, and its Role grants neither `pods/exec` nor `pods`
`create`.
`fly intercept` is the `exec` step runtime's: a web on `job` refuses it for
every container, before a session starts and whichever runtime made the pod,
and the operator debugs with `kubectl exec` under their own Kubernetes
permissions.
_Avoid_: exec mode, job mode (as nouns), runtime flag

**Runtime switch**:
A deployment changing its step runtime while steps are in flight. A step
that has a pause pod (under a `job` web) or a step Job (under an `exec` web)
made by the other step runtime is not this web's: it makes nothing for it
and deletes nothing. A step that had finished there is reported from its
durable result (the exit status on its pod, or the ledger's closed outcome,
which a step Job's ended command gets from its launcher record); any other
step ends with an error naming the step runtime it belongs to. An exact
execution left open keeps its Run running until it is closed: by the step
runtime that started it, or by aborting its build, which closes a step Job's
execution on either runtime and a pause pod's only on a web on `exec`,
which alone holds an exec transport, within the 24 hours its pause container
lives. One with no start recorded is closed by aborting its build on either.
So builds are drained before the switch.
_Avoid_: runtime migration, mixed mode

**Step Job**:
Under the `job` step runtime, the suspended `batch/v1` Job that is one step
execution: its pod template carries the command, so admission control sees
it; unsuspending it starts the step; its pod's terminated status is the
exit. Its controller never retries (`backoffLimit: 0`, a disrupted pod fails
the Job), the web deletes it on every path on which the command's exit was
not read, and a step pod it owns is only ever deleted through it.
An exact execution's step Job is the witness of its command and is treated
as one: made with a plain create, resumed by a later web and never replaced
once a start may exist, stopped by cutting its pod's deadline and never by
deleting it, and kept on every path on which a start exists and no outcome
is recorded. It is deleted only on the proof its command never ran: the
**Start gate** shut with no start in it and the ledger's never-started.
_Avoid_: task Job, step pod job

**Start gate**:
Under the `job` step runtime, what stands between an exact execution's step
Job and its command: the step envelope. The launcher runs nothing without
it, and the web serves it to one pod only after the start naming that pod and
the process identity `job-v1:<Job UID>` is recorded at the node and retained
in the Run; a launcher's retry is served the ledger's replay of that same
start, never a second one. The web is the only writer of the execution's
start and outcome in the ledger: the pod records neither. Shut with no start in
it, the gate is the proof the command never ran.
_Avoid_: envelope lock, start latch

**Launcher**:
The static binary a step Job's pod runs as its main container's entrypoint:
it fetches the step envelope, runs the command in its own process group,
forwards the pod's termination signal to that group, writes a resource
command's answer to the answer directory and exits with the command's code.
Its record in the container's termination message says whether it forwarded
that signal before the command exited (`stopped_by`): an exact execution's
command that was told to stop is never recorded as a success, whatever it
exited with, and one stopped because its pod was taken is recorded and
reported as an **Interruption**.
The launcher init is the same binary, run from the jetbridge image with no
shell: it copies itself into an emptyDir main mounts read-only, writes the
**Step channel trust anchor** beside it when the step was given one, and
opens a resource step's answer directory. Given a trust anchor, the launcher
accepts only a web that anchor vouches for; a certificate it does not accept
ends the step at once, by name, and it follows no redirect.
_Avoid_: entrypoint, emissary, wrapper, supervisor (that is the exec
runtime's in-pod script)

**Step envelope**:
What a step Job's launcher fetches from the web before it runs the command:
the bytes the command reads on stdin, a resource command's request with its
interpolated source and params. It lives in the web's memory and the pod's,
never in a Kubernetes object; the pod presents a projected ServiceAccount
token bound to itself, with an audience the API server does not accept, and
the web verifies it with a TokenReview and hands each envelope to one pod.
A task's params are not in it: they are in its step params Secret. A Run's
credential is not in it either: its producer pulls that after it has started.
It is fetched over the **Step channel**.
_Avoid_: credential bundle, stdin secret

**Step token**:
The projected ServiceAccount token a step Job's pod proves itself to the web
with: bound to that pod, good for ten minutes and rotated by the kubelet,
with an audience (`jetbridge-step`) the API server does not accept,
so it opens nothing but the step channel. The web verifies it with a
TokenReview, then reads the pod it names and matches it by UID. It proves the
pod to the web, never the web to the pod: that is the **Step channel trust
anchor**'s.
_Avoid_: envelope token, pod token, service account token (the pod's
ordinary one is another token)

**Step channel**:
The routes a step Job's pod calls on the web for itself, and how it reaches
them: the step envelope, and a Run's credential and its acknowledgement
(`/runtime/v1/step-envelope`, `/runtime/v1/run-credential`,
`/runtime/v1/run-credential/ready`). The pod is sent to the step envelope
URL (`--kubernetes-step-envelope-url`); the Run credential URL is derived
from it. Under the `job` step runtime the web serves the three on a TLS
listener of its own (`--kubernetes-step-channel-bind-port`, 8444; TLS 1.3,
those routes only), which a pod sent to an https step envelope URL reaches
and verifies against its trust anchor; the chart sends every step pod there,
at the listener's own Service. A pod sent to a plain-HTTP URL verifies
nothing and is served the same routes on the web's own port, which a web
started with such a URL still does
([ADR-0019](../../../docs/adr/0019-the-step-channel-is-the-webs-own-tls-listener.md)).
Under `exec` there is no step channel.
_Avoid_: envelope channel, step API, launcher endpoint

**Step channel trust anchor**:
The CA certificate a step pod verifies the web against: derived by the web
from its session signing key, the same bytes in every replica and after
every restart, and vouching for one name only, the step envelope URL's host.
The web stamps it into a step Job sent to an https step envelope URL, as the
launcher init's `JB_STEP_CA`; the init writes it to `/jb/step-ca.pem`, which
the launcher (`--ca-file`) and an exact task's worker
(`JETBRIDGE_STEP_CA_FILE`) read. It is in no Kubernetes object of its own
and cannot change under a pod. A pod holds the anchor of the key its web had
when it was created, so the session signing key is rotated only after a
drain. The web logs its SHA-256 at startup (`step-channel-listening`).
_Avoid_: step CA bundle, web CA, envelope CA, root certificate

**Run credential pull**:
How a Run's credential reaches its result producer in a step Job's pod, which
nothing can exec into: the producer's command asks the web for it, presenting
the pod's step token, and the web's delivery, bound to the Run's retained
start, answers that pod once it has held the pod to the session lifetime. The
producer acknowledges having staged it and proceeds only on the web's answer
that the pod was still the start's pod afterwards. The two meet in one web's
memory, never in a Kubernetes object or a database. It is the `job` step
runtime's only transport: the runtime names the URL and the step token file
in an exact task's container, and the step channel trust anchor's file when
the URL is https, so the producer tells its token and takes a credential
only from a web that anchor vouches for. A pause pod is handed its credential by exec,
by a web on `exec`; a start the other step runtime made is refused by name
([ADR-0017](../../../docs/adr/0017-a-step-jobs-producer-pulls-its-run-credential.md)).
_Avoid_: credential envelope, credential fetch, pull handoff

**Step params Secret**:
The Secret, `step-env-<handle>`, that holds a task step's params under keys
of the runtime's (`p0`, `p1`, ...), which its main container reads through a
`secretKeyRef` each, so no param is a literal in the Pod or the step Job. It
is immutable and replaced on each creation, owned by the pause pod (exec) or
the step Job (job), and deleted by the reaper with its container when a web
left it unowned, never while its handle has a step Job. Only a task with params has one; the step's own env stays
literal, and a check, get or put has none (ADR-0013). It hides params from
readers of pods, not from readers of Secrets in the shared step namespace.
_Avoid_: env secret, credential secret, secret env

**Answer directory**:
Under the `job` step runtime, the directory on the node's artifact host
path, `steps/<handle>/answer`, where the launcher writes a check, get or
put's stdout, and the web reads it back through the artifact daemon. The
container log is the command's stderr. The web reads it whole, only for a
command that exited 0, and for an exact execution only after its outcome is
recorded; an answer it still cannot read after asking again for a short while
errors the step and leaves the outcome as recorded.
_Avoid_: result file, stdout file

**Pause pod**:
The `exec` step runtime's step pod, for every step under that runtime and for
none under `job`: started with a trap-and-sleep command so
the web can exec the real command into it, and `fly intercept` can exec a
shell later (only while the web is on `exec`: a web switched to `job` refuses
an intercept into a pause pod it finds). A capture-selected
task's pause pod is deleted gracefully once the node acknowledges its outcome,
so the capture's seal sees it terminate; its result is then recovered from the
node's ledger. Any other task of a Run, without sidecars, has its pause
container ended (SIGTERM to the pause shell, whose trap exits 0) once its
outcome is acknowledged and its exit status is on the pod, so a finished step
reserves nothing; the pod object stays until the build ends, and the reaper
retries an end a dead web owed
([ADR-0014](../../../docs/adr/0014-a-finished-step-reserves-nothing.md)).
An ordinary build's pause pod keeps running until its build ends. A `job`
web makes no pause pod and marks none finished; one it finds under a step's
name is the other step runtime's (**Runtime switch**), and with no exec
transport its reaper ends none that runtime left owed its end: that pod
reserves its requests until its build ends.

**Pause-pod replacement**:
Replacing a pause pod at most once if it dies before the step's command
started. Never after the command has begun, never when a capture holds the
source, never when the pod's own init container failed. A failed
replacement still spends the one attempt. An exact execution's start names
the replacement, not the Pod admission saw, and a replacement on a node other
than the admitted one is refused before the start. Under `job` an exact
execution's step Job whose pod died before any start is replaced by the same
rules, once, and only on the ledger's never-started.

**Relocation**:
Moving an exact execution to another node when its pause pod, or its step
Job's pod, was never bound to the node it was admitted on: Unschedulable past a short grace, nothing
exec'd. The pod is deleted with a precondition on the unbound observation --
the proof it never ran -- and the Run's admission, with a capturing
execution's pending capture row, is re-pointed at a node chosen without the
ones already tried; the identity is kept. A start or closure retained under
the identity forbids it, in the database as well as here. A refused move puts
the pod back and spends the step's relocations. The old node keeps a
never-started execution record that nothing starts, because every start is
checked against the admission's node.
_Avoid_: rescheduling, pod migration (a pod is never moved; it is replaced)

**Interruption**:
The loss of a step's pod independently of the command it was running. Four
reasons: `pod_deleted`, `evicted`, `preempted` (the scheduler preempted the
pod, or the pod's node carries a **Preemption notice**) and `node_lost` (the
node shut down or went, taking the pod). The runtime reports it as the step's typed
error, with the reason, the pod, the node and whether the command had
started. It is never the command's own exit: a 143 or 137 left by the signal
that killed the command, beside a sign the pod was being taken, is the
interruption's. An interrupted step is given a **Repeat**; one that is not, or
whose repeats are spent, ends its build errored, and the build's error event
and the build itself record the interruption. A job's build ended by nothing
else is then given an automatic rerun (ADR-0016; **Automatic rerun** in the
ATC glossary). An exact execution is never repeated, and its
ledger keeps the truth of its command: on a pause pod the exit journal went
with the pod and the outcome is unresolved; on a step Job whose launcher
recorded that it forwarded the pod's termination signal, the stopped exit is
recorded, the execution is closed, and the step's error is still the
interruption; with no such record the outcome is unresolved and the error
carries the interruption as well. A command that had ended by itself before
its pod was taken keeps its own result. Not an abort, whose log line reads "interrupted", and not a
Run interrupting an exact execution's command.
_Avoid_: retryable error (an interruption says what happened; whether the step
is run again is the job's `repeat_on_node_loss`, not a property of the error)

**Preemption notice**:
Word on a Node object that its machine is being taken (ADR-0018): the
annotation `concourse-ci.org/preemption-notice`, written by the node's
artifact daemon with a time, or a termination taint. It is a state, held
only while a source gives it. The daemon's sources are its own stop while
its Node says it is shutting down, a termination taint on its Node, and,
where one answers, the Compute Engine metadata server. While it holds, the
daemon keeps its node's ready label off, so no step pod is placed there; when
it begins the daemon runs an **Evacuation**; when it is over the daemon puts
the label back. The web reads the notice when a step pod is lost on the node,
which makes the interruption `preempted`, and when it places a repeat, which
is kept off the node. The web watches no node and starts no repeat on a
notice: a repeat still waits for the earlier run to be known dead.
_Avoid_: preemption watcher (the removed daemon feature and its chart
values), drain (nothing is evicted)

**Repeat**:
A second or third run of a step, in place, after an **Interruption** took the
pod of the run before it (ADR-0015). A task, get, put or check is repeated,
whether or not its command had started, at most twice; the build stays
started. The repeat runs only once the earlier run is known dead: its pod is
terminal or gone from the API, which Kubernetes decides and the web never
does (a missing Node object is not proof). A pod that may still be running
is never forced away and the step is then not repeated. A step that is not
repeated shows its last lost run dead the same way before it ends, so that
no automatic rerun starts beside it. What an earlier run left is every pod
that carries the step's handle, with or without a Job. A step that meets
such a pod with no repeat in hand (a web that restarted, a check reusing its
container) makes nothing beside it and ends with that pod's interruption, so
the run that follows is a repeat. The repeat's pod is
kept off every node that took an earlier run where another node can take it.
Each repeat writes a step directory of its own, `steps/<handle>.repeat-<id>`,
so the outputs a later step resolves are the finished run's and never what an
interrupted run left under `steps/<handle>`; so does any other run that may
not be the step's first, a check's apart. The repeat's number is a label on
its Job and pod, and a web that restarted counts on from the number of the
lost run it found. A step run inside another has
repeats of its own. A job that sets `repeat_on_node_loss: false` has no step
repeated. An exact execution is never repeated: the Run is what repeats. Not
an attempt: `attempts:` counts failed and errored attempts, and a repeat
happens inside one attempt without spending it.
_Avoid_: retry (that is `attempts:`), rerun (a new build), re-execution

**Supervisor**:
The `exec` step runtime's in-pod shell wrapper a command runs under so a web restart resumes the
run and replays its log instead of starting over. The command runs in a
session of its own, so the exec session's hangup never reaches it or its
children (ADR-0006); only pod deletion or an exact stop record ends it early.
_Avoid_: task supervisor, supervisor script

**Exit journal**:
Under the `exec` step runtime, the start and exit records an exact execution's in-pod wrapper writes: the
supervisor's for a task, the resource session's for a check, get or put. A
resource session also journals the command's stdout and stderr, so a closed
exec stream never reaches the command and a recovered outcome keeps the
resource's answer. The node's start names where it is, so cancellation, from a web on `exec`, can interrupt and recover the
command after the web that started it is gone. Its start is claimed with one atomic creation,
so of any racing claimants exactly one owns it. Only in-pod scripts write it;
recovery reads it and never runs the command again. A step Job has none:
its witness is the launcher's record in the pod's terminated status, read
from the API, and its start gate does what the journal's claim does.
_Avoid_: outcome file

**Undelivered start**:
A node-acknowledged start whose command never ran. Under `exec` it never
claimed its exit journal: the exec dial
failed, or the node's answer was lost and nothing was sent. Whoever finds one,
on a web on `exec`, closes it in the Pod by claiming the start and journaling the stopped exit
(143 for a task, 130 for a resource command). A delivery that claimed first
is left alone; one that arrives after never runs its producer. Under `job`
the launcher never received its step envelope and exited saying so; whoever
reads that record closes the start with the same stopped exit, and the
launcher's exit, with the ledger's refusal to replay a closed start, is what
keeps a late delivery from running anything.

**Stopped delivery**:
Under the `exec` step runtime, the one exec sent in place of the wrapper when the stop must precede the
command and may not be a separate request: it writes the stop, closes the
start and reports the journal's exit, and never names the producer. Used when
the Run could not retain the start.

**Exact execution**:
An execution whose lifecycle (admitted, started, outcome) is durably
recorded before any in-memory result is believed. The classification
vocabulary is Hangar's execution control; the runtime applies it.

**Unresolved outcome**:
An exact execution whose producer ran but whose fate nobody can prove yet.
Deliberately not a failure and not terminal.

**Lost outcome**:
An exact execution whose fate can no longer be proven. Terminal, and a
failure.

**Control init**:
The first init container of a capture-selected step pod. It takes the source
hold before any writer runs and holds the step's control warrant.
_Avoid_: capture control init, hold init container

**Managed-input init**:
The init container, one per tree input, that presents a read warrant to the
node's artifact daemon, which materializes that tree ref into the step's
volume (Hangar's managed read), and checks the materialization receipt
before the step starts. The only other container holding a warrant.
_Avoid_: strict init, materialize init

**Reaper**:
The periodic sweep that reports live pods, deletes pods marked destroying or
left behind by builds that are no longer running (and, gracefully, finished
capture-selected pause pods whose build still runs; never a step Job's pod,
which goes only with its Job), and asks the artifact
daemon to drop their step directories. It never drops one a resource cache
resolves into; that is left to the sweeper.
_Avoid_: GC sweep loop, k8s worker reaper (upstream's build reaper is a
different thing)

**Sidecar**:
A service container declared on a task step and run in the step pod's
network namespace. See core for its config shape.

**Live tier**:
Tests that run against the deployed cluster under a namespaced service
account.
_Avoid_: live suite

**Scope guard**:
The static test that fails any live-tier test reaching a cluster-scoped
Kubernetes accessor.

### Artifacts and caches

**Artifact daemon**:
The per-node DaemonSet pod that stores step outputs and resource caches on a
host path, mirrors them to peers and serves them to init containers. The
authoritative artifact store, and the only daemon on a node: Hangar's
output plane, which serves input publications, managed reads and captures,
is a part of it. It is its own
binary; the signed capability it accepts from init containers is a shared
value type, owned by neither side.
_Avoid_: daemon (alone), DaemonSet (the deployment shape, not the thing),
artifact-cache

**Artifact key**:
The name an artifact is registered under in an artifact daemon: a volume
handle the web registers as an alias (`<handle>-dir`, `-input-N`,
`-output-<name>`), the `<container handle>/<volume>` path the artifact daemon
finds on disk, or a resource cache key.

**Fetch init container**:
The init container that asks the daemon where a step's inputs live and
stages them into the step's volume.
_Avoid_: artifact-init, artifact-fetch

**Cleanup init container**:
The init container that clears a reused handle's stale host-path data. Where
the output plane is enabled it first asks the source ledger and clears only on
an unmanaged answer; held, or no answer at all, is a refusal.
_Avoid_: cleanup-stale

**Helper image**:
The image the artifact init containers run.

**Stream in / stream out**:
The two halves of moving one volume's tarball into a node's store and out
of it, node to node.

**Mirror**:
Replicating a streamed-in artifact to a deterministic subset of peer
daemons.

**Evacuation**:
The daemon sending at once every output it was asked to **Mirror** and has
not: what its queue still holds, what failed before and what had no peer. It
runs when a **Preemption notice** begins and when the daemon is told to stop,
for as long as it is given. It sends to peers that are ready and whose own
node carries no notice, and counts an output mirrored only when such a peer
took it. It knows only what the web asked to be mirrored, which is the
outputs of steps that have ended.
_Avoid_: drain, flush

**Peer**:
Another node's artifact daemon.

**Sweeper**:
The daemon's TTL reaper of node-local step outputs, including resource-cache
aliases backed by expired step directories. A step directory the source ledger
does not answer unmanaged is never swept, and neither is one whose step pod is
still on the node, running or finished: each pass that sees the pod object
restarts its TTL.

**Containment**:
The rule that extraction writes and symlink targets stay inside the daemon's
storage root. A violation is refused, and the archive is answerable for it.

**Refusal**:
A daemon turning a caller away for a reason the caller owns (a contained
path, a held source) or for load. A contained path or held source is named
as such; an overloaded node is refused without saying why. Distinct from the
daemon failing.

**Resource cache key**:
The node-local alias a resource cache is registered and probed under.
Prefers the content key.

**Content key**:
The content-addressed name of a resource cache, stable across database row
replacement.
_Avoid_: durable key

**Task cache identity**:
What a step must carry for its task caches to live on the node and survive
the pod. Without it caches are per-pod.

**Cache store**:
The backend for task caches: node-local host path or per-pod empty directory.
When unset, the web picks the host path if an artifact daemon or a cache host
path is configured, and an empty directory otherwise. A step without a task
cache identity always gets the empty directory.

**Artifact locator**:
The web's in-memory map from artifact key to the node holding it, used for
scheduling affinity. Lost on restart by design; the daemon is the
authority.

**Node IP resolver**:
The cache of node name to internal IP.

### brine

brine is the behavioral test runner for this plane. Its nouns are test
vocabulary, listed here because the team uses them daily.

**Behavioral contract**:
The suite of feature files describing what JetBridge must do, as distinct
from Go unit tests.

**Feature**:
One feature file describing one behaviour family.

**Scenario**:
One named chain of steps inside a feature; the unit tags and counts attach
to.

**Step** (brine):
One registered sentence in a scenario. Every step is a transition from one
named domain state to the next.
_Avoid_: phrase, definition (those are the registry's words for the pattern
and its body)

**Domain state**:
The typed value carried between brine steps, one type per set of reachable
assertions.

**Draft**:
A domain state describing a thing not yet run, which refinement steps
extend in any order.

**Chain walk**:
Static verification that every scenario's state path resolves, without
running anything.

**Adapter**:
The binary hosting this repo's step registry that speaks the brine protocol.

**Execution document**:
The single artifact brine hands the adapter, holding the parsed features and
one directive per scenario.
