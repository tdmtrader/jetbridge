package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// gceMetadataDouble answers as the GCE metadata server does: only to a
// request that carries Metadata-Flavor: Google, and with that header on its
// own answer.
type gceMetadataDouble struct {
	*httptest.Server
	mu     sync.Mutex
	values map[string]string
	asked  atomic.Int32
}

func newGCEMetadataDouble(t *testing.T) *gceMetadataDouble {
	t.Helper()
	double := &gceMetadataDouble{values: map[string]string{
		"/computeMetadata/v1/instance/preempted":         "FALSE",
		"/computeMetadata/v1/instance/maintenance-event": "NONE",
	}}
	double.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		double.asked.Add(1)
		if r.Header.Get("Metadata-Flavor") != "Google" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		double.mu.Lock()
		value, ok := double.values[r.URL.Path]
		double.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Metadata-Flavor", "Google")
		_, _ = w.Write([]byte(value))
	}))
	t.Cleanup(double.Close)
	return double
}

func (d *gceMetadataDouble) set(key, value string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.values["/computeMetadata/v1/instance/"+key] = value
}

func testGCEMetadata(url string) *GCEMetadata {
	return &GCEMetadata{BaseURL: url, Client: &http.Client{Timeout: 2 * time.Second}, Interval: 10 * time.Millisecond}
}

func TestGCEMetadata_IsDetectedOnlyWhereTheMetadataServerAnswersAsGoogles(t *testing.T) {
	ctx := context.Background()
	if !testGCEMetadata(newGCEMetadataDouble(t).URL).Detect(ctx) {
		t.Error("a metadata server that answers as Google's was not detected")
	}

	// Another cloud's metadata address answers, without Google's header.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("FALSE")) }))
	defer other.Close()
	if testGCEMetadata(other.URL).Detect(ctx) {
		t.Error("a server that does not answer as Google's metadata server was detected")
	}

	// Bare metal: nothing answers at all.
	gone := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	gone.Close()
	started := time.Now()
	if testGCEMetadata(gone.URL).Detect(ctx) {
		t.Error("a metadata server that does not answer was detected")
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Errorf("detection off GCE took %s", took)
	}

	// A metadata server that does not serve the key (one that proxies a
	// subset) is no source of notice either.
	partial := newGCEMetadataDouble(t)
	partial.mu.Lock()
	delete(partial.values, "/computeMetadata/v1/instance/preempted")
	partial.mu.Unlock()
	if testGCEMetadata(partial.URL).Detect(ctx) {
		t.Error("a metadata server without instance/preempted was detected")
	}
}

func awaitNotice(t *testing.T, metadata *GCEMetadata) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return metadata.AwaitNotice(ctx, lagertest.NewTestLogger("gce"))
}

func TestGCEMetadata_GivesNoticeWhenTheInstanceIsPreempted(t *testing.T) {
	double := newGCEMetadataDouble(t)
	go func() {
		for double.asked.Load() < 4 {
			time.Sleep(time.Millisecond)
		}
		double.set("preempted", "TRUE")
	}()
	source, noticed := awaitNotice(t, testGCEMetadata(double.URL))
	if !noticed || source != "GCE metadata instance/preempted is TRUE" {
		t.Fatalf("notice = %q, %v", source, noticed)
	}
}

func TestGCEMetadata_GivesNoticeWhenHostMaintenanceWillTerminateTheInstance(t *testing.T) {
	double := newGCEMetadataDouble(t)
	double.set("maintenance-event", "TERMINATE_ON_HOST_MAINTENANCE")
	source, noticed := awaitNotice(t, testGCEMetadata(double.URL))
	if !noticed || source != "GCE metadata instance/maintenance-event is TERMINATE_ON_HOST_MAINTENANCE" {
		t.Fatalf("notice = %q, %v", source, noticed)
	}
}

func TestGCEMetadata_ALiveMigrationIsNoNotice(t *testing.T) {
	double := newGCEMetadataDouble(t)
	double.set("maintenance-event", "MIGRATE_ON_HOST_MAINTENANCE")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if source, noticed := testGCEMetadata(double.URL).AwaitNotice(ctx, lagertest.NewTestLogger("gce")); noticed {
		t.Fatalf("notice = %q, want none: the machine is moved, not taken", source)
	}
}

// A metadata server that stops answering mid-watch is asked again; it is not
// a notice and does not end the watch.
func TestGCEMetadata_AFailedReadIsNoNotice(t *testing.T) {
	double := newGCEMetadataDouble(t)
	metadata := testGCEMetadata(double.URL)
	double.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if source, noticed := metadata.AwaitNotice(ctx, lagertest.NewTestLogger("gce")); noticed {
		t.Fatalf("notice = %q, want none", source)
	}
}

func TestNodeTerminationTaint_IsNoticeForTheDaemonsOwnNode(t *testing.T) {
	client := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "mine"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "other"},
			Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: "cloud.google.com/impending-node-termination", Effect: corev1.TaintEffectNoSchedule}}}},
	)
	taints := &NodeTaintNotice{Client: client, Node: "mine", Interval: 10 * time.Millisecond}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	if source, noticed := taints.AwaitNotice(ctx, lagertest.NewTestLogger("taint")); noticed {
		t.Fatalf("notice = %q for a node with no termination taint", source)
	}
	cancel()

	go func() {
		time.Sleep(50 * time.Millisecond)
		node, _ := client.CoreV1().Nodes().Get(context.Background(), "mine", metav1.GetOptions{})
		node.Spec.Taints = []corev1.Taint{{Key: "cloud.google.com/impending-node-termination", Effect: corev1.TaintEffectNoSchedule}}
		_, _ = client.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{})
	}()
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	source, noticed := taints.AwaitNotice(ctx, lagertest.NewTestLogger("taint"))
	if !noticed || source != "node mine carries the taint cloud.google.com/impending-node-termination" {
		t.Fatalf("notice = %q, %v", source, noticed)
	}
}

type evacuatorDouble struct {
	calls  atomic.Int32
	window atomic.Int64
}

func (e *evacuatorDouble) Evacuate(ctx context.Context) EvacuationResult {
	e.calls.Add(1)
	if deadline, ok := ctx.Deadline(); ok {
		e.window.Store(int64(time.Until(deadline)))
	}
	return EvacuationResult{Mirrored: 2}
}

func TestOnNotice_TheDaemonWithdrawsItsNodeSaysSoOnItAndMirrorsWhatIsUnmirrored(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "mine",
		Labels: map[string]string{"concourse.dev/artifact-cache": "ready", "kubernetes.io/hostname": "mine"},
	}})
	logger := lagertest.NewTestLogger("notice")
	evacuator := &evacuatorDouble{}
	handler := &NoticeHandler{
		Logger:  logger,
		Labeler: NewNodeLabeler(logger, client, "mine", "concourse.dev/artifact-cache"),
		Mirror:  evacuator,
		Window:  20 * time.Second,
	}
	before := time.Now().Add(-time.Second)
	handler.Notice("a test")
	// A second source saying the same is not a second notice.
	handler.Notice("another")
	handler.Wait()

	node, err := client.CoreV1().Nodes().Get(context.Background(), "mine", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, labelled := node.Labels["concourse.dev/artifact-cache"]; labelled {
		t.Error("the node still carries the artifact-cache ready label: a new step can land on it")
	}
	if node.Labels["kubernetes.io/hostname"] != "mine" {
		t.Error("a label that is not the daemon's was removed")
	}
	at, err := time.Parse(time.RFC3339, node.Annotations[PreemptionNoticeAnnotation])
	if err != nil || at.Before(before) || at.After(time.Now().Add(time.Second)) {
		t.Errorf("the node's notice annotation = %q (%v), want the time of the notice", node.Annotations[PreemptionNoticeAnnotation], err)
	}
	if evacuator.calls.Load() != 1 {
		t.Errorf("the mirror was evacuated %d times, want once", evacuator.calls.Load())
	}
	if window := time.Duration(evacuator.window.Load()); window <= 0 || window > 20*time.Second {
		t.Errorf("the evacuation was given %s, want it bounded by the notice window", window)
	}
}

// The evacuation does not wait on the API server: a node that cannot be
// patched is still evacuated.
func TestOnNotice_AnUnpatchableNodeDoesNotStopTheEvacuation(t *testing.T) {
	logger := lagertest.NewTestLogger("notice")
	evacuator := &evacuatorDouble{}
	handler := &NoticeHandler{
		Logger:  logger,
		Labeler: NewNodeLabeler(logger, fake.NewSimpleClientset(), "missing", "concourse.dev/artifact-cache"),
		Mirror:  evacuator,
		Window:  time.Second,
	}
	handler.Notice("a test")
	handler.Wait()
	if evacuator.calls.Load() != 1 {
		t.Errorf("the mirror was evacuated %d times, want once", evacuator.calls.Load())
	}
}

// A Node object can outlive its machine. The daemon that starts on the new
// machine clears the notice the old one left.
func TestNodeLabeler_AddLabelClearsANoticeLeftOnTheNode(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        "mine",
		Annotations: map[string]string{PreemptionNoticeAnnotation: "2026-12-05T10:00:00Z", "other": "kept"},
	}})
	labeler := NewNodeLabeler(lagertest.NewTestLogger("labeler"), client, "mine", "concourse.dev/artifact-cache")
	if err := labeler.AddLabel(context.Background()); err != nil {
		t.Fatal(err)
	}
	node, _ := client.CoreV1().Nodes().Get(context.Background(), "mine", metav1.GetOptions{})
	if _, noticed := node.Annotations[PreemptionNoticeAnnotation]; noticed {
		t.Error("the notice of an earlier machine is still on the node")
	}
	if node.Annotations["other"] != "kept" || node.Labels["concourse.dev/artifact-cache"] != "ready" {
		t.Errorf("node = %+v", node.ObjectMeta)
	}
}
