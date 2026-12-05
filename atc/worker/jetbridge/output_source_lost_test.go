package jetbridge_test

import (
	"context"
	"time"

	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/atc/worker/jetbridge"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

// What Kubernetes shows of an exact execution's pods, for the web that must
// decide whether the execution is lost (ADR-0017).
var _ = Describe("The pods of an exact execution whose outcome is unresolved", func() {
	const namespace, handle = "steps", "the-handle"

	node := func(uid string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "spot-1", UID: types.UID(uid)}}
	}
	pod := func(name, uid string, phase corev1.PodPhase) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID(uid),
				Labels: map[string]string{"concourse.ci/handle": handle}},
			Spec:   corev1.PodSpec{NodeName: "spot-1"},
			Status: corev1.PodStatus{Phase: phase},
		}
	}
	observe := func(started string, objects ...k8sruntime.Object) runtime.ExecutionPods {
		GinkgoHelper()
		source := jetbridge.NewOutputSource(fake.NewSimpleClientset(objects...), jetbridge.Config{Namespace: namespace}, nil)
		observed, err := source.ExecutionPods(context.Background(), handle, "spot-1", "node-uid", "")
		if started != "" {
			observed, err = source.ExecutionPods(context.Background(), handle, "spot-1", "node-uid", "pod-uid")
		}
		Expect(err).NotTo(HaveOccurred())
		return observed
	}

	It("is dead when the pod the start names has left the API, and says the node was lost when its Node object is gone", func() {
		observed := observe("pod-uid")
		Expect(observed.Dead).To(BeTrue())
		Expect(observed.NodeGone).To(BeTrue())
		Expect(observed.Interruption).To(Equal(runtime.Interruption{Reason: runtime.InterruptionNodeLost, Pod: handle, Node: "spot-1"}))
	})

	It("is dead when the pod the start names is terminal, on a node that still exists", func() {
		observed := observe("pod-uid", node("node-uid"), pod("the-handle", "pod-uid", corev1.PodFailed))
		Expect(observed.Dead).To(BeTrue())
		Expect(observed.NodeGone).To(BeFalse())
		Expect(observed.Interruption.Pod).To(Equal("the-handle"))
	})

	It("is not dead and not taken while the pod the start names simply runs", func() {
		observed := observe("pod-uid", node("node-uid"), pod("the-handle", "pod-uid", corev1.PodRunning))
		Expect(observed.Dead).To(BeFalse())
		Expect(observed.Taken).To(BeFalse())
	})

	It("is not dead but taken while the pod is being deleted and has not gone: stuck terminating is not dead", func() {
		stuck := pod("the-handle", "pod-uid", corev1.PodRunning)
		deleted := metav1.NewTime(time.Now())
		stuck.DeletionTimestamp = &deleted
		stuck.Finalizers = []string{"kubernetes"}
		observed := observe("pod-uid", node("node-uid"), stuck)
		Expect(observed.Dead).To(BeFalse())
		Expect(observed.Taken).To(BeTrue())
	})

	It("does not take a Node object that is gone for proof that a running pod is dead", func() {
		observed := observe("pod-uid", pod("the-handle", "pod-uid", corev1.PodRunning))
		Expect(observed.NodeGone).To(BeTrue())
		Expect(observed.Dead).To(BeFalse())
	})

	It("says the node is gone when its name belongs to another node now", func() {
		observed := observe("pod-uid", node("another-uid"))
		Expect(observed.NodeGone).To(BeTrue())
	})

	It("looks only at the pod the start names: a pause pod a later web made under the handle runs nothing", func() {
		observed := observe("pod-uid", node("node-uid"), pod("the-handle", "a-later-pod", corev1.PodRunning))
		Expect(observed.Dead).To(BeTrue())
	})

	It("with no start retained, is dead only when every pod of the step is", func() {
		observed := observe("", node("node-uid"), pod("first", "one", corev1.PodFailed), pod("second", "two", corev1.PodRunning))
		Expect(observed.Dead).To(BeFalse())
		observed = observe("", node("node-uid"), pod("first", "one", corev1.PodFailed), pod("second", "two", corev1.PodSucceeded))
		Expect(observed.Dead).To(BeTrue())
	})

	It("removes nothing", func() {
		client := fake.NewSimpleClientset(node("node-uid"), pod("the-handle", "pod-uid", corev1.PodFailed))
		source := jetbridge.NewOutputSource(client, jetbridge.Config{Namespace: namespace}, nil)
		_, err := source.ExecutionPods(context.Background(), handle, "spot-1", "node-uid", "pod-uid")
		Expect(err).NotTo(HaveOccurred())
		for _, action := range client.Actions() {
			Expect(action.GetVerb()).To(BeElementOf("get", "list"))
		}
	})
})
