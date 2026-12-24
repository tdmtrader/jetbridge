@live-kubernetes @PE-01 @PE-11
Feature: A real container across runs

  Actual previous pod exits supply both terminal phases. The production Run
  call must prepare a fresh unfinished pod with a new API UID. This covers
  pod replacement, not execution of the subsequent resource check command.

  @PE-01 @check-pod-reuse
  Scenario Outline: A finished pod is replaced, not reused
    Given a task using Kubernetes
    And the worker has a previous check pod in phase "<phase>"
    When the check runs again
    Then the check gets a new unfinished pod

    Examples:
      | phase     |
      | Succeeded |
      | Failed    |

  # TERM, a verified 64Mi cgroup OOM, or a bounded 24Mi/16Mi emptyDir eviction
  # stops only the owned pod. Kubelet supplies status; dial requests are unchanged.
  # Preemption metadata is covered by "Replacing a dead pause pod"
  # (pause_pod_replacement_test.go), whose death cases include Failed with
  # DisruptionTarget=PreemptionByScheduler; these real terminal pods verify
  # startup/dial recovery and creation/exec counts.
  # The second-death row delays CREATE delivery until real TERM has completed.
  @pause-recovery
  Scenario Outline: A task spends at most one replacement on a dead pause pod
    Given a task using Kubernetes
    When the pause pod stops "<when>" from "<cause>" before the task can execute
    Then the task reports "<outcome>" after 2 pod creations and <execs> exec attempts

    Examples:
      | when              | cause          | outcome         | execs |
      | before startup    | TERM           | success         | 1     |
      | on the first dial | TERM           | success         | 2     |
      | on both dials     | TERM           | exec failure    | 2     |
      | before startup    | TERM then TERM | startup failure | 0     |

  # OOM and eviction use explicit fixture pods, which Run finds already there.
  # An earlier web may have started the command in such a pod, so only the
  # step's Repeat may run it again. Nothing says an OOM-killed pod was taken,
  # so it carries the reason of a plainly deleted one.
  @pause-recovery
  Scenario Outline: A dead pause pod the task found is not replaced
    Given a task using Kubernetes
    When the pause pod stops "<when>" from "<cause>" before the task can execute
    Then the task is interrupted as "<reason>" showing "<cause>" with no replacement after <execs> exec attempts

    Examples:
      | when              | cause     | reason      | execs |
      | before startup    | OOMKilled | pod_deleted | 0     |
      | on the first dial | OOMKilled | pod_deleted | 1     |
      | before startup    | Evicted   | evicted     | 0     |
      | on the first dial | Evicted   | evicted     | 1     |
