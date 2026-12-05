package jetbridge

// A node that was given notice of its preemption says so on its Node object:
// the artifact daemon's annotation, or the cloud's termination taint. A step
// pod lost on such a node was preempted, whatever the pod itself shows took
// it, and no repeat is placed on a node that is being terminated.

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
)

func noticedNode(name string, at time.Time) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        name,
		Annotations: map[string]string{preemptionAnnotation: at.UTC().Format(time.RFC3339)},
	}}
}

func taintedNode(name, key string, effect corev1.TaintEffect) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{{Key: key, Effect: effect}}},
	}
}

// deleteStepJobPodOn runs a step Job whose pod, on node-1, is deleted while
// its command runs, with node on the cluster.
func deleteStepJobPodOn(t *testing.T, node *corev1.Node) (runtime.ProcessResult, error) {
	t.Helper()
	clientset := fake.NewSimpleClientset()
	if node != nil {
		if _, err := clientset.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	watching := make(chan struct{})
	var once sync.Once
	clientset.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		watcher, err := clientset.Tracker().Watch(action.GetResource(), action.GetNamespace(), action.(k8stesting.WatchActionImpl).ListOptions)
		if err != nil {
			return false, nil, err
		}
		once.Do(func() { close(watching) })
		return true, watcher, nil
	})
	return waitOnStepJob(t, clientset, func(name string) *corev1.Pod {
		pod := terminatedJobPod(name, 0)
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
			Name: mainContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}}
		return pod
	}, func(podName string) {
		<-watching
		_ = clientset.CoreV1().Pods("test-ns").Delete(context.Background(), podName, metav1.DeleteOptions{})
	})
}

func TestAPodDeletedOnANodeTheDaemonMarkedWithAPreemptionNoticeWasPreempted(t *testing.T) {
	result, err := deleteStepJobPodOn(t, noticedNode("node-1", time.Now().Add(-20*time.Second)))
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionPreempted, Pod: "p-j-b1-task-stephand-abcde", Node: "node-1", CommandStarted: true,
	})
	if want := "node node-1 had notice of its preemption"; !contains(err.Error(), want) {
		t.Errorf("error = %q, want it to say %q", err, want)
	}
}

func TestAPodDeletedOnANodeThatCarriesTheTerminationTaintWasPreempted(t *testing.T) {
	result, err := deleteStepJobPodOn(t, taintedNode("node-1", "cloud.google.com/impending-node-termination", corev1.TaintEffectNoSchedule))
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionPreempted, Pod: "p-j-b1-task-stephand-abcde", Node: "node-1", CommandStarted: true,
	})
}

func TestAPodEndedByNodeShutdownOnANoticedNodeWasPreempted(t *testing.T) {
	clientset := fake.NewSimpleClientset()
	if _, err := clientset.CoreV1().Nodes().Create(context.Background(), noticedNode("node-1", time.Now()), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	result, err := waitOnStepJob(t, clientset, func(name string) *corev1.Pod {
		pod := terminatedJobPod(name, 143)
		pod.Status.Reason = "Terminated"
		return pod
	}, nil)
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionPreempted, Pod: "p-j-b1-task-stephand-abcde", Node: "node-1", CommandStarted: true,
	})
}

// A node keeps its name across a preemption on some clouds, and a notice left
// on a Node object that outlived its machine says nothing of a later loss.
func TestANoticeOlderThanItsValidityUpgradesNothing(t *testing.T) {
	result, err := deleteStepJobPodOn(t, noticedNode("node-1", time.Now().Add(-2*preemptionNoticeValidity)))
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionPodDeleted, Pod: "p-j-b1-task-stephand-abcde", Node: "node-1", CommandStarted: true,
	})
}

// A clock that runs ahead, or a hand that wrote a far date, does not make a
// notice last longer than its validity.
func TestANoticeDatedInTheFutureIsNotBelieved(t *testing.T) {
	result, err := deleteStepJobPodOn(t, noticedNode("node-1", time.Now().Add(24*time.Hour)))
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionPodDeleted, Pod: "p-j-b1-task-stephand-abcde", Node: "node-1", CommandStarted: true,
	})
}

// A node that is merely unreachable or not ready may come back: its pods were
// not preempted.
func TestAPodDeletedOnAnUnreachableNodeWasNotPreempted(t *testing.T) {
	result, err := deleteStepJobPodOn(t, taintedNode("node-1", "node.kubernetes.io/unreachable", corev1.TaintEffectNoExecute))
	wantInterruption(t, result, err, runtime.Interruption{
		Reason: runtime.InterruptionPodDeleted, Pod: "p-j-b1-task-stephand-abcde", Node: "node-1", CommandStarted: true,
	})
}

func TestARepeatIsKeptOffANodeThatIsBeingTerminated(t *testing.T) {
	ready := func(name string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	unready := func(node *corev1.Node) *corev1.Node {
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
		return node
	}
	readyAgain := func(node *corev1.Node) *corev1.Node {
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
		return node
	}
	for _, tc := range []struct {
		name     string
		nodes    []*corev1.Node
		wantOff  []string
		wantErr  bool
		lostNode string
	}{
		{
			name:     "a node with a preemption notice is kept off beside the lost one",
			nodes:    []*corev1.Node{ready("node-1"), noticedNode("node-2", time.Now()), ready("node-3")},
			lostNode: "node-1", wantOff: []string{"node-1", "node-2"},
		},
		{
			name: "so is one that carries the cloud's termination taint, or is unreachable",
			nodes: []*corev1.Node{ready("node-1"),
				taintedNode("node-2", "cloud.google.com/impending-node-termination", corev1.TaintEffectNoSchedule),
				unready(taintedNode("node-3", "node.kubernetes.io/unreachable", corev1.TaintEffectNoExecute)), ready("node-4")},
			lostNode: "node-1", wantOff: []string{"node-1", "node-2", "node-3"},
		},
		{
			name:     "a node being terminated is not another node that can take the repeat: the lost node, back and ready, is let take it",
			nodes:    []*corev1.Node{ready("node-1"), noticedNode("node-2", time.Now())},
			lostNode: "node-1", wantOff: []string{"node-2"},
		},
		{
			// The node controller lifts its taint a moment after the node
			// reports Ready. Such a node took repeats before notices were
			// read, and still does.
			name: "a node that is Ready again under a taint not yet lifted can take the repeat",
			nodes: []*corev1.Node{ready("node-1"),
				readyAgain(taintedNode("node-2", "node.kubernetes.io/not-ready", corev1.TaintEffectNoExecute))},
			lostNode: "node-1", wantOff: []string{"node-1"},
		},
		{
			name: "and is the only candidate without the repeat being refused",
			nodes: []*corev1.Node{noticedNode("node-1", time.Now()),
				readyAgain(taintedNode("node-2", "node.kubernetes.io/unreachable", corev1.TaintEffectNoExecute))},
			lostNode: "node-1", wantOff: []string{"node-1"},
		},
		{
			name:     "with only nodes being terminated, the repeat is not started",
			nodes:    []*corev1.Node{noticedNode("node-1", time.Now()), noticedNode("node-2", time.Now())},
			lostNode: "node-1", wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset()
			for _, node := range tc.nodes {
				if _, err := clientset.CoreV1().Nodes().Create(context.Background(), node, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			container := jobRuntimeContainer(t, clientset, db.ContainerTypeTask, runtime.ContainerSpec{
				Dir: "/tmp/build/task", Repeat: &runtime.Repeat{Number: 1, ID: "r1", LostNodes: []string{tc.lostNode}},
			})
			off, err := container.nodesToKeepOff(context.Background(), lagertest.NewTestLogger("keep-off"))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("nodesToKeepOff = %v, nil; want the repeat not started", off)
				}
				return
			}
			if err != nil {
				t.Fatalf("nodesToKeepOff: %v", err)
			}
			slices.Sort(off)
			if !slices.Equal(off, tc.wantOff) {
				t.Fatalf("kept off %v, want %v", off, tc.wantOff)
			}
		})
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
