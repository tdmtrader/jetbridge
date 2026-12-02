---
status: accepted
date: 2026-12-01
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
  patch that fails leaves the pod running. Run also answers a terminal pod
  carrying the exit status and the owed mark from that status, since it is
  reached when Attach's read of the pod fails.
- **Owed, then retried.** The same patch writes
  `concourse.ci/pause-finish-owed`. A web that dies between the patch and the
  signal leaves a running pod with both, and the reaper's pass sends the
  signal to each such pod it retains. Once the pod is terminal the mark is
  ignored.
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
- The reaper holds the web's exec transport.
- A Run task recovered across a web restart still reserves its requests
  until its build ends.
