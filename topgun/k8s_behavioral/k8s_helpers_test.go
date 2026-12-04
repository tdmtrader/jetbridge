package behavioral_test

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ---------------------------------------------------------------------
// Pod spec inspection helpers
// ---------------------------------------------------------------------

// mainContainer returns the first container from the pod spec.
func mainContainer(pod *corev1.Pod) corev1.Container {
	GinkgoHelper()
	Expect(pod.Spec.Containers).ToNot(BeEmpty(), "pod should have at least one container")
	return pod.Spec.Containers[0]
}

// podImage returns the image of the main container.
func podImage(pod *corev1.Pod) string {
	return mainContainer(pod).Image
}

// podCPULimit returns the CPU limit of the main container, or nil if unset.
func podCPULimit(pod *corev1.Pod) *resource.Quantity {
	c := mainContainer(pod)
	if cpu, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
		return &cpu
	}
	return nil
}

// podMemoryLimit returns the memory limit of the main container, or nil if unset.
func podMemoryLimit(pod *corev1.Pod) *resource.Quantity {
	c := mainContainer(pod)
	if mem, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
		return &mem
	}
	return nil
}

// podIsPrivileged returns true if the main container has Privileged=true.
func podIsPrivileged(pod *corev1.Pod) bool {
	c := mainContainer(pod)
	if c.SecurityContext == nil {
		return false
	}
	if c.SecurityContext.Privileged == nil {
		return false
	}
	return *c.SecurityContext.Privileged
}

// podServiceAccount returns the ServiceAccountName from the pod spec.
func podServiceAccount(pod *corev1.Pod) string {
	return pod.Spec.ServiceAccountName
}

// ---------------------------------------------------------------------
// Build-to-pod correlation
// ---------------------------------------------------------------------

// findConcoursePodsForWorker returns pods labeled with the concourse
// worker label for the current pipeline. Scoped by pipeline to avoid
// listing pods from other tests running in the same namespace.
func findConcoursePodsForWorker() []corev1.Pod {
	selector := fmt.Sprintf("concourse.ci/worker,concourse.ci/pipeline=%s", pipelineName)
	return getPods(selector)
}

// waitForConcoursePodsAtLeast waits until at least n pods exist for
// the current pipeline, then returns all matching pods. Filters by
// pipeline label to avoid cross-pipeline interference.
func waitForConcoursePodsAtLeast(n int) []corev1.Pod {
	GinkgoHelper()
	var pods []corev1.Pod
	selector := fmt.Sprintf("concourse.ci/worker,concourse.ci/pipeline=%s", pipelineName)
	Eventually(func() int {
		pods = getPods(selector)
		return len(pods)
	}, 2*time.Minute, time.Second).Should(BeNumerically(">=", n),
		fmt.Sprintf("expected at least %d concourse pods for pipeline %q", n, pipelineName),
	)
	return pods
}

// waitForNoConcourseWorkloadPods waits until no pods with the concourse
// worker label exist for the current pipeline (GC has cleaned them up).
func waitForNoConcourseWorkloadPods() {
	GinkgoHelper()
	Eventually(func() int {
		return len(findConcoursePodsForWorker())
	}, 3*time.Minute, time.Second).Should(Equal(0),
		fmt.Sprintf("expected all concourse workload pods for pipeline %q to be cleaned up", pipelineName),
	)
}

// cleanupPodsWithLabel deletes all pods matching the label selector.
func cleanupPodsWithLabel(labelSelector string) {
	err := kubeClient.CoreV1().Pods(config.Namespace).DeleteCollection(
		context.Background(),
		metav1.DeleteOptions{},
		metav1.ListOptions{LabelSelector: labelSelector},
	)
	Expect(err).ToNot(HaveOccurred())
}

// ---------------------------------------------------------------------
// Pod cleanup helpers
// ---------------------------------------------------------------------

// waitForPodCleanupByPipeline waits until no active workload pods exist
// that were created for the current pipeline. This is stricter than
// waitForNoConcourseWorkloadPods because it filters by pipeline label.
func waitForPodCleanupByPipeline() {
	GinkgoHelper()
	Eventually(func() int {
		selector := fmt.Sprintf("concourse.ci/worker,concourse.ci/pipeline=%s,concourse.ci/type!=check", pipelineName)
		pods, err := kubeClient.CoreV1().Pods(config.Namespace).List(
			context.Background(),
			metav1.ListOptions{LabelSelector: selector},
		)
		if err != nil {
			return -1
		}
		count := 0
		for _, p := range pods.Items {
			if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
				count++
			}
		}
		return count
	}, 3*time.Minute, time.Second).Should(Equal(0),
		fmt.Sprintf("expected all workload pods for pipeline %q to be cleaned up (excludes check pods)", pipelineName),
	)
}

// ---------------------------------------------------------------------
// Assertion helpers (new for behavioral suite)
// ---------------------------------------------------------------------

// assertContainerCount asserts that the pod has exactly the expected
// number of containers.
func assertContainerCount(pod *corev1.Pod, expected int) {
	GinkgoHelper()
	Expect(pod.Spec.Containers).To(HaveLen(expected),
		fmt.Sprintf("expected pod %q to have %d containers, got %d",
			pod.Name, expected, len(pod.Spec.Containers)),
	)
}

// assertPodHasLabel asserts that the pod has the given label key with
// the expected value.
func assertPodHasLabel(pod *corev1.Pod, key, value string) {
	GinkgoHelper()
	Expect(pod.Labels).To(HaveKeyWithValue(key, value),
		fmt.Sprintf("expected pod %q to have label %s=%s", pod.Name, key, value),
	)
}

// assertNoResourceLimits asserts that the main container of the pod
// has no resource limits set.
func assertNoResourceLimits(pod *corev1.Pod) {
	GinkgoHelper()
	c := mainContainer(pod)
	Expect(c.Resources.Limits).To(BeEmpty(),
		fmt.Sprintf("expected pod %q to have no resource limits, got %v", pod.Name, c.Resources.Limits),
	)
}

// assertPodCleanupForPipeline is a standard post-build assertion that waits
// for all active concourse workload pods for the current pipeline to reach 0.
func assertPodCleanupForPipeline() {
	GinkgoHelper()
	waitForPodCleanupByPipeline()
}

// containerByName finds a container by name within the pod spec.
// Returns nil if no container with the given name exists.
func containerByName(pod *corev1.Pod, name string) *corev1.Container {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == name {
			return &pod.Spec.Containers[i]
		}
	}
	return nil
}
