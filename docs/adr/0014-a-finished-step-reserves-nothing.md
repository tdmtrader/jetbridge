---
status: accepted
date: 2026-12-01
amended-by: ADR-0018 (a Run's steps are step Jobs under the job step runtime; this decision is the exec step runtime's)
---

# A finished step reserves nothing; its pod object stays until the build ends

A step on the `exec` step runtime runs in a pause pod: its main container is
`trap 'exit 0' TERM; sleep 86400 & wait`, and the step's command is exec'd
into it. A Run's steps always run so, whatever `--kubernetes-step-runtime`
says, because an exact execution needs the exec'd supervisor. Kubernetes
counts a pod's requests against its node until the pod is Succeeded or Failed,
and nothing ended the pause container when the command finished: the reaper
keeps a completed step's pod while its build is started, because its
exit-status annotation is what a restarted web resumes the build from. So a
finished step kept its CPU and memory until its build ended. A Run with two
tasks of 6 CPU each hung on a 12-CPU node: the second was never scheduled.

Amended 2026-12-05 by
[ADR-0018](0018-under-the-job-step-runtime-an-exact-execution-is-a-step-job.md):
a Run's steps no longer run on pause pods whatever the flag says. Under the
`job` step runtime an exact execution is a step Job, whose pod is terminal
when its command ends, so a finished step reserves nothing there by
construction. This decision is now the `exec` step runtime's alone: a `job`
web writes no owed mark and signals no pause shell for a step of its own.
Nor does its reaper end a pause pod the `exec` runtime left owed its end
before a runtime switch: a web on `job` holds no exec transport, so that pod
reserves its requests until its build ends and the reaper deletes it.

## Decision

The pause container of a Run's finished task ends; its pod object stays.

- **When.** In the Wait that ran the command, once the node has acknowledged
  the outcome (read back, and retained in the Run) and the patch that writes
  the exit-status annotation has succeeded. The web execs `kill -TERM 1` into
  `main`, on its own ten-second budget; the trap exits 0 and the pod is
  Succeeded.
- **Never without the annotation.** Attach answers a step from the
  annotation whatever the pod's phase, and Run replaces a terminal pause pod
  it cannot answer for, so a terminal pod without one would be replaced. A
  patch that fails leaves the pod running. Run also answers a pod carrying
  the exit status and the owed mark from that status, whatever its phase,
  since it is reached when Attach's read of the pod fails: a terminal one is
  not replaced, and one whose end is still in flight is not handed to a new
  Wait, which would watch it end and replace it then.
- **One patch, owed, then retried.** The same patch writes
  `concourse.ci/pause-finish-owed`, and it is the only patch that writes the
  exit status, on a bounded context detached from the step's: there is no
  state in which a pod says it exited and not that its end is owed. A web that
  dies between the patch and the signal leaves a running pod with both. At
  the end of each pass, after its database and destroying work, the reaper
  reads each such pod it retains again and, if it is the same pod (UID) and
  still running, sends the signal: at most ten pods within thirty seconds a
  pass, so pods on a node that does not answer an exec cannot hold up the
  pass, pods whose end has not failed before go first, and a pod that keeps
  failing is logged once. Once the pod is terminal the mark is ignored. The
  patch is tried twice, each on its own ten-second bound, so one transient
  API error does not lose the exit status; the signal still waits for a
  marked patch that landed.
- **Never on a host.** `kill -TERM 1` run outside a pod signals that host's
  PID 1. Every test executor that runs execs as host processes refuses it
  (`IsPausePodFinish`); brine's local executor writes the Succeeded status a
  kubelet would instead. A guard test walks the whole repository, the root
  module and the nested brine module, for every method named `ExecInPod`, and
  fails for one that neither consults `IsPausePodFinish` nor is listed with
  why it runs nothing on the host. It sees methods named `ExecInPod` only: an
  executor built another way (a function adapter, a type from outside the
  repository) is not covered.
- **No delete.** The pod object, its annotations and the step params Secret
  it owns stay until the build ends and the reaper collects them, as before.
  The artifact daemon's sweeper spares a step directory while its pod object
  is on the node, terminal or not, so a finished step's outputs keep the whole
  build's protection rather than falling to the two-hour TTL.
- **Only the Wait that acknowledged the outcome.** Not a looked-up container
  (an intercept), and not the recovery path that answers a step after a web
  restart: it writes no exit status, so it does not end the pod, and that
  pod is kept until its build ends, as before.

## Scope, and why it stops there

Only a Run's task steps (exact, supervised executions) with no sidecars and no
selected capture.

- **Ordinary builds on the `exec` step runtime are not covered.** Ending
  their pause container ends `fly intercept` into a finished step, which
  operators use to look at what a step left behind. That is an owner's
  ruling, not yet made. A Run's containers already refuse intercept, so a
  Run's task loses nothing.
- **Get, put and check.** An exact resource command's answer is journaled
  inside its pod, and recovery reads it from there.
- **Pods with sidecars.** The pod is Succeeded only once every container has
  ended, so ending `main` alone frees nothing; ending sidecars is the same
  ruling as intercept.
- **A capture-selected task** is already deleted gracefully once its outcome
  is acknowledged, so its seal sees its pod terminate.

## Consequences

- A process a Run task left running in the background dies when the step
  ends, not when the build does.
- The reaper holds the web's exec transport, which only a web on `exec` has.
- The sweeper's rule is not limited to Run tasks. Any step pod that is
  terminal while its object is kept -- a `job` step runtime pod after its
  Job finished, a capture-selected pod until its delete completes, an
  evicted pod until it is collected -- now keeps its step directory until the
  pod object is deleted, at its build's end, instead of ageing from the last
  pass that saw it running.
- Web and daemon versions can skew. A new web with an old artifact daemon
  ends a finished step's pod while the daemon still spares only running
  pods, so that step's directory ages by the two-hour TTL from the end of the
  step; a build that reads it later than that loses it. Upgrade the daemon
  with or before web.
- Kubernetes' terminated-pod garbage collector
  (`--terminated-pod-gc-threshold`, 12500 by default) may delete terminal
  pods before their build ends on a cluster that keeps many. That risk
  existed for every terminal step pod already; this decision makes more
  pods terminal while their builds run. A pod so collected takes its exit
  status with it, and a restarted web then recovers the step from the node's
  ledger rather than from the annotation.

## Known limits and follow-ups

- A Run task recovered across a web restart (the recovery path writes no
  exit status) is not ended and reserves its requests until its build ends.
  Ending it there is a follow-up.
- Ordinary builds, pods with sidecars, and get/put/check wait for the
  owner's ruling on `fly intercept` into a finished step.
