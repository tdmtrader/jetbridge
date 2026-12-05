package jetbridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/concourse/concourse/hangar/output"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// sessionPod is a live session pod: running, its main container never
// restarted, started ago ago, with the resourceVersion the fake API never
// gives one.
func sessionPod(name string, ago time.Duration) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-ns", UID: types.UID("uid-" + name), ResourceVersion: "1"},
		Spec: corev1.PodSpec{NodeName: "node-1", RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{Name: mainContainerName}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, StartTime: &metav1.Time{Time: time.Now().Add(-ago)},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: mainContainerName, ContainerID: "containerd://main-1",
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}}},
	}
}

// testedPodPatches makes the fake API answer a pod's JSON patch as the API
// server does. The fake applies a patch's test operations but answers a
// failed one with a bare error and never moves a resourceVersion, so a
// caller's handling of "the pod changed under my patch" cannot be seen
// against it. Here a test that fails is answered 422, as the API server
// answers it, and a patch that lands moves the resourceVersion on. It
// returns the count of patches that landed.
func testedPodPatches(t *testing.T, clientset *fake.Clientset) *int {
	t.Helper()
	pods := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	landed := 0
	clientset.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		patch := action.(k8stesting.PatchAction)
		stored, err := clientset.Tracker().Get(pods, patch.GetNamespace(), patch.GetName())
		if err != nil {
			return true, nil, err
		}
		pod := stored.(*corev1.Pod).DeepCopy()
		var operations []struct {
			Op    string          `json:"op"`
			Path  string          `json:"path"`
			Value json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal(patch.GetPatch(), &operations); err != nil {
			return true, nil, err
		}
		refused := func(why string) (bool, k8sruntime.Object, error) {
			return true, nil, apierrors.NewGenericServerResponse(http.StatusUnprocessableEntity, "patch", schema.GroupResource{Resource: "pods"}, pod.Name, why, 0, false)
		}
		for _, operation := range operations {
			var text string
			_ = json.Unmarshal(operation.Value, &text)
			switch {
			case operation.Op == "test" && operation.Path == "/metadata/uid":
				if text != string(pod.UID) {
					return refused("testing value /metadata/uid failed")
				}
			case operation.Op == "test" && operation.Path == "/metadata/resourceVersion":
				if text != pod.ResourceVersion {
					return refused("testing value /metadata/resourceVersion failed")
				}
			case operation.Op == "add" && operation.Path == "/spec/activeDeadlineSeconds":
				var seconds int64
				if err := json.Unmarshal(operation.Value, &seconds); err != nil {
					return true, nil, err
				}
				if current := pod.Spec.ActiveDeadlineSeconds; current != nil && seconds > *current {
					return refused("spec.activeDeadlineSeconds: must be less than or equal to previous value")
				}
				pod.Spec.ActiveDeadlineSeconds = &seconds
			default:
				t.Errorf("an unexpected patch operation: %s %s", operation.Op, operation.Path)
			}
		}
		version, _ := strconv.Atoi(pod.ResourceVersion)
		pod.ResourceVersion = strconv.Itoa(version + 1)
		if err := clientset.Tracker().Update(pods, pod, pod.Namespace); err != nil {
			return true, nil, err
		}
		landed++
		return true, pod, nil
	})
	return &landed
}

// writePod is another writer changing the pod: its kubelet's status write, or
// a stop. The resourceVersion moves on, as the API server moves it.
func writePod(t *testing.T, clientset *fake.Clientset, name string, change func(*corev1.Pod)) {
	t.Helper()
	pods := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	stored, err := clientset.Tracker().Get(pods, "test-ns", name)
	if err != nil {
		t.Fatal(err)
	}
	pod := stored.(*corev1.Pod).DeepCopy()
	change(pod)
	version, _ := strconv.Atoi(pod.ResourceVersion)
	pod.ResourceVersion = strconv.Itoa(version + 1)
	if err := clientset.Tracker().Update(pods, pod, "test-ns"); err != nil {
		t.Fatal(err)
	}
}

func quickSessionDeadlineRetries(t *testing.T) {
	t.Helper()
	previous := sessionDeadlineRetryPause
	sessionDeadlineRetryPause = time.Millisecond
	t.Cleanup(func() { sessionDeadlineRetryPause = previous })
}

func storedDeadline(t *testing.T, clientset *fake.Clientset, name string) *int64 {
	t.Helper()
	pod, err := clientset.CoreV1().Pods("test-ns").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return pod.Spec.ActiveDeadlineSeconds
}

// A pod that has just started its command is written to by its kubelet, and
// each write moves its resourceVersion. The deadline's patch is tested
// against the pod that was read, so such a write refuses it; the caller has
// spent a one-use claim by then, so the patch is tried again on a fresh read.
func TestTheSessionDeadlineIsInstalledOnAPodThatChangedUnderItsPatch(t *testing.T) {
	quickSessionDeadlineRetries(t)
	read := sessionPod("session", 10*time.Second)
	clientset := fake.NewSimpleClientset(read.DeepCopy())
	landed := testedPodPatches(t, clientset)
	source := NewOutputSource(clientset, NewConfig("test-ns", ""), nil)
	// The kubelet writes the pod's status after it was read.
	writePod(t, clientset, "session", func(pod *corev1.Pod) { pod.Status.PodIP = "10.0.0.7" })

	patched, seconds, deadline, err := source.installSessionDeadline(context.Background(), read, time.Minute)
	if err != nil {
		t.Fatalf("one status write cost the session its deadline: %v", err)
	}
	if seconds != 60 || !deadline.Equal(read.Status.StartTime.Add(time.Minute)) {
		t.Fatalf("the session is held to %ds until %s", seconds, deadline)
	}
	if stored := storedDeadline(t, clientset, "session"); stored == nil || *stored != 60 || *landed != 1 {
		t.Fatalf("the pod's deadline is %v after %d patches", deref(stored), *landed)
	}
	if patched.Status.PodIP != "10.0.0.7" || patched.ResourceVersion != "3" {
		t.Fatalf("the pod returned is not the pod as patched: version %s", patched.ResourceVersion)
	}
}

// The retry is bounded: a pod written to under every attempt fails the
// install, naming why, and holds no deadline.
func TestTheSessionDeadlineGivesUpOnAPodThatNeverStopsChanging(t *testing.T) {
	quickSessionDeadlineRetries(t)
	read := sessionPod("session", 10*time.Second)
	clientset := fake.NewSimpleClientset(read.DeepCopy())
	landed := testedPodPatches(t, clientset)
	attempts := 0
	clientset.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		attempts++
		writePod(t, clientset, "session", func(pod *corev1.Pod) { pod.Status.Message = strconv.Itoa(attempts) })
		return false, nil, nil
	})
	source := NewOutputSource(clientset, NewConfig("test-ns", ""), nil)

	_, _, _, err := source.installSessionDeadline(context.Background(), read, time.Minute)
	if !errors.Is(err, output.ErrConflict) {
		t.Fatalf("a pod that never stopped changing: %v", err)
	}
	if attempts != sessionDeadlineAttempts || *landed != 0 || storedDeadline(t, clientset, "session") != nil {
		t.Fatalf("%d attempts, %d patches landed, deadline %v", attempts, *landed, deref(storedDeadline(t, clientset, "session")))
	}
}

// A retry reads the pod by name, and a name can be another pod by then, or
// the same pod no longer live. Neither is given a deadline.
func TestTheSessionDeadlineIsNeverInstalledOnAnotherPodOrADyingOne(t *testing.T) {
	quickSessionDeadlineRetries(t)
	terminating := metav1.Now()
	for name, change := range map[string]func(*corev1.Pod){
		"a pod replaced under the name": func(pod *corev1.Pod) { pod.UID = "uid-replacement" },
		"a pod now terminating":         func(pod *corev1.Pod) { pod.DeletionTimestamp = &terminating },
		"a restarted container": func(pod *corev1.Pod) {
			pod.Status.ContainerStatuses[0].RestartCount = 1
		},
	} {
		t.Run(name, func(t *testing.T) {
			read := sessionPod("session", 10*time.Second)
			clientset := fake.NewSimpleClientset(read.DeepCopy())
			landed := testedPodPatches(t, clientset)
			source := NewOutputSource(clientset, NewConfig("test-ns", ""), nil)
			writePod(t, clientset, "session", change)

			_, _, _, err := source.installSessionDeadline(context.Background(), read, time.Minute)
			if !errors.Is(err, output.ErrInvalidIdentity) && !errors.Is(err, output.ErrUnresolved) {
				t.Fatalf("the install answered %v", err)
			}
			if *landed != 0 || storedDeadline(t, clientset, "session") != nil {
				t.Fatalf("a deadline was installed: %d patches, %v", *landed, deref(storedDeadline(t, clientset, "session")))
			}
		})
	}
}

// A deadline tighter than the session's is kept, whether the pod had it when
// it was read or gained it under the patch (a stop cuts a pod's deadline to
// now): it is never raised, and the session is held to it.
func TestTheSessionDeadlineNeverRaisesATighterOne(t *testing.T) {
	quickSessionDeadlineRetries(t)
	tighter := int64(30)
	t.Run("already on the pod", func(t *testing.T) {
		read := sessionPod("session", 10*time.Second)
		read.Spec.ActiveDeadlineSeconds = &tighter
		clientset := fake.NewSimpleClientset(read.DeepCopy())
		landed := testedPodPatches(t, clientset)
		source := NewOutputSource(clientset, NewConfig("test-ns", ""), nil)
		_, seconds, deadline, err := source.installSessionDeadline(context.Background(), read, time.Minute)
		if err != nil || seconds != 30 || !deadline.Equal(read.Status.StartTime.Add(30*time.Second)) || *landed != 0 {
			t.Fatalf("held to %ds until %s after %d patches: %v", seconds, deadline, *landed, err)
		}
	})
	t.Run("set under the patch", func(t *testing.T) {
		read := sessionPod("session", 10*time.Second)
		clientset := fake.NewSimpleClientset(read.DeepCopy())
		landed := testedPodPatches(t, clientset)
		source := NewOutputSource(clientset, NewConfig("test-ns", ""), nil)
		writePod(t, clientset, "session", func(pod *corev1.Pod) { pod.Spec.ActiveDeadlineSeconds = &tighter })
		_, seconds, _, err := source.installSessionDeadline(context.Background(), read, time.Minute)
		if err != nil || seconds != 30 || *landed != 0 {
			t.Fatalf("held to %ds after %d patches: %v", seconds, *landed, err)
		}
		if stored := storedDeadline(t, clientset, "session"); stored == nil || *stored != 30 {
			t.Fatalf("the tighter deadline became %v", deref(stored))
		}
	})
}

// A lifetime already spent is refused before anything is patched, and a
// failure that is not the pod changing is not retried.
func TestTheSessionDeadlineRefusesASpentLifetimeAndDoesNotRetryOtherFailures(t *testing.T) {
	quickSessionDeadlineRetries(t)
	read := sessionPod("session", 2*time.Minute)
	clientset := fake.NewSimpleClientset(read.DeepCopy())
	landed := testedPodPatches(t, clientset)
	source := NewOutputSource(clientset, NewConfig("test-ns", ""), nil)
	if _, _, _, err := source.installSessionDeadline(context.Background(), read, time.Minute); !errors.Is(err, output.ErrConflict) || *landed != 0 {
		t.Fatalf("a spent lifetime: %v after %d patches", err, *landed)
	}

	read = sessionPod("forbidden", 10*time.Second)
	clientset = fake.NewSimpleClientset(read.DeepCopy())
	attempts := 0
	clientset.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		attempts++
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "forbidden", errors.New("no patch verb"))
	})
	source = NewOutputSource(clientset, NewConfig("test-ns", ""), nil)
	if _, _, _, err := source.installSessionDeadline(context.Background(), read, time.Minute); !apierrors.IsForbidden(err) || attempts != 1 {
		t.Fatalf("a forbidden patch: %v after %d attempts", err, attempts)
	}
}
