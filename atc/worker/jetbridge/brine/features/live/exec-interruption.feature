@RF-15 @live-kubernetes
Feature: A broken exec stream gets a real pod diagnosis

  `steps/live_exec.go`'s `interrupt()` cuts the owned TLS route under a
  running exec (`liveExecutionRoute` in steps/live_kubernetes.go closes only
  the connections it owns). An error stream that closes without any bytes is
  not an exit 0 (exec_status.go): the step fails, and the pod is asked what
  happened to it so the failure names the real cause.

  # Also assert the runtime never creates or execs again after output. The
  # defensive upgrade-error-after-output combination is a pure policy test,
  # not a manufactured error returned by this real transport.

  # The severed stream is held open, so it never ends on its own: the
  # runtime's watch on the pod ends the wait once the pod is deleted, and the
  # step is an interruption (pod_deleted, command started), not a transport
  # error diagnosed after the fact. Which sign of the deletion the watch saw
  # first -- being deleted, deleted, gone -- decides the build log's wording,
  # so the typed interruption and the sentence it always states are asserted.
  Scenario: An exec severed by a vanished pod says the pod is gone
    Given a task using Kubernetes
    When its exec connection is cut and its pod "disappears"
    Then the step fails saying "exec in pod"
    And the step fails saying "was lost: it was deleted"
    And the step was interrupted on the task's actual node after its command started, because its pod was "pod_deleted"

  @RF-01
  Scenario: An interrupted exec reports the container's OOM kill
    Given a task using Kubernetes
    When its exec connection is cut and its pod "runs out of memory"
    Then the step fails saying "exec in pod"
    And the build log shows "Pod Failure Diagnostics"
    And the build log shows "OOMKilled"
    And the build log names the task's actual node
    When the compatibility watcher diagnoses the same OOM-killed pod
    Then the step fails naming "OOMKilled"
    And the step fails naming "exceeded memory limit"
    And the build log explains "Pod Failure Diagnostics"
