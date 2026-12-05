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
daemon writes it and withdraws the node; the web reads it where it already
reads the node. Nothing is run sooner than ADR-0015 allows.

- **What counts as notice.** Two things, both on the Node object, neither a
  cloud API call by the web: the annotation
  `concourse-ci.org/preemption-notice`, whose value is the time (RFC 3339)
  the node's daemon was told; and a termination taint the cloud's controller
  puts on the node (`cloud.google.com/impending-node-termination`). The
  annotation is believed for 15 minutes from its time, and a daemon that
  starts clears it, because some clouds give a replacement machine the same
  Node object.
- **How the daemon learns.** From its own Node, read every five seconds with
  the `get` on nodes it already has, for the termination taint. And from the
  Compute Engine metadata server, only where one answers as Google's
  (`Metadata-Flavor: Google` on the answer) and serves `instance/preempted`:
  the daemon then holds a request open on `instance/preempted` and on
  `instance/maintenance-event`, and `TRUE` or
  `TERMINATE_ON_HOST_MAINTENANCE` is notice. Off Compute Engine the server's
  name does not resolve; the daemon asks three times at start, logs once that
  it is not watching, and asks no more. A read that fails mid-watch is tried
  again and is never notice. The daemon flag `--gce-preemption-notice` is
  `auto` (this) or `off`; the chart does not set it and has no value for it.
- **What the daemon does on notice**, once, at once and in parallel:
  - one patch to its Node takes the artifact-cache ready label off and
    writes the annotation. Every step pod requires that label, so no new
    step pod, first run or repeat, is placed on the node;
  - it evacuates its mirror: every output it was asked to mirror and has not
    (still in the queue, or failed before) is sent to its peers at once, 16
    at a time, within 30 seconds or until the process is killed. The mirror
    remembers a key from the request to mirror it until every peer chosen
    for it has it.
  The daemon does the same evacuation when it is told to stop (SIGTERM),
  within `--shutdown-timeout`: a daemon on a node that shuts down with no
  other notice still sends what it can.
- **What the web does.** When a step's pod is lost and the interruption
  names a node, the web reads that Node once. If the node carries notice,
  the interruption's reason is `preempted`, whatever the pod itself showed
  took it (a deletion, the kubelet's shutdown, an eviction), and the error
  says which notice. This is in the runtime, before any policy: a step of a
  job with `repeat_on_node_loss: false` is classified the same way and is
  not run again. When a repeat is placed, a node that carries notice, or a
  taint Kubernetes puts on a node it has lost
  (`node.kubernetes.io/unreachable` or `not-ready` with `NoExecute`,
  `node.kubernetes.io/out-of-service`), cannot take the repeat and is kept
  off by name beside the lost nodes.
- **The web watches no node.** It does not end a step's wait on notice. The
  watch each step holds on its own pod ends the wait when the pod is deleted
  or turns terminal (ADR-0015, and the pod watch beside the exec), and on a
  node that is shutting down the kubelet does that at the moment of the
  notice.
- **The daemon changes no Pod.** The plan had it annotate the node's step
  pods. The daemon's role on Pods is `get` and `list`, pinned by a chart
  test as "change none", and a notice on the Node needs no new verb: the
  daemon already patches its Node for the ready label.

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
  first, so a later step, or the repeat of one, finds a copy on a peer
  instead of ending with an input lost with the node;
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

## Consequences

- On GKE the daemon is an ordinary pod with no priority class, so the
  kubelet's shutdown ends it in the first 15 seconds, with the step pods. It
  then has what is left of `--shutdown-timeout` and of those 15 seconds,
  whichever is shorter. A priority class of `system-node-critical` would
  give it the full 30; the chart does not set one.
- The evacuation knows only what the daemon was asked to mirror. The web
  asks when a step has ended and its outputs are recorded. An output of a
  step still running, one whose step ended in the moment before the web
  asked, a resource cache, and an output larger than the window can carry
  are lost with the node, and the step that needs one ends with an input
  lost with the node (ADR-0015) and its build is rerun (ADR-0016).
- A daemon given a notice does not take it back. A node that outlives its
  notice has no ready label until its daemon restarts.
- A pod removed by the pod garbage collector after its Node object went is
  read against a Node that is no longer there: it stays `node_lost`.
- The web's role grants `get` on nodes, and `list` only with execution
  control on. Without `list`, the placement of a repeat learns nothing of
  the other nodes' notices; the missing ready label and the scheduler's own
  regard for the taint keep the repeat off them. The one read of the lost
  pod's node needs only `get`.
- A pod behind GKE Workload Identity reaches GKE's metadata server, not the
  machine's. Whether that server serves `instance/preempted` is not
  established. Where it does not, detection fails, the daemon logs that it
  is not watching, and only the taint and SIGTERM give notice.
- `instance/maintenance-event` can announce a termination long before it
  happens. The node is withdrawn from the moment of the notice, and the
  annotation is believed for 15 minutes: a pod lost later on that node is
  classified by what the pod shows.
- Not verified on a cluster: any of it. The specs use a metadata server
  double and a fake API server. What GKE actually puts on a Spot node at
  preemption (the taint is here from the name it is reported under; GKE's
  Spot VM documentation, read 2026-12-05, does not describe it), whether
  `instance/preempted` can be held open with `wait_for_change` (the daemon
  falls back to asking every second where it cannot), and how much of the
  window the daemon gets, are to be observed with `gcloud compute instances simulate-maintenance-event`
  (phase 7 of the plan).
