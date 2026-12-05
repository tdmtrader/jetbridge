package main

// On notice that its node is going, the daemon mirrors what it was asked to
// mirror and has not: what its queue still holds, and what failed before.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

type evacuationPeer struct {
	*httptest.Server
	mu       sync.Mutex
	received map[string]int
	// hold blocks the PUT of a key until it is closed.
	hold map[string]chan struct{}
	// entered is closed when the PUT of a held key has arrived.
	entered map[string]chan struct{}
	refuse  atomic.Bool
}

func newEvacuationPeer(t *testing.T, held ...string) *evacuationPeer {
	t.Helper()
	peer := &evacuationPeer{received: map[string]int{}, hold: map[string]chan struct{}{}, entered: map[string]chan struct{}{}}
	for _, key := range held {
		peer.hold[key] = make(chan struct{})
		peer.entered[key] = make(chan struct{})
	}
	peer.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/stream-in/")
		if hold, held := peer.hold[key]; held {
			select {
			case <-peer.entered[key]:
			default:
				close(peer.entered[key])
			}
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		if peer.refuse.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		peer.mu.Lock()
		peer.received[key]++
		peer.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(func() {
		for _, hold := range peer.hold {
			select {
			case <-hold:
			default:
				close(hold)
			}
		}
		peer.Close()
	})
	return peer
}

func (p *evacuationPeer) got(key string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.received[key]
}

func newEvacuationMirror(t *testing.T, peer *evacuationPeer, workers int, keys ...string) *Mirror {
	t.Helper()
	storage := t.TempDir()
	for _, key := range keys {
		full := filepath.Join(storage, "steps", key)
		if err := os.MkdirAll(full, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(full, "f.txt"), []byte(key), 0644); err != nil {
			t.Fatal(err)
		}
	}
	const peerHost = "10.0.0.2"
	mirror := &Mirror{
		storagePath:    storage,
		root:           mustRoot(t, storage),
		port:           7780,
		scheme:         "http",
		replicas:       2,
		perPeerTimeout: 30 * time.Second,
		pool:           NewWorkerPool(workers),
		client:         &http.Client{Transport: &mirrorRoutingTransport{routes: map[string]string{peerHost + ":7780": peer.URL}}},
		logger:         lagertest.NewTestLogger("evacuate"),
		peers:          newMirrorTestPeerResolver(peerHost),
	}
	return mirror
}

func mirrorFailed(mirror *Mirror, key string) bool {
	mirror.mu.Lock()
	defer mirror.mu.Unlock()
	work := mirror.unmirrored[key]
	return work != nil && work.failed && work.running == 0
}

func TestMirrorEvacuate_MirrorsAtOnceWhatTheQueueStillHolds(t *testing.T) {
	queued := []string{"h-1/out", "h-2/out", "h-3/out", "h-4/out", "h-5/out"}
	peer := newEvacuationPeer(t, "h-slow/out")
	mirror := newEvacuationMirror(t, peer, 1, append([]string{"h-slow/out"}, queued...)...)

	// The one worker is held by a slow mirror; everything behind it waits.
	mirror.Trigger(context.Background(), "h-slow/out")
	<-peer.entered["h-slow/out"]
	for _, key := range queued {
		mirror.Trigger(context.Background(), key)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result := mirror.Evacuate(ctx)

	for _, key := range queued {
		if peer.got(key) != 1 {
			t.Errorf("%s reached the peer %d times during the evacuation, want once", key, peer.got(key))
		}
	}
	if result.Mirrored != len(queued) || result.Failed != 0 {
		t.Errorf("result = %+v, want %d mirrored and none failed", result, len(queued))
	}
	if result.InFlight != 1 {
		t.Errorf("result.InFlight = %d, want the one mirror the worker still holds", result.InFlight)
	}

	// The worker comes to the queued jobs afterwards and mirrors none twice.
	close(peer.hold["h-slow/out"])
	mirror.Stop()
	for _, key := range queued {
		if peer.got(key) != 1 {
			t.Errorf("%s reached the peer %d times in all, want once", key, peer.got(key))
		}
	}
}

func TestMirrorEvacuate_TriesAgainAnOutputWhoseMirrorFailed(t *testing.T) {
	peer := newEvacuationPeer(t)
	mirror := newEvacuationMirror(t, peer, 2, "h-1/out", "h-2/out")

	peer.refuse.Store(true)
	mirror.Trigger(context.Background(), "h-1/out")
	deadline := time.Now().Add(5 * time.Second)
	for !mirrorFailed(mirror, "h-1/out") {
		if time.Now().After(deadline) {
			t.Fatal("the refused mirror never settled as failed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	peer.refuse.Store(false)
	// One that was mirrored is not sent again.
	mirror.Trigger(context.Background(), "h-2/out")
	for peer.got("h-2/out") != 1 || mirror.unmirroredCount() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the second output was never mirrored")
		}
		time.Sleep(5 * time.Millisecond)
	}

	result := mirror.Evacuate(context.Background())
	if peer.got("h-1/out") != 1 {
		t.Errorf("the output whose mirror had failed reached the peer %d times, want once", peer.got("h-1/out"))
	}
	if peer.got("h-2/out") != 1 {
		t.Errorf("the output already mirrored reached the peer %d times, want once", peer.got("h-2/out"))
	}
	if result.Mirrored != 1 || result.Failed != 0 {
		t.Errorf("result = %+v, want one mirrored", result)
	}
	if again := mirror.Evacuate(context.Background()); again.Mirrored != 0 || again.Failed != 0 {
		t.Errorf("a second evacuation = %+v, want nothing left to do", again)
	}
	mirror.Stop()
}

func TestMirrorEvacuate_EndsWithItsWindowAndSaysWhatItCouldNotFinish(t *testing.T) {
	peer := newEvacuationPeer(t, "h-big/out")
	mirror := newEvacuationMirror(t, peer, 1, "h-big/out", "h-small/out")
	// The worker is busy elsewhere, so both are still queued.
	block := make(chan struct{})
	mirror.pool.Submit(func() { <-block })
	mirror.Trigger(context.Background(), "h-big/out")
	mirror.Trigger(context.Background(), "h-small/out")

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()
	result := mirror.Evacuate(ctx)
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("the evacuation took %s, want it to end with its window", took)
	}
	if result.Mirrored != 1 || result.Failed != 1 {
		t.Errorf("result = %+v, want the small output mirrored and the big one failed", result)
	}
	close(block)
	close(peer.hold["h-big/out"])
	mirror.Stop()
}

func TestMirrorEvacuate_NilReceiver_NoOp(t *testing.T) {
	var mirror *Mirror
	if result := mirror.Evacuate(context.Background()); result != (EvacuationResult{}) {
		t.Errorf("result = %+v, want nothing", result)
	}
}

// Stop waits for an evacuation that is still sending: a daemon told to stop
// in the middle of its notice window does not cut its own mirrors short.
func TestMirrorStop_WaitsForAnEvacuationInFlight(t *testing.T) {
	peer := newEvacuationPeer(t, "h-1/out")
	mirror := newEvacuationMirror(t, peer, 1, "h-1/out")
	block := make(chan struct{})
	mirror.pool.Submit(func() { <-block })
	mirror.Trigger(context.Background(), "h-1/out")

	evacuated := make(chan EvacuationResult, 1)
	go func() { evacuated <- mirror.Evacuate(context.Background()) }()
	<-peer.entered["h-1/out"]

	stopped := make(chan struct{})
	close(block)
	go func() { mirror.Stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("Stop returned while the evacuation was still sending")
	case <-time.After(200 * time.Millisecond):
	}
	close(peer.hold["h-1/out"])
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop never returned")
	}
	if result := <-evacuated; result.Mirrored != 1 {
		t.Errorf("result = %+v, want the output mirrored", result)
	}
}

// evacuationCluster is peers behind EndpointSlice endpoints, each on a node.
type evacuationCluster struct {
	client *fake.Clientset
	routes map[string]string
	peers  map[string]*evacuationPeer
}

func newEvacuationCluster(t *testing.T) *evacuationCluster {
	t.Helper()
	return &evacuationCluster{client: fake.NewSimpleClientset(), routes: map[string]string{}, peers: map[string]*evacuationPeer{}}
}

// add puts a peer daemon at ip on node, with the endpoint conditions given.
func (c *evacuationCluster) add(t *testing.T, ip string, node *corev1.Node, ready, terminating bool) *evacuationPeer {
	t.Helper()
	ctx := context.Background()
	peer := newEvacuationPeer(t)
	c.peers[ip] = peer
	c.routes[ip+":7780"] = peer.URL
	if _, err := c.client.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	nodeName := node.Name
	_, err := c.client.DiscoveryV1().EndpointSlices("ns").Create(ctx, &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: "slice-" + nodeName, Namespace: "ns", Labels: map[string]string{discoveryv1.LabelServiceName: "artifact-daemon"}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{
			Addresses: []string{ip}, NodeName: &nodeName,
			Conditions: discoveryv1.EndpointConditions{Ready: &ready, Terminating: &terminating},
		}},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return peer
}

func (c *evacuationCluster) mirror(t *testing.T, keys ...string) *Mirror {
	t.Helper()
	mirror := newEvacuationMirror(t, newEvacuationPeer(t), 1, keys...)
	mirror.client = &http.Client{Transport: &mirrorRoutingTransport{routes: c.routes}}
	mirror.peers = NewPeerResolver(lagertest.NewTestLogger("peers"), c.client, "ns", "artifact-daemon", 7780, "10.0.0.99", nil)
	return mirror
}

func stayingNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func noticedPeerNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name,
		Annotations: map[string]string{PreemptionNoticeAnnotation: time.Now().UTC().Format(time.RFC3339)}}}
}

// queueBehindABusyWorker triggers keys with the pool's one worker held, so
// that all of them are still queued when the test evacuates.
func queueBehindABusyWorker(mirror *Mirror, keys ...string) (release func()) {
	block := make(chan struct{})
	mirror.pool.Submit(func() { <-block })
	for _, key := range keys {
		mirror.Trigger(context.Background(), key)
	}
	return func() { close(block) }
}

var evacuationKeys = []string{"h-1/out", "h-2/out", "h-3/out", "h-4/out", "h-5/out", "h-6/out", "h-7/out", "h-8/out"}

// A whole pool can be preempted at once. A copy sent to a peer that is going
// too is no copy.
func TestMirrorEvacuate_SendsToAPeerThatIsStayingWhenTheHashedOneIsGoing(t *testing.T) {
	cluster := newEvacuationCluster(t)
	going := cluster.add(t, "10.0.0.2", noticedPeerNode("node-a"), true, false)
	tainted := cluster.add(t, "10.0.0.3", &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b"},
		Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: "cloud.google.com/impending-node-termination", Effect: corev1.TaintEffectNoSchedule}}}}, true, false)
	stopping := cluster.add(t, "10.0.0.4", stayingNode("node-c"), false, true)
	staying := cluster.add(t, "10.0.0.5", stayingNode("node-d"), true, false)
	mirror := cluster.mirror(t, evacuationKeys...)
	release := queueBehindABusyWorker(mirror, evacuationKeys...)

	result := mirror.Evacuate(context.Background())
	release()
	mirror.Stop()

	for _, key := range evacuationKeys {
		if staying.got(key) != 1 {
			t.Errorf("%s reached the peer that is staying %d times, want once", key, staying.got(key))
		}
		if n := going.got(key) + tainted.got(key) + stopping.got(key); n != 0 {
			t.Errorf("%s was sent %d times to a peer that is going or not ready", key, n)
		}
	}
	if result.Mirrored != len(evacuationKeys) || result.Failed != 0 {
		t.Errorf("result = %+v, want all %d mirrored", result, len(evacuationKeys))
	}
}

func TestMirrorEvacuate_AKeyWithOnlyPeersThatAreGoingIsNotMirrored(t *testing.T) {
	cluster := newEvacuationCluster(t)
	going := cluster.add(t, "10.0.0.2", noticedPeerNode("node-a"), true, false)
	mirror := cluster.mirror(t, "h-1/out")
	release := queueBehindABusyWorker(mirror, "h-1/out")

	result := mirror.Evacuate(context.Background())
	release()
	mirror.Stop()

	if result.Mirrored != 0 || result.Failed != 1 {
		t.Errorf("result = %+v, want the key not mirrored", result)
	}
	if mirror.unmirroredCount() != 1 {
		t.Errorf("unmirrored = %d, want the key still remembered", mirror.unmirroredCount())
	}
	if going.got("h-1/out") != 0 {
		t.Error("the key was sent to a peer whose node is going")
	}
}

// A key asked for while the daemon has no peer is not forgotten: it is sent
// when there is one.
func TestMirror_AKeyWithNoPeerStaysUnmirroredUntilThereIsOne(t *testing.T) {
	cluster := newEvacuationCluster(t)
	mirror := cluster.mirror(t, "h-1/out")
	mirror.Trigger(context.Background(), "h-1/out")
	deadline := time.Now().Add(5 * time.Second)
	for !mirrorFailed(mirror, "h-1/out") {
		if time.Now().After(deadline) {
			t.Fatalf("the key with no peer was forgotten or never settled (unmirrored = %d)", mirror.unmirroredCount())
		}
		time.Sleep(5 * time.Millisecond)
	}

	peer := cluster.add(t, "10.0.0.2", stayingNode("node-a"), true, false)
	mirror.client = &http.Client{Transport: &mirrorRoutingTransport{routes: cluster.routes}}
	if result := mirror.Evacuate(context.Background()); result.Mirrored != 1 || peer.got("h-1/out") != 1 {
		t.Errorf("result = %+v, peer got it %d times; want it mirrored once a peer exists", result, peer.got("h-1/out"))
	}
	mirror.Stop()
}

func TestMirror_AnEndpointThatIsNotReadyIsNoPeerToMirrorTo(t *testing.T) {
	cluster := newEvacuationCluster(t)
	unready := cluster.add(t, "10.0.0.2", stayingNode("node-a"), false, false)
	mirror := cluster.mirror(t, "h-1/out")
	mirror.Trigger(context.Background(), "h-1/out")
	deadline := time.Now().Add(5 * time.Second)
	for !mirrorFailed(mirror, "h-1/out") {
		if time.Now().After(deadline) {
			t.Fatalf("the key was counted mirrored (unmirrored = %d, peer got %d)", mirror.unmirroredCount(), unready.got("h-1/out"))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if unready.got("h-1/out") != 0 {
		t.Error("the key was sent to an endpoint that is not ready")
	}
	mirror.Stop()
}
