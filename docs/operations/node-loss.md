# Running on nodes that can be taken away

For an operator whose step pods run on preemptible nodes (GKE Spot, or any
pool whose nodes are drained, replaced or lost). It says what recovers
without a person and what does not, how a job opts out, what the lines in a
build's log mean, which metrics to watch, where to put the parts, and what
has not been verified on GKE.

The decisions behind it are ADR-0015 (a step is repeated), ADR-0016 (a build
is rerun) and ADR-0018 (a node says when it is being taken). Terms in bold
are in the glossaries (`atc/worker/jetbridge/CONTEXT.md`, `atc/CONTEXT.md`).

## What recovers automatically

A step pod that is deleted, evicted or preempted, or whose node shuts down or
goes, ends the step with an **interruption**: a reason (`pod_deleted`,
`evicted`, `preempted`, `node_lost`), the pod, the node, and whether the
command had started. It is never reported as the command's own failure.

1. **The step is repeated in place.** A task, get, put or check is run again,
   up to twice (three runs), whether or not its command had started. The
   build stays `started`. The **repeat** runs only once the earlier run is
   known dead (its pod is terminal, or has left the API), waits up to two
   minutes for that, and is kept off the nodes that took earlier runs and off
   any node that is being taken, when another node can take it.
2. **The build is rerun.** A job's build that ended by nothing but an
   interruption (the repeats were spent, a repeat could not be started, an
   input was only on the lost node) ends `errored` and is given an
   **automatic rerun**: a new build of the same original (`5.1`) with the
   same inputs, scheduled like a rerun a person asks for. At most two per
   original build.
3. **The node's last seconds are used.** A node's artifact daemon that has a
   **preemption notice** takes the node's ready label off, so no new step pod
   lands there, writes the notice on its Node, and sends to its peers every
   step output it was asked to mirror and has not (an **evacuation**, up to
   30 seconds). When the notice is taken back the daemon puts the label back.
   A step lost on a node that carries the notice reads `preempted`.

With the step's own two repeats and the build's two reruns, one step's
command can run nine times, and more under `attempts:`. Each run gets the
step's full `timeout:`.

## What does not

- **A Run's build.** No step of a Run's build is repeated, and a Run's build
  is not rerun: an exact execution lost with its node is recorded lost and is
  never run again. The Run ends `errored` as an **interrupted Run**, and
  whoever waits on it admits another Run in its place, at most twice: a
  landing queue's gate, without spending its no-verdict retry or pausing the
  queue, and a `run_pipeline` step with `wait: true`. Nothing re-admits a
  Run started by hand or by a step that does not wait. A Run whose lost pod
  could not be shown dead says `lost_run_may_be_alive`: nothing is admitted
  in its place, the step fails and a gate pauses its queue until
  `fly resume-landing-queue`. `repeat_on_node_loss: false` on the template's
  job turns the re-admission off (ADR-0017). A Run's command killed with its
  pod is told from one that failed by what the pod says within three seconds
  of the exit; if the pod says nothing by then and the node still answers,
  the Run ends `failed` and is not re-admitted.
- **A one-off build and a resource check are not rerun.** Their steps are
  still repeated in place. A check runs again on its interval.
- **A node that stops answering while its pod still reads Running.** Nothing
  watches nodes. On the `job` step runtime nothing happens until Kubernetes
  marks the pod for deletion or fails it, and the build stays `started` with
  nothing in its log. Kubernetes marks the pod when the pod's toleration of
  the taints `node.kubernetes.io/unreachable` and `not-ready` runs out: 300
  seconds by default, counted from when the node is found NotReady (about 40
  seconds after it stops), so a little under six minutes after the machine
  went. Step pods carry the cluster's default.
- **A step whose earlier run cannot be shown dead.** A node that stopped
  answering and was not removed leaves its pod marked for deletion and
  reading Running (`Terminating` in `kubectl`), since no kubelet is there to
  end it. The step ends with the interruption when the pod is marked, and
  the two-minute wait starts there. A pod neither terminal nor gone when it
  ends is left as it is; the step is not repeated and the build is not
  rerun. A person who knows the node is dead reruns the build. If, inside
  the two minutes, the machine is known to be off and its Node object is
  deleted or tainted `node.kubernetes.io/out-of-service`, Kubernetes removes
  the pod and the step is repeated like any other.
- **A repeat that no node can take.** With no other node that is Ready,
  schedulable, carries a ready artifact daemon (and the required step node
  label, if one is set), the repeat is let back onto a lost node that can
  take it, and otherwise not started. A whole pool under notice at once has
  no node with the ready label: new step pods stay Pending until their
  scheduling timeout.
- **An input that was only on the lost node.** The output of a step still
  running, an output the web had not yet asked to be mirrored, a resource
  cache, or one too large for the evacuation window goes with the node. The
  repeat that needs it ends the step, and the build is rerun.
- **A build that also errored for a reason of its own**, an aborted build, a
  build whose job or pipeline is paused, removed or archived when it ends
  (nothing reruns it on unpause), and a build whose job's config cannot be
  read.
- **A build picked up after a web restart with a pod that is not known
  dead**, or whose pods could not be listed: nothing is run beside them, so
  no rerun and no further attempt of `attempts:`. On the `exec` step runtime
  a pause pod with no exit recorded counts as running, so this refuses more
  often there than on `job`.
- **What the first command already did.** A put may have pushed, a task may
  have deployed. The default is to run it again anyway.
- **A Node object deleted by hand while its machine still runs.** Kubernetes'
  pod garbage collector removes the pods, the web sees them gone, and the
  repeat runs beside a command that may still be alive. Stop the machine
  before deleting its Node object.

## Opting out

```yaml
jobs:
- name: deploy
  repeat_on_node_loss: false
```

One field, on the job, default `true`. It turns off both the in-place repeat
of the job's steps and the automatic rerun of its builds: an interrupted step
ends `errored` with the interruption as its cause, as before either existed.
Use it for a job whose steps must not run twice. The interruption is still
classified the same way (`preempted` on a node that carried notice).

## What the lines in a build's log mean

On the step that was lost (stderr of the step):

| Line | Meaning |
|---|---|
| `the step's pod <pod> was lost: it was preempted on node <node>; its command had started; preparing to run the step again (repeat 1 of 2)` | The step was interrupted and a repeat was asked for. Nothing has run again yet: the web is waiting for the lost pod to be known dead (up to two minutes) and looking for a node. The middle clause varies with the reason: `it was evicted from node …`, `node … was lost`, `it was deleted on node …`. |
| `running the step again on another node (repeat 1 of 2)` | The repeat is set up: the earlier run is known dead and a node can take the repeat's pod. Nothing to do. If this line does not follow the one above, either the step's error says why the step was not run again, or the repeat needed no pod (a get answered from a cache) and the step went on. |
| `… (node <node> had notice of its preemption: …)` | The node carried a preemption notice (the daemon's annotation or the termination taint), which is why the reason is `preempted`. |

As the step's error, when it is not repeated:

| Line ends with | Meaning |
|---|---|
| `the step was run 3 times and lost its pod each time (nodes a, b, c); it is not run again` | The step's repeats are spent. The build is rerun if it is due one. |
| `the pod lost was that of the step's repeat 2 of 2, counted on from the repeat the pod of an earlier run carries; this web saw the step's pod lost once (node a); it is not run again` | The same, after a web restart: the count came from the label on the lost pod. |
| `the step was not run again (… has not ended and has not left the API after 2m0s: the node may still be running the command, so the pod is left as it is and nothing is run beside it)` | The earlier run could not be shown dead. No repeat, and no automatic rerun. Find out whether the node is dead; rerun by hand if it is. The pod stays `Terminating` until its Node object is deleted or tainted `node.kubernetes.io/out-of-service`. |
| `the step was not run again (… no node is ready and schedulable with a ready artifact daemon, so its pod would never be scheduled)` | No node could take the repeat. The build is rerun if it is due one. |
| `the repeat was set up and did not run (… its pod, kept off <nodes>, was not scheduled: …)` | The repeat's pod was made (the log says `running the step again`) and no node took it before the scheduling timeout. The build is rerun if it is due one. |
| `the step could not be run again because an input it reads was lost with node <node>`, or `the repeat could not run because …` when the repeat's pod had been made | The only copy of an input was on the lost node. The build is rerun. |
| `the step is not run again` | The runtime refused (an exact execution), or the step was cancelled or its job turned repeats off and its lost run could not be shown dead. |

On the lost step, written as the build ends (a job's build only):

| Line | Meaning |
|---|---|
| `this build was lost with node <node> (<reason>); rerun 5.1 was started automatically with the same inputs (automatic rerun 1 of 2)` | The automatic rerun was created. It waits for `serial`, `serial_groups` and `max_in_flight` like any rerun. |
| `…; it is not rerun automatically: its job says repeat_on_node_loss: false` | The job opted out. |
| `…: build 5 was already rerun automatically 2 times, and its runs were lost with 5: node a (preempted), 5.1: …` | The rerun budget is spent. Rerun by hand. |
| `…: a step's lost run could not be shown to have ended, and nothing is run beside a command that may still be running` | A lost pod was still there after two minutes, or a step was cancelled or timed out with its run lost. |
| `…: pod <name> of the build is not known to have ended, and nothing is run beside a command that may still be running` | After a web restart, a pod (or `step job <name>`) the build was given earlier is still there. |
| `…: the build's pods could not be asked about (…), and nothing is run beside a command that may still be running` | After a web restart, the list of the build's Jobs or pods failed (the API, a Role older than the web), or the web was draining. |
| `…: its job's config could not be read (…)`, `its job is no longer in the pipeline`, `its pipeline is archived`, `its pipeline is paused`, `its job is paused` | As it says. Nothing reruns it later. |

The web UI shows one error per step, so it shows the build's line in place
of the step's own; `fly watch` prints both. The build's API JSON carries
`interruption` (`reason`, `pod`, `node`, `command_started`) and, on a rerun
made automatically, `automatic_rerun: true` (`fly builds --json`).

## Metrics

The web's are on its Prometheus listener (`metrics.enabled`, port 9391 by
default; `serviceMonitor.enabled` scrapes it). The daemon's are on its
plain-HTTP metrics listener, which is **off until `artifactDaemon.metrics.port`
is set** (for example 9392). Every label below is a closed set; none names a
pod, a node, a build or a job. The web's counters are also OTel instruments
(`otelMetrics.otlpAddress`), named with dots: `concourse.steps.interruptions`,
`concourse.steps.interruption_repeats`, `concourse.steps.interruption_outcomes`,
`concourse.builds.interruption_reruns`,
`concourse.builds.interruption_reruns_refused`,
`concourse.builds.earlier_pods_questions`.

### Web

| Metric | Labels | Counts |
|---|---|---|
| `concourse_steps_interruptions_total` | `reason` (`pod_deleted`, `evicted`, `node_lost`, `preempted`, and `other` for a reason that is none of them), `command_started` (`true`, `false`) | Runs of a step that ended by an interruption. |
| `concourse_steps_interruption_repeats_total` | `reason`, `type` (`task`, `get`, `put`, `check`) | Repeats the runtime set up: the earlier run known dead and a node found. A repeat that was asked for and refused is not one; it shows among the outcomes. |
| `concourse_steps_interruption_outcomes_total` | `outcome` | How a step that lost a run ended, once per step: `recovered` (a repeat ran to its end, whatever the command's result), `budget_spent`, `earlier_run_may_be_alive`, `no_node`, `not_started` (the repeat could not be set up for another reason), `input_lost`, `never_repeated`, `repeats_off`, `cancelled`, `timed_out`, `errored` (a repeat ended on an error of its own). |
| `concourse_builds_interruption_reruns_total` | `reason` | Automatic reruns created. |
| `concourse_builds_interruption_reruns_refused_total` | `why` | Builds ended by an interruption and not rerun: `opted_out`, `budget_spent`, `lost_run_may_be_alive`, `earlier_pods`, `stopped_child_run` (a child run the build was asked to stop was not seen to end), `config_unreadable`, `job_removed`, `job_paused`, `pipeline_paused`, `pipeline_archived`, `no_job` (a one-off build or a check), `run_build`, `aborted`. |
| `concourse_builds_earlier_pods_questions_total` | `before` (`rerun`, `attempt`), `answer` (`known_dead`, `not_known_dead`, `could_not_ask`) | Times a build whose plan was run before was asked about its pods: a build picked up after a web restart, before its rerun or before the next attempt of `attempts:`, and a Run's build whose plan the tracker ran again, as it ends. A Run's build counts under `rerun` though it is never rerun, and needs no web restart to count. |

Every series of these six is there from the web's start, at zero: 10, 20, 11,
5, 12 and 6 of them. A `rate()` over a reason or an outcome that has not
happened reads 0, and an alert on one is not "no data" on a cluster that has
lost no node. The OTel instruments carry the same members at zero from the
moment they are created.

Not counted: an interruption of a task, get or put in a Run's build (those
steps are not wrapped by what repeats a step; a Run's check is counted, as
`repeats_off`). A Run's lost build shows as `run_build` among the refusals.

### Artifact daemon (one series per daemon pod)

| Metric | Labels | Counts |
|---|---|---|
| `artifact_daemon_preemption_notices_total` | `source` (`gce_preempted`, `gce_maintenance_event`, `node_taint`, `node_shutdown`) | Times a source began to give notice for this node. A daemon that starts under a notice counts it. |
| `artifact_daemon_node_under_notice` | | Gauge: 1 while any source gives notice and the node is held withdrawn. |
| `artifact_daemon_node_advertisement_changes_total` | `change` (`withdrawn`, `restored`) | Patches that changed what the Node says. The label taken off when a daemon stops is not counted. |
| `artifact_daemon_node_patch_failures_total` | `patch` (`withdraw`, `advertise`) | Patches of the daemon's Node that failed. Each is tried again. |
| `artifact_daemon_evacuations_total` | | Evacuations: on notice, and whenever the daemon is told to stop (a rollout too). |
| `artifact_daemon_evacuation_keys_total` | `outcome` (`mirrored`, `failed`, `in_flight`) | What evacuations did with the outputs they took. `failed` stays unmirrored; `in_flight` was already being sent and was left to that send. |
| `artifact_daemon_unmirrored_keys` | | Gauge: outputs the daemon was asked to mirror and has not (queued, being sent, or failed). |

A daemon on a machine that is powered off is not scraped again, so what it
counted in its last seconds reaches Prometheus only if a scrape fell inside
them. Read the daemon's counters for notices that are taken back
(maintenance, a taint) and for daemons that outlive the event; for a
preempted machine the web's `reason="preempted"` is the record.

### A healthy picture

- `concourse_steps_interruptions_total` moves with the pool's preemptions and
  nothing else. On a pool where notices are seen, most of it is
  `reason="preempted"`.
- Nearly every interrupted step is `outcome="recovered"`:

  ```promql
  sum(rate(concourse_steps_interruption_outcomes_total{outcome="recovered"}[1h]))
    / sum(rate(concourse_steps_interruption_outcomes_total[1h]))
  ```

- `concourse_builds_interruption_reruns_total` is a small fraction of the
  interruptions, and `…_refused_total` is `opted_out`, `no_job` or
  `run_build`, which are by design.
- `artifact_daemon_node_under_notice` is 0 on most nodes most of the time,
  `withdrawn` and `restored` keep pace for notices that are taken back,
  `artifact_daemon_node_patch_failures_total` and
  `artifact_daemon_evacuation_keys_total{outcome="failed"}` are flat, and
  `artifact_daemon_unmirrored_keys` returns to 0.

### What an unhealthy one looks like

| Signal | What it says | Look at |
|---|---|---|
| `outcome="budget_spent"` or `why="budget_spent"` rising | Nodes are going faster than a step or a build can finish on them. | Step length against the pool's preemption rate; an on-demand pool for long steps. |
| `outcome="no_node"` | Repeats find no other node. | One-node pools; a pool wholly under notice (`sum(artifact_daemon_node_under_notice)` against the node count); daemons not ready. |
| `outcome="earlier_run_may_be_alive"`, `why="lost_run_may_be_alive"` | Pods stay Terminating on nodes that stopped answering and were not removed. Each waits two minutes and then needs a person. | `kubectl get pods` for Terminating step pods; whether the cloud removes dead nodes. |
| `outcome="input_lost"` | Outputs went with the node. | `artifactDaemon.mirror.replicas`; `evacuation_keys_total{outcome="failed"}`; `unmirrored_keys`. |
| `why="earlier_pods"` with `answer="could_not_ask"` | After a web restart the web could not list a build's Jobs or pods. | The web's Role (the chart grants the list; a Role older than the web lacks it); the API server. |
| `answer="not_known_dead"` | Web restarts are leaving pods behind running builds. | How often the web restarts; on `exec`, pause pods with no exit recorded count as running. |
| Interruptions mostly `node_lost` or `pod_deleted` on a Spot pool | The notice is not being seen (see below). | `artifact_daemon_preemption_notices_total` by `source`; the daemon's `not-watching` log line. |
| `artifact_daemon_node_under_notice == 1` for long, or on every node | A notice that is not taken back, or a pool going at once. New step pods stay Pending. | `kubectl get nodes -L concourse.dev/artifact-cache`; the Node annotation `concourse-ci.org/preemption-notice`. |
| `artifact_daemon_node_patch_failures_total` rising | The daemon cannot write its Node: the node is not withdrawn, or not put back. | The daemon's RBAC on nodes; the API server. |
| `concourse_steps_interruptions_total{command_started="true"}` on jobs with puts or deploys | Commands with effects are being run twice. | `repeat_on_node_loss: false` on those jobs. |

The chart ships no alerting rule on these. Two that are worth having, as a
start:

```promql
# steps that an interruption ended and nothing recovered
sum(increase(concourse_steps_interruption_outcomes_total{outcome=~"budget_spent|no_node|earlier_run_may_be_alive|input_lost|not_started"}[30m])) > 0

# builds lost and left for a person
sum(increase(concourse_builds_interruption_reruns_refused_total{why=~"budget_spent|lost_run_may_be_alive|earlier_pods"}[30m])) > 0
```

## Where to put the parts

Recommended: the web, PostgreSQL and the Hangar store on nodes that are not
taken away; step pods and the artifact daemon on the preemptible pool.

- **Steps.** `kubernetes.preferredStepNode: key=value` makes every step pod
  prefer nodes with that label and tolerate the taint `key=value:NoSchedule`.
  `kubernetes.requiredStepNode: key=value` makes it a requirement (the web
  flag `--kubernetes-required-step-node`), and gives the artifact daemon the
  same toleration. Every step pod also requires the artifact daemon's ready
  label, so steps land only where a daemon is ready.
- **The artifact daemon.** A DaemonSet: `artifactDaemon.nodeSelector`,
  `.affinity`, `.tolerations`. It must run on every node that is to take
  step pods, and it must tolerate that pool's taints. Keep
  `artifactDaemon.mirror.replicas` at 2 or more, so that a finished step's
  output has a copy off its node.
- **The web.** `web.nodeSelector`, `.affinity`, `.tolerations`. A step's
  repeat count is held by the web that runs it; a web that restarts reads it
  back from the lost pod where that is still there, and otherwise starts the
  step with two repeats again. A build picked up after a restart is asked
  about its pods before anything is rerun, and is refused more often on the
  `exec` step runtime. A web on a node that is not taken avoids all of that.
  If it must be on the preemptible pool, run more than one replica with
  `pdb.enabled`.
- **PostgreSQL and the Hangar store.** `postgresql.nodeSelector` and
  `.tolerations`, and `hangarStorage.disk.nodeSelector` and `.tolerations`,
  place the bundled database and the Hangar disk store. The render fails
  when either selector names the required step node: neither belongs on the
  pool that is taken away. With neither set they keep off a preemptible
  pool only if that pool is tainted, since they tolerate nothing. The chart
  README's "Running steps on spot nodes" gives the values for a GKE Spot
  pool. This is covered by render tests; it has not been exercised on GKE.

On GKE the daemon is an ordinary pod with no priority class, so the
kubelet's node shutdown ends it in the first 15 of the 30 seconds, with the
step pods. The chart sets none.

## What is not verified on GKE

None of this has been run on a GKE cluster. The specs use a metadata server
double and a fake API server.

- **Workload Identity node pools cannot read `instance/preempted`.** A pod
  that is not on the host network reaches GKE's metadata server, which
  serves a short list of keys and not that one. The daemon is not on the
  host network, so there the metadata watch detects nothing and stays off
  (the daemon logs `not-watching`), and
  `artifact_daemon_preemption_notices_total{source="gce_preempted"}` and
  `{source="gce_maintenance_event"}` stay 0.
- **On such a pool `preempted` rests on the daemon's own stop.** At SIGTERM
  the daemon reads its Node up to four times, half a second apart, and takes
  the stop as a notice only if the Node's `Ready` condition is not `True` and
  says "shutting down" (what the kubelet's graceful node shutdown writes), or
  the Node carries the termination taint. Whether the kubelet's word has
  reached the API server within those reads is not known. If it has not, the
  node is marked with nothing and a step lost there reads `node_lost` (or
  what took the pod), not `preempted`. The step is repeated and the build
  rerun all the same: only the reason, and the use of the last seconds,
  depend on the notice.
- **The taint `cloud.google.com/impending-node-termination`.** No GKE page
  read names it, who sets it, when, or whether it is removed. It is read
  because reading it costs one `get`.
- **How much of the 30 seconds the daemon gets**, whether the scheduler
  honours a repeat's exclusion of the lost nodes, whether the pod garbage
  collector removes a hard-preempted node's pod inside the two-minute wait,
  and fetching a repeat's inputs from peers after a real node loss.
- **The metrics above** were exercised by specs only. In particular the
  daemon's counters of a preempted machine's last seconds may never be
  scraped.

`gcloud compute instances simulate-maintenance-event` against a Spot node in
the middle of a build is the planned check. Watch
`concourse_steps_interruptions_total` by `reason`, the step's log line, and
`artifact_daemon_preemption_notices_total` by `source` while it runs.
