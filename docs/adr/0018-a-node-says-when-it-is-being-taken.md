---
status: accepted
date: 2026-12-05
amends: ADR-0015 (another node; what the build shows)
---

# A node says when it is being taken

ADR-0015 repeats a step whose pod was lost and ADR-0016 reruns a build that
could not go on. Both act after the loss. A preempted spot machine is told
first: Compute Engine turns the machine's `instance/preempted` metadata to
`TRUE` and powers it off up to 30 seconds later, and on GKE the kubelet's
graceful node shutdown ends the node's pods inside that time (15 seconds for
ordinary pods, then 15 for critical system pods). The owner's ruling was to
recover from any node loss and to do better with the notice where there is
one.

An earlier daemon had a GCP preemption watcher (`--preemption-watch`,
`--preemption-budget`, the chart's `artifactDaemon.preemption`). Its values
went in `b83e7bf619` and its evacuation code in `250c4357be`, when nothing
read what it produced: no step was repeated and no build rerun, so a notice
changed nothing a build could see.

## Decision

The notice is the node's, so the Node object carries it. The node's artifact
daemon writes it and withdraws the node for as long as the notice holds; the
web reads it where it already reads the node. Nothing is run sooner than
ADR-0015 allows.

- **A notice is a state, not an event.** Each source says, every time it
  reads, whether it gives notice now. The node is withdrawn while any source
  does and is put back when the last one takes its notice back. A daemon
  that starts decides the same way: it gives its node the ready label only
  if no source gives notice, and otherwise holds the node back until the
  notice is over. Nothing withdraws a node for the life of a daemon.
- **One writer of the Node.** Between its start and its stop, one goroutine
  of the daemon writes the Node. It brings the Node to what it should say
  now, withdrawn while any source gives notice and advertised otherwise, one
  patch at a time: when a patch has returned and what the Node should say
  has changed meanwhile, it patches again, so a patch slow on its way is
  never overtaken by a later one and left as the last word. It writes the
  same again every five minutes, with a notice and without one, which keeps
  the time of a notice fresh and puts right a label that somebody else
  changed. A patch that fails is tried again for as long as it fails: at a
  pause that doubles from a quarter of a second to two seconds for the first
  30 seconds, and to 30 seconds after. Taking the label off when the daemon
  stops is the last patch the daemon sends, by whichever way out: it waits
  for one that is on its way and nothing is sent after it.
- **What the web takes as notice.** Two things, both on the Node object,
  neither a cloud API call by the web: the annotation
  `concourse-ci.org/preemption-notice`, whose value is a time (RFC 3339)
  written by the node's daemon; and a termination taint
  (`cloud.google.com/impending-node-termination`). The annotation is
  believed for 15 minutes from its time, and not at all when its time is
  more than a minute ahead of the web's clock. The daemon writes it again
  every five minutes while the notice holds, clears it when the notice is
  over, and clears one it finds when it starts with no notice.
- **The daemon's sources**, all about its own node:
  - *The stop itself.* SIGTERM reaches the daemon when its node shuts down
    and when its DaemonSet is rolled. The daemon then reads its Node, up to
    four times half a second apart. A Node whose `Ready` condition is not
    `True` and says "shutting down" in its reason or message, which is what
    the kubelet's graceful node shutdown writes, makes the stop a notice. A
    Node that is `Ready` (read twice) is a rollout and is marked with
    nothing, as is one that cannot be read. Kubernetes gives a node shutdown
    no structured form on the Node, so the words are what is read; nothing
    but the notice depends on them.
  - *A termination taint* on its own Node, read every 15 seconds, a fifth
    more or less so that the daemons of a cluster do not ask together. The
    daemon's role has `get` on nodes and no `watch`, and none is added.
  - *The Compute Engine metadata server*, only where one answers as
    Google's (`Metadata-Flavor: Google` on the answer) and serves
    `instance/preempted`. `TRUE` there is notice and is final for the
    machine. `instance/maintenance-event` is notice while it reads
    `TERMINATE_ON_HOST_MAINTENANCE` and stops being one when it reads `NONE`
    again; a live migration is none. Each key is read by a request the
    server holds open until the value changes. A read that fails is tried
    again after a pause that doubles to 30 seconds, then held again; a
    server that never holds a request is asked every second; a key answered
    with 404 is not asked again. The daemon flag `--gce-preemption-notice`
    is `auto` (this) or `off`; the chart does not set it and has no value
    for it.
- **What the daemon does when a notice begins**, at once and in parallel:
  - one patch to its Node takes the artifact-cache ready label off and
    writes the annotation. Every step pod requires that label, so no new
    step pod, first run or repeat, is placed on the node. The evacuation
    does not wait for the patch;
  - it evacuates its mirror: every output it was asked to mirror and has not
    (still in the queue, or failed before, or asked for when there was no
    peer) is sent at once, 16 at a time, within 30 seconds or until the
    process is killed.
  A daemon told to stop evacuates its mirror in any case, within
  `--shutdown-timeout`.
- **Where an evacuation sends.** A peer is an EndpointSlice endpoint that is
  ready and not terminating. An evacuation walks the peers in the order the
  key hashes to and passes over one whose Node carries notice (the daemon
  reads that Node with the `get` it has), and one that does not take the
  key, until as many peers have it as replication asks. A key is counted
  mirrored only when a peer that is staying took it. A key for which no peer
  could be chosen is not forgotten: it stays outstanding and is tried again
  by the next evacuation.
- **What the web does.** When a step's pod is lost and the interruption
  names a node, the web reads that Node once. If the node carries notice,
  the interruption's reason is `preempted`, whatever the pod itself showed
  took it (a deletion, the kubelet's shutdown, an eviction), and the error
  says which notice. This is in the runtime, before any policy: a step of a
  job with `repeat_on_node_loss: false` is classified the same way and is
  not run again. When a repeat is placed, a node that carries notice, one
  declared `out-of-service`, and one that is not Ready under
  `node.kubernetes.io/unreachable` or `not-ready` (`NoExecute`) cannot take
  the repeat and is kept off by name beside the lost nodes. That holds for
  a lost node too: when only lost nodes can take the repeat it is let back
  onto those of them that can, and one that is being terminated, or cannot
  take a step pod for another reason, is still kept off. Where the web may
  not list nodes it reads the lost ones by name for this. A node that is
  Ready again under such a taint not yet lifted takes the repeat as it did
  before.
- **The web watches no node.** It does not end a step's wait on notice. The
  watch each step holds on its own pod ends the wait when the pod is deleted
  or turns terminal (ADR-0015, and the pod watch beside the exec), and on a
  node that is shutting down the kubelet does that at the moment of the
  notice.
- **The daemon changes no Pod.** The plan had it annotate the node's step
  pods. The daemon's role on Pods is `get` and `list`, pinned by a chart
  test as "change none", and a notice on the Node needs no new verb: the
  daemon already patches its Node for the ready label.

## Why a maintenance event withdraws the node at once

`instance/maintenance-event` changes 60 seconds before host maintenance
starts, and 60 minutes before for a machine with a GPU. The key does not say
which. The node is withdrawn from the moment the key says the machine will
be terminated: a step placed there afterwards is work that will be lost, and
the daemon cannot know it has an hour. What that costs is the node's
capacity for the length of the notice. It is bounded by the notice: the key
going back to `NONE`, or the machine being replaced, puts the node back.

## A cluster with no node left to take a step

Every step pod requires the ready label. If every node of a pool is given
notice together (a zone's Spot capacity reclaimed, maintenance across the
pool, a taint on every node) no node carries the label, and every new step
pod stays Pending until its scheduling timeout ends it. That is the true
state of such a cluster: its nodes are going. It ends by itself, three ways:
the source takes its notice back and the daemon puts the label back; the
machine is replaced and the daemon that starts there reads no notice and
labels the node; or the daemon restarts on the same machine and decides from
what the sources say then. A label held off by a notice that is false and
never taken back would need the daemon restarted; the sources chosen are
ones that are taken back (the taint, the maintenance event) or final for the
machine (`preempted`).

## How much sooner the repeat starts

Not sooner, where the kubelet's graceful node shutdown works. The rule of
ADR-0015 stands whole: a repeat starts only once the earlier run's pod is
terminal or gone from the API. On notice the kubelet begins ending the
node's pods itself, the step's wait ends when its pod turns `Failed` with
reason `Terminated`, and the repeat's setup deletes the pod and runs. A web
that deleted the pod on notice would ask the same kubelet to do what it is
already doing. Where the kubelet writes nothing before the machine goes, a
deletion asked by the web is confirmed by nobody either, and the repeat
waits for the pod garbage collector as before.

What the notice buys is elsewhere:

- no new step is placed on the node during its last seconds, and no repeat
  is placed on any node that is going, so a repeat is not spent on a node
  that takes it and dies;
- outputs of finished steps that were still waiting to be mirrored are sent
  first, to a peer that is staying, so a later step, or the repeat of one,
  finds a copy instead of ending with an input lost with the node;
- the build's log and the `interruption` object say `preempted`, not
  `node_lost` or `pod_deleted`.

## What is restored and what stays removed

Restored, narrower: a daemon-side watch of the machine's metadata, and a
synchronous send of unmirrored outputs on notice. The mirror again remembers
what is outstanding, but only until it is mirrored: no per-peer status map,
no hook from the sweeper.

Still removed: the chart values (`artifactDaemon.preemption` stays in the
removed-keys table; detection replaces the switch and the 30 seconds are not
configurable), the flags `--preemption-watch` and `--preemption-budget`, and
any annotation written on a Pod. The classifier still reads
`concourse-ci.org/preemption-notice: "true"` on a pod, as it did; nothing in
the product writes it.

## What is known of GKE, and what is not

Read from the documentation on 2026-12-05:

- A pod that is not on the host network, on a node pool with Workload
  Identity Federation, reaches GKE's metadata server and not the machine's.
  That server serves a short list (`instance/hostname`, `id`,
  `service-accounts/`, `zone`, a few attributes) and answers 404 for the
  rest; pods on the host network are routed to the Compute Engine server.
  The daemon is not on the host network. **On such a node pool the metadata
  watch detects nothing and is off.**
  (docs.cloud.google.com/kubernetes-engine/docs/concepts/workload-identity)
- "By default, GKE clusters have a 30-second graceful termination period for
  Pods to shut down after the preemption notice is received."
  (…/kubernetes-engine/docs/concepts/spot-vms). "During graceful node
  termination, the kubelet updates the status of the Pods and assigns a
  `Failed` phase and a `Terminated` reason to the terminated Pods."
  (…/kubernetes-engine/docs/how-to/preemptible-vms)
- `instance/preempted` can be held open with `wait_for_change`
  (…/compute/docs/instances/create-use-spot); `maintenance-event` changes
  60 seconds ahead, 60 minutes for GPUs, and returns to `NONE` after a live
  migration (…/compute/docs/metadata/getting-live-migration-notice). That it
  returns to `NONE` after a termination that was called off is not stated.

Not found in any of it, and so assumed:

- the taint `cloud.google.com/impending-node-termination`: no GKE page read
  names it, and neither who sets it, when, nor whether it is removed is
  established. It is read because reading it costs one `get`, and nothing
  rests on it;
- that the kubelet's graceful shutdown writes "node is shutting down" on the
  Node's `Ready` condition before the daemon's stop reads it. The Kubernetes
  page says the kubelet sets the condition with that reason; whether it has
  reached the API server within the daemon's four reads is not known. If it
  has not, the stop marks nothing and the loss reads `node_lost`.

So on the owner's cluster, if its node pools use Workload Identity, the
whole of this rests on the daemon's own stop and what the Node says then.

## Consequences

- On GKE the daemon is an ordinary pod with no priority class, so the
  kubelet's shutdown ends it in the first 15 seconds, with the step pods. It
  then has what is left of `--shutdown-timeout` and of those 15 seconds,
  whichever is shorter. A priority class of `system-node-critical` would
  give it the full 30; the chart does not set one.
- A node shut down for any reason (a reboot, an upgrade that drains and
  stops it) is marked by its daemon's stop like a preempted one, and a step
  pod lost there reads `preempted`.
- The evacuation knows only what the daemon was asked to mirror. The web
  asks when a step has ended and its outputs are recorded. An output of a
  step still running, one whose step ended in the moment before the web
  asked, a resource cache, and an output larger than the window can carry
  are lost with the node, and the step that needs one ends with an input
  lost with the node (ADR-0015) and its build is rerun (ADR-0016).
- An evacuation cannot tell that a peer is going when the peer's Node does
  not say so yet (its daemon has not been told, or its patch has not
  landed) or cannot be read. On a pool preempted in one instant, a copy can
  still be left with a peer that is going.
- On a cluster with one daemon every key stays outstanding, up to 4096 of
  them, and each evacuation finds no peer for them.
- A pod removed by the pod garbage collector after its Node object went is
  read against a Node that is no longer there: it stays `node_lost`.
- The web's role grants `get` on nodes, and `list` only with execution
  control on. Without `list`, the placement of a repeat learns nothing of
  the other nodes' notices; the missing ready label and the scheduler's own
  regard for the taint keep the repeat off them. The one read of the lost
  pod's node needs only `get`.
- A daemon reads its Node about four times a minute, patches it once in
  five minutes when nothing changes, and reads a peer's Node only during an
  evacuation, once per peer in five seconds.
- An output that could not be mirrored in ordinary running is not tried
  again until an evacuation: a notice, or the daemon's stop.
- The metadata server is looked for three times when the daemon starts and
  not again. A daemon whose network was not up by then watches no metadata
  until it is restarted.
- A daemon that starts asks the metadata server once before it labels its
  node, which can hold the label back by up to three seconds where nothing
  answers.
- Not verified on a cluster: any of it. The specs use a metadata server
  double and a fake API server. What a GKE Spot node and its pods show at
  preemption, and how much of the window the daemon gets, are to be observed
  with `gcloud compute instances simulate-maintenance-event` (phase 7 of the
  plan).
