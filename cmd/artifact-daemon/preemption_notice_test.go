package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testLabel          = "concourse.dev/artifact-cache"
	testTerminateTaint = "cloud.google.com/impending-node-termination"
)

// gceMetadataDouble answers as the GCE metadata server does: only to a
// request that carries Metadata-Flavor: Google, with that header and an ETag
// on its answer, and holding a wait_for_change request open until the value
// changes or its timeout_sec runs out.
type gceMetadataDouble struct {
	*httptest.Server
	mu      sync.Mutex
	values  map[string]string
	version map[string]int
	changed chan struct{}
	asked   map[string]int
	held    map[string]int
	// failHeld makes this many held reads fail with a 503.
	failHeld int
	// holds is whether wait_for_change is honoured; a server that answers
	// 400 to it does not.
	holds bool
}

func newGCEMetadataDouble(t *testing.T) *gceMetadataDouble {
	t.Helper()
	double := &gceMetadataDouble{
		values: map[string]string{
			"/computeMetadata/v1/instance/preempted":         "FALSE",
			"/computeMetadata/v1/instance/maintenance-event": "NONE",
		},
		version: map[string]int{}, asked: map[string]int{}, held: map[string]int{},
		changed: make(chan struct{}), holds: true,
	}
	double.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		path := r.URL.Path
		double.mu.Lock()
		double.asked[path]++
		waiting := r.URL.Query().Get("wait_for_change") == "true"
		if waiting {
			double.held[path]++
			if !double.holds {
				double.mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if double.failHeld > 0 {
				double.failHeld--
				double.mu.Unlock()
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		for waiting {
			if _, served := double.values[path]; !served || r.URL.Query().Get("last_etag") != strconv.Itoa(double.version[path]) {
				break
			}
			changed := double.changed
			double.mu.Unlock()
			select {
			case <-changed:
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Second):
				waiting = false
			}
			double.mu.Lock()
		}
		value, served := double.values[path]
		etag := strconv.Itoa(double.version[path])
		double.mu.Unlock()
		if !served {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Metadata-Flavor", "Google")
		w.Header().Set("ETag", etag)
		_, _ = w.Write([]byte(value))
	}))
	t.Cleanup(func() {
		double.CloseClientConnections()
		double.Close()
	})
	return double
}

func (d *gceMetadataDouble) set(key, value string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	path := "/computeMetadata/v1/instance/" + key
	d.values[path] = value
	d.version[path]++
	close(d.changed)
	d.changed = make(chan struct{})
}

func (d *gceMetadataDouble) unserve(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.values, "/computeMetadata/v1/instance/"+key)
}

func (d *gceMetadataDouble) requests(key string) (asked, held int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	path := "/computeMetadata/v1/instance/" + key
	return d.asked[path], d.held[path]
}

func testGCEMetadata(url string) *GCEMetadata {
	return &GCEMetadata{BaseURL: url, Client: &http.Client{}, Interval: 10 * time.Millisecond, MaxBackoff: 40 * time.Millisecond}
}

// reports records what a source reported, in order.
type reports struct {
	mu   sync.Mutex
	said []string
}

func (r *reports) report(source string, active bool, why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.said = append(r.said, fmt.Sprintf("%s=%v", source, active))
}

// last is what source last reported: "true", "false", or "" for nothing yet.
func (r *reports) last(source string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.said) - 1; i >= 0; i-- {
		if len(r.said[i]) > len(source) && r.said[i][:len(source)+1] == source+"=" {
			return r.said[i][len(source)+1:]
		}
	}
	return ""
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func watchGCE(t *testing.T, metadata *GCEMetadata) *reports {
	t.Helper()
	said := &reports{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		metadata.Watch(ctx, lagertest.NewTestLogger("gce"), said.report)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return said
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

	// GKE's metadata server, which a pod behind Workload Identity reaches,
	// serves a short list of keys and answers 404 for the rest.
	partial := newGCEMetadataDouble(t)
	partial.unserve("preempted")
	if testGCEMetadata(partial.URL).Detect(ctx) {
		t.Error("a metadata server without instance/preempted was detected")
	}
}

func TestGCEMetadata_ReportsPreemptionWhenTheInstanceIsPreempted(t *testing.T) {
	double := newGCEMetadataDouble(t)
	said := watchGCE(t, testGCEMetadata(double.URL))
	eventually(t, "the watch reports that the instance is not preempted", func() bool { return said.last(gcePreemptedSource) == "false" })
	double.set("preempted", "TRUE")
	eventually(t, "the watch reports the preemption", func() bool { return said.last(gcePreemptedSource) == "true" })
}

// A live migration moves the machine and is no notice; a termination is, and
// it is taken back when the event is over or was called off.
func TestGCEMetadata_ReportsAHostMaintenanceTerminationAndItsEnd(t *testing.T) {
	double := newGCEMetadataDouble(t)
	said := watchGCE(t, testGCEMetadata(double.URL))
	double.set("maintenance-event", "MIGRATE_ON_HOST_MAINTENANCE")
	eventually(t, "the watch has read the migration", func() bool {
		asked, _ := double.requests("maintenance-event")
		return asked >= 3 && said.last(gceMaintenanceSource) == "false"
	})
	double.set("maintenance-event", "TERMINATE_ON_HOST_MAINTENANCE")
	eventually(t, "the watch reports the termination", func() bool { return said.last(gceMaintenanceSource) == "true" })
	double.set("maintenance-event", "NONE")
	eventually(t, "the watch reports that the termination is over", func() bool { return said.last(gceMaintenanceSource) == "false" })
}

// The watch holds a request open rather than asking in a loop, goes back to
// holding after a held read failed, and stops asking for a key the server
// does not serve.
func TestGCEMetadata_HoldsItsReadsAndGoesBackToHoldingAfterAFailure(t *testing.T) {
	double := newGCEMetadataDouble(t)
	double.mu.Lock()
	double.failHeld = 1
	double.mu.Unlock()
	double.unserve("maintenance-event")
	said := watchGCE(t, testGCEMetadata(double.URL))

	eventually(t, "a held read after the failed one", func() bool { _, held := double.requests("preempted"); return held >= 2 })
	time.Sleep(300 * time.Millisecond)
	asked, held := double.requests("preempted")
	if asked > 8 {
		t.Errorf("instance/preempted was asked %d times (%d held) in a third of a second: the watch is polling, not holding", asked, held)
	}
	if asked, _ := double.requests("maintenance-event"); asked != 1 {
		t.Errorf("a key that answered 404 was asked %d times, want once", asked)
	}
	// A failed read was no notice, and the watch still sees the change.
	if said.last(gcePreemptedSource) == "true" {
		t.Fatal("a failed read was reported as a preemption")
	}
	double.set("preempted", "TRUE")
	eventually(t, "the watch reports the preemption", func() bool { return said.last(gcePreemptedSource) == "true" })
}

// A server that will not hold a request is asked plainly, at the watch's
// interval, and still gives notice.
func TestGCEMetadata_AsksPlainlyWhereTheServerWillNotHold(t *testing.T) {
	double := newGCEMetadataDouble(t)
	double.mu.Lock()
	double.holds = false
	double.mu.Unlock()
	said := watchGCE(t, testGCEMetadata(double.URL))
	eventually(t, "the watch gives up holding", func() bool { _, held := double.requests("preempted"); return held >= 3 })
	double.set("preempted", "TRUE")
	eventually(t, "the watch reports the preemption", func() bool { return said.last(gcePreemptedSource) == "true" })
	if _, held := double.requests("preempted"); held > 4 {
		t.Errorf("the watch asked to hold %d times of a server that refuses", held)
	}
}

func setTaints(t *testing.T, client *fake.Clientset, name string, taints ...corev1.Taint) {
	t.Helper()
	node, err := client.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	node.Spec.Taints = taints
	if _, err := client.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

var terminateTaint = corev1.Taint{Key: testTerminateTaint, Effect: corev1.TaintEffectNoSchedule}

func TestNodeTaint_ReportsTheTerminationTaintOnTheDaemonsOwnNodeAndItsRemoval(t *testing.T) {
	client := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "mine"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "other"}, Spec: corev1.NodeSpec{Taints: []corev1.Taint{terminateTaint}}},
	)
	said := &reports{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go (&NodeTaintNotice{Client: client, Node: "mine", Interval: 10 * time.Millisecond}).Watch(ctx, lagertest.NewTestLogger("taint"), said.report)

	eventually(t, "the watch reports no taint on its own node", func() bool { return said.last(nodeTaintSource) == "false" })
	setTaints(t, client, "mine", terminateTaint)
	eventually(t, "the watch reports the taint", func() bool { return said.last(nodeTaintSource) == "true" })
	setTaints(t, client, "mine")
	eventually(t, "the watch reports the taint gone", func() bool { return said.last(nodeTaintSource) == "false" })
}

// Every daemon in a cluster reads its node. The reads are spread, not struck
// together on the interval.
func TestNodeTaint_SpreadsItsReads(t *testing.T) {
	watch := &NodeTaintNotice{Interval: 10 * time.Second}
	seen := map[time.Duration]bool{}
	for range 50 {
		pause := watch.pause()
		if pause < 8*time.Second || pause > 12*time.Second {
			t.Fatalf("pause = %s, want within a fifth of the interval", pause)
		}
		seen[pause] = true
	}
	if len(seen) < 10 {
		t.Errorf("50 pauses took %d distinct values: they are not spread", len(seen))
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

func labelledNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: name, Labels: map[string]string{testLabel: "ready", "kubernetes.io/hostname": name},
	}}
}

func testHandler(client *fake.Clientset, node string, evacuator Evacuator) *NoticeHandler {
	logger := lagertest.NewTestLogger("notice")
	return &NoticeHandler{
		Logger: logger, Labeler: NewNodeLabeler(logger, client, node, testLabel), Mirror: evacuator,
		Window: 2 * time.Second, RetryDelay: 5 * time.Millisecond, Refresh: time.Hour,
	}
}

func nodeState(t *testing.T, client *fake.Clientset, name string) (labelled bool, notice string) {
	t.Helper()
	node, err := client.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, labelled = node.Labels[testLabel]
	return labelled, node.Annotations[PreemptionNoticeAnnotation]
}

func TestOnNotice_TheDaemonWithdrawsItsNodeSaysSoOnItAndMirrorsWhatIsUnmirrored(t *testing.T) {
	client := fake.NewSimpleClientset(labelledNode("mine"))
	evacuator := &evacuatorDouble{}
	handler := testHandler(client, "mine", evacuator)
	defer handler.Close()
	before := time.Now().Add(-time.Second)
	handler.Report("a", true, "a test")
	// A second source saying the same is not a second notice.
	handler.Report("b", true, "another")
	handler.Wait()

	labelled, notice := nodeState(t, client, "mine")
	if labelled {
		t.Error("the node still carries the artifact-cache ready label: a new step can land on it")
	}
	node, _ := client.CoreV1().Nodes().Get(context.Background(), "mine", metav1.GetOptions{})
	if node.Labels["kubernetes.io/hostname"] != "mine" {
		t.Error("a label that is not the daemon's was removed")
	}
	at, err := time.Parse(time.RFC3339, notice)
	if err != nil || at.Before(before) || at.After(time.Now().Add(time.Second)) {
		t.Errorf("the node's notice annotation = %q (%v), want the time of the notice", notice, err)
	}
	if evacuator.calls.Load() != 1 {
		t.Errorf("the mirror was evacuated %d times, want once", evacuator.calls.Load())
	}
	if window := time.Duration(evacuator.window.Load()); window <= 0 || window > 2*time.Second {
		t.Errorf("the evacuation was given %s, want it bounded by the notice window", window)
	}
}

// A notice holds only while a source gives it. A taint that is lifted, or a
// maintenance event that ends, puts the node back.
func TestOnNotice_TheNodeIsPutBackWhenEverySourceHasTakenItsNoticeBack(t *testing.T) {
	client := fake.NewSimpleClientset(labelledNode("mine"))
	evacuator := &evacuatorDouble{}
	handler := testHandler(client, "mine", evacuator)
	defer handler.Close()

	handler.Report("a", true, "a test")
	handler.Report("b", true, "another")
	handler.Wait()
	handler.Report("a", false, "")
	handler.Wait()
	if labelled, notice := nodeState(t, client, "mine"); labelled || notice == "" {
		t.Fatalf("labelled = %v, notice = %q while one source still gives notice", labelled, notice)
	}

	handler.Report("b", false, "")
	handler.Wait()
	if labelled, notice := nodeState(t, client, "mine"); !labelled || notice != "" {
		t.Fatalf("labelled = %v, notice = %q after every source took its notice back; want the node ready with no notice", labelled, notice)
	}
	if handler.Noticed() {
		t.Error("the handler still holds a notice")
	}

	// And a later notice is a notice again.
	handler.Report("a", true, "again")
	handler.Wait()
	if labelled, notice := nodeState(t, client, "mine"); labelled || notice == "" {
		t.Fatalf("labelled = %v, notice = %q after a second notice", labelled, notice)
	}
	if evacuator.calls.Load() != 2 {
		t.Errorf("the mirror was evacuated %d times, want once per notice", evacuator.calls.Load())
	}
}

// slowAdvertiser holds its nth patch of the Node (from 1) until release is
// closed, and says on held when it has it. The patch is applied when it is
// let go, as a request slow on its way to the API server is. (The fake
// client answers one request at a time, so the hold is in front of it.)
type slowAdvertiser struct {
	NodeAdvertiser
	nth           int32
	patches       atomic.Int32
	held, release chan struct{}
}

func holdPatch(handler *NoticeHandler, nth int32) (held, release chan struct{}) {
	slow := &slowAdvertiser{NodeAdvertiser: handler.Labeler, nth: nth, held: make(chan struct{}), release: make(chan struct{})}
	handler.Labeler = slow
	return slow.held, slow.release
}

func (s *slowAdvertiser) hold() {
	if s.patches.Add(1) == s.nth {
		close(s.held)
		<-s.release
	}
}

func (s *slowAdvertiser) AddLabel(ctx context.Context) error {
	s.hold()
	return s.NodeAdvertiser.AddLabel(ctx)
}

func (s *slowAdvertiser) Withdraw(ctx context.Context, at time.Time) error {
	s.hold()
	return s.NodeAdvertiser.Withdraw(ctx, at)
}

// A notice that ends while the patch that withdraws the node is still on its
// way must leave the node put back: the late withdrawal is not the last word.
func TestOnNotice_AWithdrawalStillOnItsWayWhenTheNoticeEndsDoesNotLeaveTheNodeWithdrawn(t *testing.T) {
	client := fake.NewSimpleClientset(labelledNode("mine"))
	handler := testHandler(client, "mine", &evacuatorDouble{})
	held, release := holdPatch(handler, 1)
	defer handler.Close()

	handler.Report("a", true, "a test")
	<-held
	handler.Report("a", false, "")
	// Long enough for a second writer, if there is one, to have written.
	time.Sleep(100 * time.Millisecond)
	close(release)
	handler.Wait()
	eventually(t, "the node is put back", func() bool {
		labelled, notice := nodeState(t, client, "mine")
		return labelled && notice == ""
	})
	time.Sleep(100 * time.Millisecond)
	if labelled, notice := nodeState(t, client, "mine"); !labelled || notice != "" {
		t.Fatalf("labelled = %v, notice = %q; a withdrawal that arrived late overwrote the node being put back", labelled, notice)
	}
}

// And the reverse: a notice that begins while the patch that puts the node
// back is on its way must leave the node withdrawn, at once and not at the
// next refresh.
func TestOnNotice_ARestorationStillOnItsWayWhenANoticeBeginsDoesNotLeaveTheNodeAdvertised(t *testing.T) {
	client := fake.NewSimpleClientset(labelledNode("mine"))
	handler := testHandler(client, "mine", &evacuatorDouble{})
	held, release := holdPatch(handler, 2)
	defer handler.Close()

	handler.Report("a", true, "a test")
	handler.Wait()
	handler.Report("a", false, "")
	<-held
	handler.Report("a", true, "again")
	time.Sleep(100 * time.Millisecond)
	close(release)
	handler.Wait()
	eventually(t, "the node is withdrawn", func() bool {
		labelled, notice := nodeState(t, client, "mine")
		return !labelled && notice != ""
	})
	time.Sleep(100 * time.Millisecond)
	if labelled, notice := nodeState(t, client, "mine"); labelled || notice == "" {
		t.Fatalf("labelled = %v, notice = %q; a restoration that arrived late overwrote the withdrawal", labelled, notice)
	}
}

// What the node should say is asserted again and again, with a notice and
// without one, so a label somebody else took off, or put on, is put right.
func TestOnNotice_ANodeChangedFromOutsideIsPutRight(t *testing.T) {
	client := fake.NewSimpleClientset(labelledNode("mine"))
	handler := testHandler(client, "mine", &evacuatorDouble{})
	handler.Refresh = 20 * time.Millisecond
	defer handler.Close()
	outside := func() *NodeLabeler {
		return NewNodeLabeler(lagertest.NewTestLogger("outside"), client, "mine", testLabel)
	}

	// No notice: the label comes back.
	handler.Report("a", false, "")
	if err := outside().RemoveLabel(context.Background()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the label is put back", func() bool { labelled, _ := nodeState(t, client, "mine"); return labelled })

	// A notice: the label goes again.
	handler.Report("a", true, "a test")
	handler.Wait()
	if err := outside().AddLabel(context.Background()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the label is taken off again", func() bool {
		labelled, notice := nodeState(t, client, "mine")
		return !labelled && notice != ""
	})
}

// Every way out of the daemon ends by taking the label off (RemoveLabel).
// That is the last thing the daemon says on its Node: the handler, still
// asserting what the node should say, writes nothing after it.
func TestNodeLabeler_NothingIsWrittenOnTheNodeAfterTheLabelIsRemoved(t *testing.T) {
	client := fake.NewSimpleClientset(labelledNode("mine"))
	logger := lagertest.NewTestLogger("notice")
	labeler := NewNodeLabeler(logger, client, "mine", testLabel)
	handler := &NoticeHandler{Logger: logger, Labeler: labeler, RetryDelay: 5 * time.Millisecond, Refresh: 10 * time.Millisecond}
	defer handler.Close()
	handler.Report("a", false, "")

	if err := labeler.RemoveLabel(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if labelled, _ := nodeState(t, client, "mine"); labelled {
		t.Fatal("the node was labelled again after the daemon took its label off to stop")
	}
	if err := labeler.AddLabel(context.Background()); err == nil {
		t.Error("AddLabel after RemoveLabel returned no error")
	}
	if err := labeler.Withdraw(context.Background(), time.Now()); err == nil {
		t.Error("Withdraw after RemoveLabel returned no error")
	}
}

// A node that cannot be patched for longer than the window is not given up
// on: when the API server answers again, the node is brought to what it
// should say, without waiting for anything else to happen.
func TestOnNotice_APatchThatFailsPastTheWindowIsStillTried(t *testing.T) {
	client := fake.NewSimpleClientset(labelledNode("mine"))
	var failing atomic.Bool
	failing.Store(true)
	client.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, apiruntime.Object, error) {
		if failing.Load() {
			return true, nil, errors.New("the API server is away")
		}
		return false, nil, nil
	})
	handler := testHandler(client, "mine", &evacuatorDouble{})
	handler.Window = 50 * time.Millisecond
	defer handler.Close()

	handler.Report("a", true, "a test")
	handler.Wait() // returns once the window is spent
	if labelled, _ := nodeState(t, client, "mine"); !labelled {
		t.Fatal("the node was patched while the API server was away")
	}
	failing.Store(false)
	eventually(t, "the node is withdrawn", func() bool { labelled, _ := nodeState(t, client, "mine"); return !labelled })

	failing.Store(true)
	handler.Report("a", false, "")
	handler.Wait()
	failing.Store(false)
	eventually(t, "the node is put back", func() bool { labelled, _ := nodeState(t, client, "mine"); return labelled })
}

// The evacuation does not wait on the API server: a node that cannot be
// patched is still evacuated.
func TestOnNotice_AnUnpatchableNodeDoesNotStopTheEvacuation(t *testing.T) {
	evacuator := &evacuatorDouble{}
	handler := testHandler(fake.NewSimpleClientset(), "missing", evacuator)
	handler.Window = 100 * time.Millisecond
	defer handler.Close()
	evacuated := make(chan struct{})
	go func() {
		for evacuator.calls.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		close(evacuated)
	}()
	handler.Report("a", true, "a test")
	select {
	case <-evacuated:
	case <-time.After(5 * time.Second):
		t.Fatal("the mirror was never evacuated")
	}
	handler.Wait()
}

func TestOnNotice_AWithdrawalThatFailsIsTriedAgainWithinTheWindow(t *testing.T) {
	client := fake.NewSimpleClientset(labelledNode("mine"))
	var failures atomic.Int32
	failures.Store(3)
	client.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, apiruntime.Object, error) {
		if failures.Add(-1) >= 0 {
			return true, nil, errors.New("the API server is busy")
		}
		return false, nil, nil
	})
	handler := testHandler(client, "mine", &evacuatorDouble{})
	defer handler.Close()
	handler.Report("a", true, "a test")
	handler.Wait()
	if labelled, notice := nodeState(t, client, "mine"); labelled || notice == "" {
		t.Fatalf("labelled = %v, notice = %q; want the node withdrawn once the patch got through", labelled, notice)
	}
}

// While a notice holds, its time on the Node is kept fresh, so that a notice
// given long ahead is still believed when the node goes.
func TestOnNotice_TheNoticeIsWrittenAgainWhileItHolds(t *testing.T) {
	client := fake.NewSimpleClientset(labelledNode("mine"))
	var patches atomic.Int32
	client.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, apiruntime.Object, error) {
		patches.Add(1)
		return false, nil, nil
	})
	handler := testHandler(client, "mine", &evacuatorDouble{})
	handler.Refresh = 20 * time.Millisecond
	defer handler.Close()
	handler.Report("a", true, "a test")
	eventually(t, "the notice is written again", func() bool { return patches.Load() >= 3 })
	handler.Report("a", false, "")
	handler.Wait()
	if labelled, notice := nodeState(t, client, "mine"); !labelled || notice != "" {
		t.Fatalf("labelled = %v, notice = %q", labelled, notice)
	}
	// The node being ready is asserted again too, and never the notice.
	settled := patches.Load()
	eventually(t, "the label is asserted again", func() bool { return patches.Load() >= settled+2 })
	if labelled, notice := nodeState(t, client, "mine"); !labelled || notice != "" {
		t.Fatalf("labelled = %v, notice = %q after the notice was taken back", labelled, notice)
	}
}

// A Node object can outlive its machine. The daemon that starts on the new
// machine clears the notice the old one left.
func TestNodeLabeler_AddLabelClearsANoticeLeftOnTheNode(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        "mine",
		Annotations: map[string]string{PreemptionNoticeAnnotation: "2026-12-05T10:00:00Z", "other": "kept"},
	}})
	labeler := NewNodeLabeler(lagertest.NewTestLogger("labeler"), client, "mine", testLabel)
	if err := labeler.AddLabel(context.Background()); err != nil {
		t.Fatal(err)
	}
	node, _ := client.CoreV1().Nodes().Get(context.Background(), "mine", metav1.GetOptions{})
	if _, noticed := node.Annotations[PreemptionNoticeAnnotation]; noticed {
		t.Error("the notice of an earlier machine is still on the node")
	}
	if node.Annotations["other"] != "kept" || node.Labels[testLabel] != "ready" {
		t.Errorf("node = %+v", node.ObjectMeta)
	}
}

// ---------------------------------------------------------------------------
// The wiring main.go uses
// ---------------------------------------------------------------------------

func startNotice(t *testing.T, client *fake.Clientset, mode string, metadata *GCEMetadata, evacuator Evacuator) (*PreemptionNotice, error) {
	t.Helper()
	logger := lagertest.NewTestLogger("wiring")
	notice, err := StartPreemptionNotice(context.Background(), PreemptionNoticeConfig{
		Logger: logger, Client: client, Node: "mine", Labeler: NewNodeLabeler(logger, client, "mine", testLabel),
		GCEMode: mode, Metadata: metadata, TaintInterval: 10 * time.Millisecond,
		Window: 2 * time.Second, RetryDelay: 5 * time.Millisecond, DetectDelay: 5 * time.Millisecond,
	})
	if err == nil {
		notice.SetMirror(evacuator)
		t.Cleanup(notice.Close)
	}
	return notice, err
}

func TestStart_ANodeWithNoNoticeIsLabelledAndWatched(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "mine"}})
	double := newGCEMetadataDouble(t)
	evacuator := &evacuatorDouble{}
	if _, err := startNotice(t, client, "auto", testGCEMetadata(double.URL), evacuator); err != nil {
		t.Fatal(err)
	}
	if labelled, notice := nodeState(t, client, "mine"); !labelled || notice != "" {
		t.Fatalf("labelled = %v, notice = %q at start; want the node ready", labelled, notice)
	}

	// The taint watch runs.
	setTaints(t, client, "mine", terminateTaint)
	eventually(t, "the taint withdraws the node", func() bool { labelled, notice := nodeState(t, client, "mine"); return !labelled && notice != "" })
	setTaints(t, client, "mine")
	eventually(t, "the taint's removal puts the node back", func() bool { labelled, notice := nodeState(t, client, "mine"); return labelled && notice == "" })

	// The metadata watch runs.
	double.set("preempted", "TRUE")
	eventually(t, "the preemption withdraws the node", func() bool { labelled, notice := nodeState(t, client, "mine"); return !labelled && notice != "" })
	eventually(t, "the mirror is evacuated on each notice", func() bool { return evacuator.calls.Load() == 2 })
}

// A machine recreated under its old name can find the taint still on its
// Node for a moment. The daemon does not advertise the node while the taint
// is there, and does once it is gone.
func TestStart_ADaemonThatStartsUnderTheTaintHoldsTheNodeBackUntilItIsLifted(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "mine"}, Spec: corev1.NodeSpec{Taints: []corev1.Taint{terminateTaint}},
	})
	if _, err := startNotice(t, client, "off", nil, &evacuatorDouble{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the node is marked and not advertised", func() bool { labelled, notice := nodeState(t, client, "mine"); return !labelled && notice != "" })
	time.Sleep(50 * time.Millisecond)
	if labelled, _ := nodeState(t, client, "mine"); labelled {
		t.Fatal("the node was advertised while it still carried the termination taint")
	}
	setTaints(t, client, "mine")
	eventually(t, "the node is advertised once the taint is lifted", func() bool { labelled, notice := nodeState(t, client, "mine"); return labelled && notice == "" })
}

// A daemon restarted inside its machine's last seconds does not advertise the
// node again.
func TestStart_ADaemonThatStartsOnAPreemptedMachineDoesNotAdvertiseIt(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "mine"}})
	var labelled atomic.Bool
	client.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, apiruntime.Object, error) {
		if patch := string(action.(k8stesting.PatchAction).GetPatch()); contains(patch, `"`+testLabel+`":"ready"`) {
			labelled.Store(true)
		}
		return false, nil, nil
	})
	double := newGCEMetadataDouble(t)
	double.set("preempted", "TRUE")
	if _, err := startNotice(t, client, "auto", testGCEMetadata(double.URL), &evacuatorDouble{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the node carries the notice", func() bool { _, notice := nodeState(t, client, "mine"); return notice != "" })
	if labelled.Load() {
		t.Error("the node was advertised on a machine that is being preempted")
	}
}

func TestStart_GCEPreemptionNoticeOffNeverAsksTheMetadataServer(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "mine"}})
	double := newGCEMetadataDouble(t)
	double.set("preempted", "TRUE")
	if _, err := startNotice(t, client, "off", testGCEMetadata(double.URL), &evacuatorDouble{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if asked, _ := double.requests("preempted"); asked != 0 {
		t.Errorf("the metadata server was asked %d times with the watch off", asked)
	}
	if labelled, notice := nodeState(t, client, "mine"); !labelled || notice != "" {
		t.Errorf("labelled = %v, notice = %q; want the node ready: nothing was watched", labelled, notice)
	}
}

func TestStart_AnUnknownGCEPreemptionNoticeModeIsRefusedBeforeTheNodeIsLabelled(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "mine"}})
	if _, err := startNotice(t, client, "sometimes", nil, nil); err == nil {
		t.Fatal("an unknown --gce-preemption-notice was accepted")
	}
	if labelled, _ := nodeState(t, client, "mine"); labelled {
		t.Error("the node was labelled by a daemon that refused its flags")
	}
}

// Off Compute Engine nothing answers: the daemon labels its node and goes on.
func TestStart_OffGCETheNodeIsLabelledAndOnlyTheTaintIsWatched(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "mine"}})
	gone := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	gone.Close()
	if _, err := startNotice(t, client, "auto", testGCEMetadata(gone.URL), &evacuatorDouble{}); err != nil {
		t.Fatal(err)
	}
	if labelled, _ := nodeState(t, client, "mine"); !labelled {
		t.Fatal("the node was not labelled off GCE")
	}
	setTaints(t, client, "mine", terminateTaint)
	eventually(t, "the taint still withdraws the node", func() bool { labelled, _ := nodeState(t, client, "mine"); return !labelled })
}

func shuttingDownNode(name string) *corev1.Node {
	node := labelledNode(name)
	node.Status.Conditions = []corev1.NodeCondition{{
		Type: corev1.NodeReady, Status: corev1.ConditionFalse, Reason: "KubeletNotReady", Message: "node is shutting down",
	}}
	return node
}

// SIGTERM reaches the daemon when its node shuts down and when its DaemonSet
// is rolled. Only the first is a notice, and the Node says which it is.
func TestStop_ADaemonStoppedWhileItsNodeShutsDownSaysSoOnTheNode(t *testing.T) {
	client := fake.NewSimpleClientset(shuttingDownNode("mine"))
	evacuator := &evacuatorDouble{}
	notice, err := startNotice(t, client, "off", nil, evacuator)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	notice.Stopping(ctx)
	if labelled, said := nodeState(t, client, "mine"); labelled || said == "" {
		t.Fatalf("labelled = %v, notice = %q; want the node marked as being taken", labelled, said)
	}
	if evacuator.calls.Load() != 1 {
		t.Errorf("the mirror was evacuated %d times, want once", evacuator.calls.Load())
	}
}

func TestStop_ADaemonStoppedByARolloutSaysNothingOnTheNode(t *testing.T) {
	node := labelledNode("mine")
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "KubeletReady"}}
	client := fake.NewSimpleClientset(node)
	notice, err := startNotice(t, client, "off", nil, &evacuatorDouble{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := time.Now()
	notice.Stopping(ctx)
	if _, said := nodeState(t, client, "mine"); said != "" {
		t.Fatalf("notice = %q on a node that is not shutting down: a rollout marked it as being taken", said)
	}
	if took := time.Since(started); took > 3*time.Second {
		t.Errorf("a rollout's stop waited %s on the node", took)
	}
}

// A stopping daemon does not put its node back: the taint going while the
// daemon stops is no reason to advertise a node whose daemon is leaving.
func TestStop_AStoppedDaemonNoLongerPutsItsNodeBack(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "mine"}, Spec: corev1.NodeSpec{Taints: []corev1.Taint{terminateTaint}},
	})
	notice, err := startNotice(t, client, "off", nil, &evacuatorDouble{})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the node carries the notice", func() bool { _, said := nodeState(t, client, "mine"); return said != "" })
	notice.Stopping(context.Background())
	setTaints(t, client, "mine")
	time.Sleep(100 * time.Millisecond)
	if labelled, _ := nodeState(t, client, "mine"); labelled {
		t.Error("a stopping daemon advertised its node")
	}
}

// drainMirror is what main does with the mirror when the daemon is told to
// stop: what failed before is tried once more.
func TestDrainMirror_TriesAgainWhatFailedBeforeItStops(t *testing.T) {
	peer := newEvacuationPeer(t)
	mirror := newEvacuationMirror(t, peer, 2, "h-1/out")
	peer.refuse.Store(true)
	mirror.Trigger(context.Background(), "h-1/out")
	eventually(t, "the refused mirror settles as failed", func() bool { return mirrorFailed(mirror, "h-1/out") })
	peer.refuse.Store(false)

	drainMirror(context.Background(), lagertest.NewTestLogger("drain"), mirror)
	if peer.got("h-1/out") != 1 {
		t.Errorf("the output whose mirror had failed reached the peer %d times, want once", peer.got("h-1/out"))
	}
	if mirror.pool.Submit(func() {}) {
		t.Error("the mirror still takes work after it was drained")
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
