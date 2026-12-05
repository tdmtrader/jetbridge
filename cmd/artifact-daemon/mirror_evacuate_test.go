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
