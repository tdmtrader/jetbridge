package main_test

// A step run again after an interruption, a repeat, writes a step directory
// of its own: steps/<handle>.repeat-<id>, a sibling of the first run's
// steps/<handle> (atc/worker/jetbridge/interruption_repeat.go). The web files
// the repeat's outputs under that name and a later step asks for that key
// (atc/worker/jetbridge/repeat_step_directory_test.go, with the same names).
// These tests pin what the daemon does with it.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	daemon "github.com/concourse/concourse/cmd/artifact-daemon"
	"github.com/concourse/concourse/cmd/artifact-daemon/outputplane"
)

// The lost node could not be reached when the repeat was set up, so the lost
// run's directory was never deleted from it; the node came back with its
// disk, and a later step landed on it. The lost run's partial output is still
// under steps/step-handle/out. The step asks for the repeat's key, which this
// node does not hold, so the daemon fetches the repeat's bytes from the node
// the repeat ran on. The lost run's bytes are under a key nobody asks for.
func TestDaemonResolve_ARepeatsOutputOnTheReturnedLostNodeIsTheRepeatsBytes(t *testing.T) {
	write := func(storage, directory, content string) {
		t.Helper()
		out := filepath.Join(storage, "steps", directory, "out")
		if err := os.MkdirAll(out, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(out, "result.txt"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// The node the repeat ran on.
	repeatStorage := t.TempDir()
	write(repeatStorage, "step-handle.repeat-run-1", "the repeat's whole output")
	repeatNode := httptest.NewServer(newDaemonServer(t, lagertest.NewTestLogger("repeat-node"), repeatStorage, "node-2").Handler())
	defer repeatNode.Close()
	repeatHost, repeatPort := splitHostPort(t, repeatNode.Listener.Addr().String())

	// The lost node, back with what the interrupted run left.
	lostStorage := t.TempDir()
	write(lostStorage, "step-handle", "the lost run's partial out")
	lostServer := newDaemonServer(t, lagertest.NewTestLogger("lost-node"), lostStorage, "node-1")
	ready := true
	clientset := fake.NewSimpleClientset(&discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: "artifact-daemon-slice", Namespace: "concourse",
			Labels: map[string]string{discoveryv1.LabelServiceName: "artifact-daemon"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{repeatHost}, Conditions: discoveryv1.EndpointConditions{Ready: &ready}}},
	})
	lostServer.SetPeerResolver(daemon.NewPeerResolver(lagertest.NewTestLogger("lost-node"), clientset, "concourse", "artifact-daemon", repeatPort, "10.0.0.99", nil))
	lostNode := httptest.NewServer(lostServer.Handler())
	defer lostNode.Close()

	dest := destUnder(t, lostStorage, "later-step-input")
	response, err := http.Post(lostNode.URL+"/resolve-batch", "application/json",
		strings.NewReader(`{"items":[`+resolveItem(t, "step-handle.repeat-run-1/out", dest)+`]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("resolving the repeat's key on the returned node: %d: %s", response.StatusCode, body)
	}
	var batch struct {
		Results []resolveResponse `json:"results"`
	}
	if err := json.NewDecoder(response.Body).Decode(&batch); err != nil {
		t.Fatal(err)
	}
	if len(batch.Results) != 1 || batch.Results[0].Status != "ok" || batch.Results[0].Method != "peer" {
		t.Fatalf("the repeat's key resolved as %+v, want one ok result fetched from the peer that holds it", batch.Results)
	}
	got, err := os.ReadFile(filepath.Join(dest, "result.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "the repeat's whole output" {
		t.Errorf("the later step was handed %q, want the repeat's output and never the lost run's", got)
	}
}

// The sweeper spares the directory of a step whose pod is still on the node.
// A repeat's pod carries the step's handle like any other, and writes a
// directory of another name, which the pod's annotation gives.
func TestSweeper_SparesTheStepDirectoryOfARepeatWhosePodIsStillOnTheNode(t *testing.T) {
	storagePath := t.TempDir()
	repeats := expiredStepDir(t, storagePath, "step-handle.repeat-run-1")
	earlier := expiredStepDir(t, storagePath, "step-handle.repeat-run-0")

	client := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "repeat", Namespace: "tasks",
			Labels:      map[string]string{"concourse.ci/handle": "step-handle"},
			Annotations: map[string]string{"concourse.ci/step-directory": "step-handle.repeat-run-1"},
		},
		Spec:   corev1.PodSpec{NodeName: "node-a", Containers: []corev1.Container{{Name: "main"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	})
	pods := outputplane.NewNodePods(client, "tasks", "node-a")
	present, err := pods.Present(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"step-handle", "step-handle.repeat-run-1"} {
		if _, ok := present[name]; !ok {
			t.Errorf("%s is missing from the present step directories %v", name, present)
		}
	}

	sweeper := daemon.NewSweeper(lagertest.NewTestLogger("sweeper"), storagePath, 2*time.Hour, 5*time.Minute, nil)
	sweeper.SetStepPods(pods)
	sweeper.SweepOnce()

	if _, err := os.Stat(filepath.Join(repeats, "output", "file.txt")); err != nil {
		t.Errorf("the directory a repeat's pod on this node writes was swept: %v", err)
	}
	if _, err := os.Stat(earlier); !os.IsNotExist(err) {
		t.Errorf("the expired directory of an earlier repeat, whose pod is gone, was not swept (err=%v)", err)
	}
}
