@live-kubernetes
Feature: A step whose pod is lost is run again in place

  Run from live-node-loss/ only, never by CI: see that manifest for why and
  for what includes it. A job's build of one step is run by the production
  engine against the real cluster: the step factory decides what is
  repeated, the build's delegates write its log, and the build is finished
  as the web finishes it (docs/adr/0015, docs/adr/0016). The scenario takes
  away the pod the build made, in its own namespace, and touches no node.
  The kubelet says what became of each pod; no status is supplied.

  A pod removed with no grace is what the loss of a node leaves once the pod
  garbage collector has removed the node's pods: the pod is gone from the API
  while the build still waits on its command. A pod deleted with its grace is
  what a drain leaves. No node is stopped here, and no repeat reads an input
  from another node: those need a node the tier may dispose of
  (kubelet/.brine) and the cross-node artifact fixture (live-multinode/.brine).

  Scenario Outline: A task whose pod is lost while its command runs is run again and the build succeeds
    Given a job's build whose task runs on Kubernetes
    When the task's pod is "<lost>" while its command runs
    Then the build ends "succeeded"
    And the step's log says "was lost: it was deleted on node"
    And the step's log says "its command had started; preparing to run the step again (repeat 1 of 2)"
    And the step's log says "running the step again on another node (repeat 1 of 2)"
    And the step's log says 1 times that the step is running again
    And the command was started 2 times
    And the step had 2 pods, one after the other and each repeat's carrying its number
    And the command finished 1 times
    And each repeat's pod kept off the nodes that lost a pod before it, where another node could take it
    And 0 automatic reruns of the build were started

    Examples:
      | lost                   |
      | removed with no grace  |
      | deleted with its grace |

  # Two repeats are the step's budget: three runs. The build then ends
  # errored by the interruption alone, and a job's build is rerun.
  Scenario: A task that loses its pod on every run ends its build errored, and the build is rerun
    Given a job's build whose task runs on Kubernetes
    When the task's pod is removed with no grace every time its command runs
    Then the build ends "errored"
    And the step's log says "running the step again on another node (repeat 2 of 2)"
    And the build's errors say "the step was run 3 times and lost its pod each time"
    And the build's errors say "it is not run again"
    And the command was started 3 times
    And the step had 3 pods, one after the other and each repeat's carrying its number
    And the command finished 0 times
    And each repeat's pod kept off the nodes that lost a pod before it, where another node could take it
    And the build's errors say "was started automatically with the same inputs (automatic rerun 1 of 2)"
    And 1 automatic reruns of the build were started

  # A put is repeated like any other step. The time resource's put is over
  # as soon as it starts, so its pod is taken as soon as it is on a node,
  # before its container runs: the web meets the loss while it waits for the
  # pod or just after it exec'd, and in neither case takes the put for
  # finished. What is shown is that the production step factory repeats a
  # put and that the build publishes once. A put lost while it is pushing to
  # something that keeps what was pushed is not covered here.
  Scenario: A put whose pod is lost as it starts is run again and publishes once
    Given a job's build whose put of the actual time resource runs on Kubernetes
    When the put's pod is removed with no grace as soon as it is on a node
    Then the build ends "succeeded"
    And the step's log says "was lost: it was deleted on node"
    And the step's log says "running the step again on another node (repeat 1 of 2)"
    And the step had 2 pods, one after the other and each repeat's carrying its number
    And each repeat's pod kept off the nodes that lost a pod before it, where another node could take it
    And the put published one version, in the one run that finished
    And 0 automatic reruns of the build were started

  # The pod of a node that stopped answering stays in the API, being deleted
  # and not terminal: nothing confirms its containers ended. Here a sidecar
  # that ignores TERM holds the pod in that state under a real kubelet, for
  # longer than the two minutes a repeat waits. The interruption is not taken
  # as proof that the pod is dead: the pod is not forced away, nothing is run
  # beside it, and the build is not rerun beside it either.
  Scenario: A task whose pod is being deleted and does not end is not run again beside it
    Given a job's build whose task runs on Kubernetes beside a sidecar that does not end when its pod is deleted
    When the task's pod is deleted while its command runs and does not end
    Then the build ends "errored"
    And the step's log says "its command had started; preparing to run the step again (repeat 1 of 2)"
    And the step's log says 0 times that the step is running again
    And the build's errors say "the step was not run again"
    And the build's errors say "has not ended and has not left the API after 2m0s"
    And the build's errors say "the node may still be running the command, so the pod is left as it is and nothing is run beside it"
    And the command was started 1 times
    And the pod that is being deleted is left as it was, and no other pod was made for the task
    And the build's errors say "it is not rerun automatically: a step's lost run could not be shown to have ended"
    And 0 automatic reruns of the build were started
