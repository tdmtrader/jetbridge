@run-kubelet
Feature: A finished Run task reserves nothing

  Run only by hack/test-run-kubelet, against the single disposable K3s node it
  creates. Kubernetes counts a Pod's requests until it is Succeeded or Failed,
  so a finished task whose pause Pod kept sleeping held its CPU until its build
  ended. The task's pause container now ends once its outcome is the node's and
  its exit status is on the Pod; the Pod object stays until the build ends.

  Scenario: Two Run tasks too large to share the node run one after the other
    Given a Run on a disposable kubelet
    When two tasks of the Run each request more than half the node's allocatable CPU, one after the other
    Then both succeed on the node, the first task's Pod Succeeded with its exit status while the second runs
