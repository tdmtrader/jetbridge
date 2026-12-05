package main

import (
	"context"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"code.cloudfoundry.org/lager/v3"

	"github.com/concourse/concourse/artifactwire"
)

// ---------------------------------------------------------------------------
// WorkerPool: bounded goroutine pool with clean drain semantics.
// ---------------------------------------------------------------------------

// WorkerPool runs at most `concurrency` jobs in parallel. Submit enqueues
// a job; Stop+Wait drain in-flight work and queued work; Submit after Stop
// returns false.
type WorkerPool struct {
	work     chan func()
	done     chan struct{}
	wg       sync.WaitGroup
	stopOnce sync.Once
}

// NewWorkerPool starts `concurrency` worker goroutines. Concurrency<=0 is
// clamped to 1 to avoid an unusable zero-worker pool.
func NewWorkerPool(concurrency int) *WorkerPool {
	if concurrency <= 0 {
		concurrency = 1
	}
	p := &WorkerPool{
		work: make(chan func(), 64),
		done: make(chan struct{}),
	}
	for i := 0; i < concurrency; i++ {
		p.wg.Add(1)
		go p.worker()
	}
	return p
}

func (p *WorkerPool) worker() {
	defer p.wg.Done()
	for {
		select {
		case job := <-p.work:
			if job == nil {
				return
			}
			job()
		case <-p.done:
			// Drain queued work then exit.
			for {
				select {
				case job := <-p.work:
					if job == nil {
						return
					}
					job()
				default:
					return
				}
			}
		}
	}
}

// Submit enqueues a job. Returns false if the pool is stopped.
func (p *WorkerPool) Submit(job func()) bool {
	select {
	case <-p.done:
		return false
	default:
	}
	select {
	case p.work <- job:
		return true
	case <-p.done:
		return false
	}
}

// Stop signals workers to drain and exit. Idempotent.
func (p *WorkerPool) Stop() {
	p.stopOnce.Do(func() {
		close(p.done)
	})
}

// Wait blocks until all workers have exited. Call after Stop.
func (p *WorkerPool) Wait() {
	p.wg.Wait()
}

// ---------------------------------------------------------------------------
// peerSelector: deterministic subset selection via consistent hashing.
// ---------------------------------------------------------------------------

// peerSelector picks a deterministic subset of peers for a given key using
// fnv64 consistent hashing. Same key + same peer set → same subset (until
// peer membership changes); subsequent reads can probe peers in the same
// hash order without coordination.
type peerSelector struct{}

// Select returns up to (replicas-1) peers for the given key.
//
//	replicas == 0 → nil (mirror disabled)
//	replicas <  0 → all peers
//	replicas >  0 → up to (replicas-1) peers; if fewer peers exist than
//	                requested, returns all available peers (no error)
func (peerSelector) Select(key string, peers []string, replicas int) []string {
	if replicas == 0 || len(peers) == 0 {
		return nil
	}

	sorted := make([]string, len(peers))
	copy(sorted, peers)
	sort.Strings(sorted)

	if replicas < 0 {
		return sorted
	}

	want := replicas - 1
	if want <= 0 {
		return nil
	}
	if want >= len(sorted) {
		return sorted
	}

	return peerSelector{}.order(key, peers)[:want]
}

// order is every peer, in the order the key's hash walks them: the first is
// the one Select chooses first.
func (peerSelector) order(key string, peers []string) []string {
	if len(peers) == 0 {
		return nil
	}
	sorted := make([]string, len(peers))
	copy(sorted, peers)
	sort.Strings(sorted)

	h := fnv.New64a()
	h.Write([]byte(key))
	start := int(h.Sum64() % uint64(len(sorted)))

	out := make([]string, 0, len(sorted))
	for i := range sorted {
		out = append(out, sorted[(start+i)%len(sorted)])
	}
	return out
}

// ---------------------------------------------------------------------------
// mirrorJob: best-effort tar+PUT to N peers.
// ---------------------------------------------------------------------------

// mirrorPeerOutcome records the result of mirroring to one peer.
type mirrorPeerOutcome struct {
	Peer   string
	Status string // "ok" | "rejected" | "unreachable"
	Err    error
}

// mirrorJob mirrors a single source directory to a fixed list of peers via
// HTTP PUT to each peer's /stream-in/{key} endpoint. Best-effort: never
// returns a top-level error; per-peer outcomes are reported via the return
// value.
type mirrorJob struct {
	key            string       // artifact key (e.g., "handle/output")
	root           *os.Root     // storage root the tar walk goes through
	loc            RelKey       // location of the directory to mirror
	peers          []string     // peer hosts (no port)
	port           int          // daemon port on each peer
	scheme         string       // "http" or "https"
	client         *http.Client // pre-built client (TLS-aware where needed)
	logger         lager.Logger
	perPeerTimeout time.Duration // per-peer request timeout
	guard          *ReadGuard    // holds the handle's shared lock during tar walks (nil-safe)
}

// keyHandle returns the step handle segment of an artifact key
// ("handle/output" → "handle").
func keyHandle(key string) string {
	if i := strings.IndexByte(key, '/'); i > 0 {
		return key[:i]
	}
	return key
}

// Run mirrors the source directory to every peer concurrently. Returns a
// per-peer outcome list; never returns an error.
//
// Each peer gets its own tar walk streamed through an io.Pipe — the tar is
// never staged in memory. Buffering it (concurrency × artifact size of heap)
// is what drove daemon RSS past 4GB; disk reads are page-cache-cheap, so one
// walk per peer costs far less than one artifact-sized buffer per job.
func (j *mirrorJob) Run(ctx context.Context) []mirrorPeerOutcome {
	if len(j.peers) == 0 {
		return nil
	}

	out := make([]mirrorPeerOutcome, len(j.peers))
	var wg sync.WaitGroup
	for i, peer := range j.peers {
		wg.Add(1)
		go func(idx int, peerHost string) {
			defer wg.Done()
			out[idx] = j.putToPeer(ctx, peerHost)
		}(i, peer)
	}
	wg.Wait()
	return out
}

func (j *mirrorJob) putToPeer(ctx context.Context, peer string) mirrorPeerOutcome {
	timeout := j.perPeerTimeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Stream the tar through a pipe. A tar error surfaces through
	// CloseWithError as the request body error; on an early peer response
	// the transport closes the body, unblocking the writer goroutine.
	//
	// The walk holds the handle's shared lock: a tree walk silently omits
	// files deleted before it enumerates them, so tarring a tree that a
	// concurrent stream-in replace or sweep is deleting would mirror a
	// truncated copy as if complete.
	pr, pw := io.Pipe()
	go func() {
		release := j.guard.BeginRead(keyHandle(j.key))
		defer release()
		pw.CloseWithError(tarTree(pw, j.root, j.loc))
	}()

	url := peerURL(j.scheme, peer, j.port, artifactwire.StreamInPrefix, j.key)
	req, err := http.NewRequestWithContext(pctx, http.MethodPut, url, pr)
	if err != nil {
		pr.Close()
		return mirrorPeerOutcome{Peer: peer, Status: "unreachable", Err: err}
	}
	req.Header.Set("Content-Type", "application/x-tar")
	// Mark this write as mirror-originated so the receiving daemon does not
	// re-trigger its own mirror of it (feedback loop).
	req.Header.Set(MirrorOriginHeader, "true")

	resp, err := j.client.Do(req)
	if err != nil {
		j.logger.Debug("peer-unreachable", lager.Data{"peer": peer, "error": err.Error()})
		return mirrorPeerOutcome{Peer: peer, Status: "unreachable", Err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusCreated {
		j.logger.Debug("peer-ok", lager.Data{"peer": peer})
		return mirrorPeerOutcome{Peer: peer, Status: "ok"}
	}
	j.logger.Info("peer-rejected", lager.Data{"peer": peer, "status": resp.StatusCode})
	return mirrorPeerOutcome{Peer: peer, Status: "rejected", Err: fmt.Errorf("HTTP %d", resp.StatusCode)}
}

// ---------------------------------------------------------------------------
// Mirror: top-level mirror manager wiring everything together.
// ---------------------------------------------------------------------------

// Mirror is the artifact-daemon's outbound mirror manager. handleStreamIn
// (and handleMirrorTrigger from ATC) call Trigger after local data is
// settled; the worker pool fans out to peers in the background.
type Mirror struct {
	storagePath    string
	root           *os.Root
	port           int
	scheme         string
	replicas       int
	perPeerTimeout time.Duration

	pool   *WorkerPool
	peers  *PeerResolver
	client *http.Client
	logger lager.Logger
	guard  *ReadGuard
	// metrics counts evacuations; nil counts nothing.
	metrics *metrics

	// mu guards unmirrored and evacuations.
	mu sync.Mutex
	// unmirrored is every key the daemon was asked to mirror and has not:
	// waiting in the pool's queue, being sent, or failed. A key that was
	// mirrored is forgotten. It is what an evacuation sends (Evacuate).
	unmirrored map[string]*mirrorWork
	// evacuations counts the evacuations still sending; Stop waits for them.
	evacuations int
	idle        sync.Cond
	// going is what the Nodes of peers last said of themselves (peerGoing).
	going map[string]peerGoingAnswer
}

// mirrorWork is what is outstanding for one key.
type mirrorWork struct {
	// queued is how many pool jobs for the key have not started. An
	// evacuation that takes the key sets it to zero, and the pool's jobs for
	// it then do nothing.
	queued int
	// running is how many sends of the key are in flight.
	running int
	// failed is whether the last send of the key did not reach every peer
	// chosen for it.
	failed bool
}

// maxUnmirrored bounds the keys remembered as failed. Past it a failed key is
// forgotten to make room: it is then mirrored only if it is asked for again.
const maxUnmirrored = 4096

// evacuationConcurrency is how many outputs an evacuation sends at once. It
// is more than the pool's: the node is going, and what is not sent is lost.
const evacuationConcurrency = 16

// EvacuationResult is what an evacuation did with the outputs it took.
type EvacuationResult struct {
	// Mirrored reached every peer chosen for them, or had nothing to send.
	Mirrored int
	// Failed did not: a peer refused or could not be reached, or the window
	// ended first. They stay unmirrored.
	Failed int
	// InFlight were already being sent by the pool when the evacuation
	// began, and were left to it.
	InFlight int
}

// MirrorConfig configures a Mirror manager.
type MirrorConfig struct {
	StoragePath    string
	Port           int
	Scheme         string
	Replicas       int           // 0 = disabled, -1 = all peers, N = local + (N-1) peers
	Concurrency    int           // worker pool size
	PerPeerTimeout time.Duration // per-peer PUT timeout
	Peers          *PeerResolver
	Client         *http.Client
	Logger         lager.Logger
	Guard          *ReadGuard // coordinates tar walks with deleters (nil-safe)
	Root           *os.Root   // storage root; tar walks go through it
	Metrics        *metrics   // counts evacuations and what is unmirrored (nil-safe)
}

// NewMirror constructs a Mirror with its worker pool started. Caller must
// call Stop on shutdown.
// Root is required: the tar walk goes through it, and a nil one would surface
// as a panic inside a detached goroutine at the first mirror.
func NewMirror(cfg MirrorConfig) *Mirror {
	if cfg.Root == nil {
		panic("NewMirror: Root is required")
	}
	concurrency := cfg.Concurrency
	if concurrency <= 0 {
		concurrency = 4
	}
	mirror := &Mirror{
		storagePath:    cfg.StoragePath,
		root:           cfg.Root,
		port:           cfg.Port,
		scheme:         cfg.Scheme,
		replicas:       cfg.Replicas,
		perPeerTimeout: cfg.PerPeerTimeout,
		pool:           NewWorkerPool(concurrency),
		peers:          cfg.Peers,
		client:         cfg.Client,
		logger:         cfg.Logger,
		guard:          cfg.Guard,
	}
	mirror.useMetrics(cfg.Metrics)
	return mirror
}

// useMetrics gives the mirror the collectors its evacuations are counted on.
func (m *Mirror) useMetrics(metrics *metrics) {
	m.metrics = metrics
	metrics.watchUnmirrored(m.unmirroredCount)
}

// Trigger schedules a mirror job for the given key. Returns immediately;
// the actual PUTs run on the worker pool. Best-effort — errors are logged
// inside the job, never returned. Safe to call on a nil receiver (no-op)
// so the daemon can run with mirror disabled.
func (m *Mirror) Trigger(ctx context.Context, key string) {
	if m == nil || m.replicas == 0 {
		return
	}
	m.queue(key)
	if !m.pool.Submit(func() {
		// An evacuation may have taken the key since it was queued.
		if !m.start(key) {
			return
		}
		m.settle(key, m.run(context.Background(), key, false))
	}) {
		m.logger.Debug("mirror-pool-stopped", lager.Data{"key": key})
	}
}

// queue notes one more pool job for key.
func (m *Mirror) queue(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unmirrored == nil {
		m.unmirrored = map[string]*mirrorWork{}
	}
	work := m.unmirrored[key]
	if work == nil {
		if len(m.unmirrored) >= maxUnmirrored {
			for other, outstanding := range m.unmirrored {
				if outstanding.queued == 0 && outstanding.running == 0 {
					delete(m.unmirrored, other)
					break
				}
			}
		}
		work = &mirrorWork{}
		m.unmirrored[key] = work
	}
	work.queued++
}

// start takes one queued pool job for key, or reports that none is left.
func (m *Mirror) start(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	work := m.unmirrored[key]
	if work == nil || work.queued == 0 {
		return false
	}
	work.queued--
	work.running++
	return true
}

// settle records how one send of key ended, and forgets a key with nothing
// outstanding.
func (m *Mirror) settle(key string, mirrored bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	work := m.unmirrored[key]
	if work == nil {
		return
	}
	work.running--
	work.failed = !mirrored
	if work.queued == 0 && work.running == 0 && !work.failed {
		delete(m.unmirrored, key)
	}
}

// Evacuate sends, at once, every output the daemon was asked to mirror and
// has not: what the pool's queue still holds and what failed before. It is
// what the daemon does on notice that its node is being taken, and when it
// is told to stop. It returns when every send has ended or ctx has: a send
// cut off by ctx has failed. What the pool is already sending is left to the
// pool. Safe on a nil receiver.
//
// It can send only what the daemon was told is finished: the web asks for an
// output to be mirrored when its step has ended. An output of a step still
// running, or one the web had not yet asked for, is not known here.
func (m *Mirror) Evacuate(ctx context.Context) EvacuationResult {
	if m == nil || m.replicas == 0 {
		return EvacuationResult{}
	}
	var result EvacuationResult
	var keys []string
	m.mu.Lock()
	for key, work := range m.unmirrored {
		switch {
		case work.queued > 0 || (work.failed && work.running == 0):
			work.queued, work.failed = 0, false
			work.running++
			keys = append(keys, key)
		case work.running > 0:
			result.InFlight++
		}
	}
	m.evacuations++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.evacuations--
		if m.idle.L != nil {
			m.idle.Broadcast()
		}
		m.mu.Unlock()
	}()

	var sends sync.WaitGroup
	var counted sync.Mutex
	slots := make(chan struct{}, evacuationConcurrency)
	for _, key := range keys {
		sends.Add(1)
		go func(key string) {
			defer sends.Done()
			mirrored := false
			select {
			case slots <- struct{}{}:
				mirrored = m.run(ctx, key, true)
				<-slots
			case <-ctx.Done():
			}
			m.settle(key, mirrored)
			counted.Lock()
			defer counted.Unlock()
			if mirrored {
				result.Mirrored++
			} else {
				result.Failed++
			}
		}(key)
	}
	sends.Wait()
	m.metrics.recordEvacuation(result)
	return result
}

// unmirroredCount is how many keys have something outstanding.
func (m *Mirror) unmirroredCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.unmirrored)
}

// run mirrors key and reports whether it is mirrored.
//
// Mirrored is: every peer chosen for the key took it; or there is nothing to
// send (no such output) and nowhere it is meant to go (a replication of one).
// A key for which no peer could be chosen is not mirrored: it stays
// outstanding and is tried again by the next evacuation.
//
// A peer is an endpoint that is ready and not terminating. The pool sends to
// the peers the key hashes to. An evacuation walks the same hashed order and
// passes over a peer whose node carries notice that it is going too, and one
// that does not take the key, until as many peers have it as replication
// asks: on a pool preempted together, a copy left with a peer that is going
// is no copy.
func (m *Mirror) run(ctx context.Context, key string, evacuating bool) bool {
	// Routed through the same guard as every other join. This got the lexical
	// key check at the handler but no symlink resolution, so a link planted
	// under steps/ let POST /mirror tar a tree from outside the root and PUT it
	// to every peer — vector 6, re-opened by fixing only the sites the
	// reproduction used.
	stepsRoot := filepath.Join(m.storagePath, "steps")
	sourceDir, err := locateArtifact(stepsRoot, key)
	if err != nil {
		m.logger.Info("mirror-key-refused", lager.Data{"key": key, "reason": err.Error()})
		return true
	}
	if _, err := os.Stat(sourceDir); err != nil {
		m.logger.Error("mirror-source-missing", err, lager.Data{
			"key": key,
			"src": sourceDir,
		})
		return true
	}
	if m.replicas == 1 {
		// Local only: no peer is meant to have it.
		return true
	}

	if m.peers == nil {
		m.logger.Debug("mirror-no-peer-resolver", lager.Data{"key": key})
		return false
	}
	endpoints, err := m.peers.peerEndpoints(ctx)
	if err != nil {
		m.logger.Error("mirror-peer-discovery-failed", err, lager.Data{"key": key})
		return false
	}
	var ready []string
	nodeOf := map[string]string{}
	for _, endpoint := range endpoints {
		if endpoint.Ready {
			ready = append(ready, endpoint.IP)
			nodeOf[endpoint.IP] = endpoint.Node
		}
	}

	job := &mirrorJob{
		key:            key,
		root:           m.root,
		loc:            RelKey(path.Join("steps", key)),
		port:           m.port,
		scheme:         m.scheme,
		client:         m.client,
		logger:         m.logger.Session("mirror-job", lager.Data{"key": key}),
		perPeerTimeout: m.perPeerTimeout,
		guard:          m.guard,
	}

	if !evacuating {
		job.peers = peerSelector{}.Select(key, ready, m.replicas)
		if len(job.peers) == 0 {
			m.logger.Debug("mirror-no-peers-selected", lager.Data{
				"key":         key,
				"peers_total": len(endpoints),
				"peers_ready": len(ready),
				"replicas":    m.replicas,
			})
			return false
		}
		outcomes := job.Run(ctx)
		m.logger.Info("mirror-complete", lager.Data{"key": key, "outcomes": outcomes})
		for _, outcome := range outcomes {
			if outcome.Status != "ok" {
				return false
			}
		}
		return true
	}

	want := m.replicas - 1
	if m.replicas < 0 {
		want = len(ready)
	}
	var outcomes []mirrorPeerOutcome
	sent, going := 0, 0
	for _, peer := range (peerSelector{}).order(key, ready) {
		if sent >= want || ctx.Err() != nil {
			break
		}
		if m.peerGoing(ctx, nodeOf[peer]) {
			going++
			continue
		}
		outcome := job.putToPeer(ctx, peer)
		outcomes = append(outcomes, outcome)
		if outcome.Status == "ok" {
			sent++
		}
	}
	m.logger.Info("evacuation-complete", lager.Data{
		"key": key, "outcomes": outcomes, "peers_ready": len(ready), "peers_going": going, "sent": sent, "wanted": want,
	})
	// With fewer staying peers than replication asks, what could be sent
	// was: the key is mirrored if every peer tried took it and one did.
	if sent == 0 {
		return false
	}
	for _, outcome := range outcomes {
		if outcome.Status != "ok" {
			return sent >= want
		}
	}
	return true
}

// peerGoing reports whether the peer on node carries notice that its node is
// being taken, asked of the Node once per node within a few seconds.
func (m *Mirror) peerGoing(ctx context.Context, node string) bool {
	if node == "" || m.peers == nil {
		return false
	}
	m.mu.Lock()
	if m.going == nil {
		m.going = map[string]peerGoingAnswer{}
	}
	answer, known := m.going[node]
	m.mu.Unlock()
	if known && time.Since(answer.at) < 5*time.Second {
		return answer.going
	}
	answer = peerGoingAnswer{going: m.peers.nodeGoing(ctx, node), at: time.Now()}
	m.mu.Lock()
	m.going[node] = answer
	m.mu.Unlock()
	return answer.going
}

type peerGoingAnswer struct {
	going bool
	at    time.Time
}

// Stop drains in-flight mirror jobs and prevents new ones, and waits for an
// evacuation that is still sending. Safe to call on a nil receiver.
func (m *Mirror) Stop() {
	if m == nil {
		return
	}
	m.pool.Stop()
	m.pool.Wait()
	// An evacuation sends outside the pool.
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.idle.L == nil {
		m.idle.L = &m.mu
	}
	for m.evacuations > 0 {
		m.idle.Wait()
	}
}
