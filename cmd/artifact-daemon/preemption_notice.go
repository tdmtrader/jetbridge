package main

// Notice that this daemon's node is being taken, and what the daemon does
// while the notice holds (ADR-0018).
//
// A notice is a state, not an event: each source says, every time it reads,
// whether it gives notice now, and the node is withdrawn only while some
// source does. Three sources, all about this node only:
//
//   - NodeTaintNotice: a termination taint on the daemon's own Node, read
//     with the get on nodes the daemon already has. No cloud API.
//   - GCEMetadata: the machine's own metadata server, where one answers as
//     Google's and serves the keys. instance/preempted turns TRUE when a Spot
//     VM is preempted and never turns back; instance/maintenance-event says
//     TERMINATE_ON_HOST_MAINTENANCE while host maintenance is about to stop
//     the machine and NONE again after. Off Compute Engine, and behind GKE's
//     own metadata server, which serves neither key, nothing is watched.
//   - the daemon's own stop: SIGTERM reaches it when its node shuts down and
//     when its DaemonSet is rolled. It reads its Node then, and only a Node
//     that says it is shutting down makes the stop a notice (Stopping).
//
// While a notice holds (NoticeHandler) the daemon keeps the artifact-cache
// ready label off its Node, so no new step pod is placed there, and keeps the
// time of the notice written on the Node (PreemptionNoticeAnnotation), which
// is how the web knows a step pod lost there was preempted. When it begins
// the daemon also mirrors every output it was asked to mirror and has not
// (Mirror.Evacuate). When every source has taken its notice back, the label
// is put back and the annotation cleared. A daemon that starts decides the
// same way: it advertises its node only if no source gives notice.
//
// It changes no Pod: the daemon reads this node's Pods and has no verb that
// changes one, and the notice is the node's, so the Node carries it.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"code.cloudfoundry.org/lager/v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// defaultNoticeWindow bounds the evacuation a notice starts, and how long a
// withdrawal that fails is tried again at short intervals. A preempted GCE
// Spot VM is powered off 30 seconds after its notice; on GKE the kubelet's
// node shutdown ends the daemon's own pod sooner than that, and the daemon's
// SIGTERM handling then has what is left of --shutdown-timeout.
const defaultNoticeWindow = 30 * time.Second

// noticeRefresh is how often the time of a notice that still holds is
// written on the Node again, well inside noticeValidity.
const noticeRefresh = 5 * time.Minute

// The names the sources report under.
const (
	nodeTaintSource      = "node-taint"
	gcePreemptedSource   = "gce-preempted"
	gceMaintenanceSource = "gce-maintenance-event"
	nodeShutdownSource   = "node-shutdown"
)

// noticeReport is how a source says whether it gives notice now, and why.
type noticeReport func(source string, active bool, why string)

// ---------------------------------------------------------------------------
// GCE metadata
// ---------------------------------------------------------------------------

const (
	gceMetadataFlavorHeader = "Metadata-Flavor"
	gceMetadataFlavor       = "Google"
	gcePreemptedKey         = "instance/preempted"
	gceMaintenanceEventKey  = "instance/maintenance-event"
	// gceWaitSeconds is how long one held read is left open server-side.
	gceWaitSeconds = 30
	// gceHeldTries is how many held reads may fail, with none ever having
	// worked, before the server is taken not to hold requests for the key.
	gceHeldTries = 3
)

// GCEMetadata reads the Compute Engine metadata server of the machine the
// daemon runs on.
type GCEMetadata struct {
	// BaseURL is the server's address, with no path.
	BaseURL string
	Client  *http.Client
	// Interval is the least time between two reads of one key, and the
	// first pause after a read that failed.
	Interval time.Duration
	// MaxBackoff is the longest pause after reads that keep failing.
	MaxBackoff time.Duration
}

// NewGCEMetadata addresses the metadata server by the name every Compute
// Engine machine resolves, or by GCE_METADATA_HOST where that is set. Off
// Compute Engine the name does not resolve, so detection fails fast.
func NewGCEMetadata() *GCEMetadata {
	host := os.Getenv("GCE_METADATA_HOST")
	if host == "" {
		host = "metadata.google.internal"
	}
	return &GCEMetadata{BaseURL: "http://" + host, Client: &http.Client{}, Interval: time.Second, MaxBackoff: 30 * time.Second}
}

// gceNotServed is the error of a key the metadata server answers 404 for.
type gceNotServed struct{ key string }

func (e gceNotServed) Error() string { return "the metadata server does not serve " + e.key }

// read returns the value of key and its ETag. With a known ETag it asks the
// server to hold the request until the value changes.
func (g *GCEMetadata) read(ctx context.Context, key, etag string) (string, string, error) {
	budget := 3 * time.Second
	target := strings.TrimRight(g.BaseURL, "/") + "/computeMetadata/v1/" + key
	if etag != "" {
		target += "?" + url.Values{
			"wait_for_change": {"true"}, "last_etag": {etag}, "timeout_sec": {fmt.Sprint(gceWaitSeconds)},
		}.Encode()
		budget = (gceWaitSeconds + 15) * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", "", err
	}
	request.Header.Set(gceMetadataFlavorHeader, gceMetadataFlavor)
	response, err := g.Client.Do(request)
	if err != nil {
		return "", "", err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return "", "", gceNotServed{key: key}
	}
	if response.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("the metadata server answered %d for %s", response.StatusCode, key)
	}
	// Another cloud's metadata address answers on the same link-local IP.
	if response.Header.Get(gceMetadataFlavorHeader) != gceMetadataFlavor {
		return "", "", fmt.Errorf("the server did not answer as Google's metadata server")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1024))
	if err != nil {
		return "", "", err
	}
	return strings.TrimSpace(string(body)), response.Header.Get("ETag"), nil
}

// Detect reports whether a metadata server answers as Google's and serves
// instance/preempted. Anything else -- no answer, another cloud's server,
// GKE's metadata server, which serves a short list of keys and not this one
// -- is no source of notice.
func (g *GCEMetadata) Detect(ctx context.Context) bool {
	_, _, err := g.read(ctx, gcePreemptedKey, "")
	return err == nil
}

// gceKeys are the keys watched: the source each reports under, and the value
// that is notice.
var gceKeys = []struct {
	key, source, taken string
	// final is whether the value, once it is notice, never turns back.
	final bool
}{
	{gcePreemptedKey, gcePreemptedSource, "TRUE", true},
	{gceMaintenanceEventKey, gceMaintenanceSource, "TERMINATE_ON_HOST_MAINTENANCE", false},
}

// Current reads each key once and reports what it says now. A key that
// cannot be read reports nothing.
func (g *GCEMetadata) Current(ctx context.Context, report noticeReport) {
	for _, watched := range gceKeys {
		if value, _, err := g.read(ctx, watched.key, ""); err == nil {
			report(watched.source, value == watched.taken, fmt.Sprintf("GCE metadata %s is %s", watched.key, value))
		}
	}
}

// Watch reports what each key says, each time it is read, until ctx ends. A
// read is held open by the server until the value changes. A read that fails
// reports nothing and is tried again after a pause that doubles; the read
// after it is a plain one, and held reads resume from it. A server that never
// holds a request for a key is asked plainly at the interval. A key the
// server answers 404 for is not asked again.
func (g *GCEMetadata) Watch(ctx context.Context, logger lager.Logger, report noticeReport) {
	var watches sync.WaitGroup
	for _, watched := range gceKeys {
		watches.Add(1)
		go func() {
			defer watches.Done()
			etag, heldWorked, heldFailed := "", false, 0
			pause := g.Interval
			for ctx.Err() == nil {
				held := ""
				if heldWorked || heldFailed < gceHeldTries {
					held = etag
				}
				value, next, err := g.read(ctx, watched.key, held)
				var notServed gceNotServed
				switch {
				case ctx.Err() != nil:
					return
				case errors.As(err, &notServed):
					logger.Info("gce-metadata-key-not-served", lager.Data{"key": watched.key})
					return
				case err != nil:
					if held != "" {
						heldFailed++
					}
					// The next read is a plain one, to learn the value again.
					etag = ""
					logger.Info("gce-metadata-read-failed", lager.Data{"key": watched.key, "error": err.Error(), "retry-in": pause.String()})
					if !sleepFor(ctx, pause) {
						return
					}
					pause = min(2*pause, max(g.MaxBackoff, g.Interval))
					continue
				}
				pause = g.Interval
				if held != "" {
					heldWorked, heldFailed = true, 0
				}
				etag = next
				taken := value == watched.taken
				report(watched.source, taken, fmt.Sprintf("GCE metadata %s is %s", watched.key, value))
				if taken && watched.final {
					return
				}
				if !sleepFor(ctx, g.Interval) {
					return
				}
			}
		}()
	}
	watches.Wait()
}

// sleepFor pauses and reports whether ctx is still live.
func sleepFor(ctx context.Context, pause time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(pause):
		return true
	}
}

// ---------------------------------------------------------------------------
// The daemon's own Node
// ---------------------------------------------------------------------------

// defaultTaintInterval is how often a daemon reads its own Node for a
// termination taint. The daemon's role grants get on nodes and no watch, so
// it asks; every daemon in the cluster does, so it asks seldom, and each at a
// time of its own (pause).
const defaultTaintInterval = 15 * time.Second

// NodeTaintNotice reads the daemon's own Node for a termination taint.
type NodeTaintNotice struct {
	Client   kubernetes.Interface
	Node     string
	Interval time.Duration
}

// Current reads the Node once and reports whether it carries a termination
// taint. A read that fails reports nothing.
func (n *NodeTaintNotice) Current(ctx context.Context, report noticeReport) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	node, err := n.Client.CoreV1().Nodes().Get(ctx, n.Node, metav1.GetOptions{})
	if err != nil {
		return err
	}
	key, tainted := terminationTaintOn(node)
	report(nodeTaintSource, tainted, fmt.Sprintf("node %s carries the taint %s", n.Node, key))
	return nil
}

// pause is the interval, a fifth more or less.
func (n *NodeTaintNotice) pause() time.Duration {
	interval := n.Interval
	if interval <= 0 {
		interval = defaultTaintInterval
	}
	return interval - interval/5 + time.Duration(rand.Int64N(int64(2*interval/5)+1))
}

// Watch reports, each time it reads the Node, whether it carries a
// termination taint, until ctx ends. A read that fails reports nothing.
func (n *NodeTaintNotice) Watch(ctx context.Context, logger lager.Logger, report noticeReport) {
	failing := false
	for sleepFor(ctx, n.pause()) {
		err := n.Current(ctx, report)
		if err != nil && !failing && ctx.Err() == nil {
			logger.Info("node-read-failed", lager.Data{"node": n.Node, "error": err.Error()})
		}
		failing = err != nil
	}
}

// nodeShuttingDown reports whether node says its machine is shutting down:
// the kubelet's graceful node shutdown turns the Ready condition away from
// True and says "node is shutting down" in it. Kubernetes gives that no
// structured form, so the words are what is read, in the reason and the
// message.
func nodeShuttingDown(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type != corev1.NodeReady || condition.Status == corev1.ConditionTrue {
			continue
		}
		said := strings.ToLower(condition.Reason + " " + condition.Message)
		return strings.Contains(said, "shutting down")
	}
	return false
}

// ---------------------------------------------------------------------------
// What a notice starts, and what its end undoes
// ---------------------------------------------------------------------------

// Evacuator mirrors what is unmirrored within the context it is given.
type Evacuator interface {
	Evacuate(context.Context) EvacuationResult
}

// NodeAdvertiser is what a NodeLabeler does for the handler: it says on the
// Node that it takes step pods, or that it is being taken and since when.
type NodeAdvertiser interface {
	AddLabel(context.Context) error
	Withdraw(context.Context, time.Time) error
}

// NoticeHandler holds the node withdrawn while any source gives notice.
//
// One goroutine (reconcile) writes the Node, and it is the only writer the
// daemon has between its start and its stop. It brings the Node to what it
// should say now -- withdrawn while any source gives notice, advertised
// otherwise -- one patch at a time: when a patch has returned and what the
// Node should say has changed meanwhile, it patches again. So a patch that is
// slow on its way is never overtaken by a later one. It asserts the same
// again every Refresh, with a notice and without one, which keeps the time
// of a notice fresh and puts right a label somebody else changed. A patch
// that fails is tried again for as long as it fails.
type NoticeHandler struct {
	Logger lager.Logger
	// Labeler withdraws the node and puts it back; nil for a daemon that
	// labels no node.
	Labeler NodeAdvertiser
	// Mirror is evacuated when a notice begins; nil for a daemon that
	// mirrors nothing.
	Mirror Evacuator
	// Window bounds the evacuation, and how long a patch that fails is tried
	// again at short intervals before it is tried at long ones.
	Window time.Duration
	// RetryDelay is the first pause after a patch of the Node that failed.
	RetryDelay time.Duration
	// Refresh is how often what the Node should say is written again.
	Refresh time.Duration
	// Metrics counts the notices, what the Node was brought to say and the
	// patches that failed; nil counts nothing.
	Metrics *metrics

	mu sync.Mutex
	// active is the sources that give notice now, and why.
	active map[string]string
	// generation changes each time the notice begins or ends, at changed.
	generation int
	changed    time.Time
	noticed    bool
	// settled is the generation the Node was last brought to, or that was
	// tried for the whole window without success.
	settled int
	// moved is signalled when settled changes or the handler is closed.
	moved *sync.Cond
	// kick wakes the reconciler when the generation changes.
	kick chan struct{}
	// ctx ends when the handler is closed.
	ctx    context.Context
	cancel context.CancelFunc
	// running is whether the reconciler is; done is closed when it has ended.
	running bool
	done    chan struct{}
	// work is the evacuations in flight.
	work sync.WaitGroup
}

func (h *NoticeHandler) window() time.Duration {
	if h.Window > 0 {
		return h.Window
	}
	return defaultNoticeWindow
}

func (h *NoticeHandler) retryDelay() time.Duration {
	if h.RetryDelay > 0 {
		return h.RetryDelay
	}
	return 250 * time.Millisecond
}

func (h *NoticeHandler) refresh() time.Duration {
	if h.Refresh > 0 {
		return h.Refresh
	}
	return noticeRefresh
}

// begin makes the handler ready and starts its reconciler, once. It is
// called with mu held and reports whether the handler is still open.
func (h *NoticeHandler) begin() bool {
	if h.ctx == nil {
		h.ctx, h.cancel = context.WithCancel(context.Background())
		h.moved = sync.NewCond(&h.mu)
		h.kick = make(chan struct{}, 1)
		h.active = map[string]string{}
	}
	if h.ctx.Err() != nil {
		return false
	}
	if h.done == nil && h.Labeler != nil {
		h.running = true
		h.done = make(chan struct{})
		go h.reconcile()
	}
	return true
}

// Run starts the reconciler for a Node that already says what it should: it
// asserts that again at each Refresh, and at once when a report changes it.
func (h *NoticeHandler) Run() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.begin()
}

// SetMirror gives the handler the mirror to evacuate, once there is one.
func (h *NoticeHandler) SetMirror(mirror Evacuator) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Mirror = mirror
}

// Noticed reports whether any source gives notice now.
func (h *NoticeHandler) Noticed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.noticed
}

// Report takes what one source says now. The first source to give notice has
// the node withdrawn and the mirror evacuated, in parallel; the last to take
// its notice back has the node put back. It returns at once.
func (h *NoticeHandler) Report(source string, active bool, why string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.begin() {
		return
	}
	if active {
		// A source that begins to give notice is counted; one that goes on
		// saying the same is the same notice.
		if _, already := h.active[source]; !already {
			h.Metrics.recordNotice(source)
		}
		h.active[source] = why
	} else {
		delete(h.active, source)
	}
	noticed := len(h.active) > 0
	if noticed == h.noticed {
		return
	}
	h.noticed = noticed
	h.Metrics.setUnderNotice(noticed)
	h.generation++
	h.changed = time.Now()
	select {
	case h.kick <- struct{}{}:
	default:
	}
	if !noticed {
		h.Logger.Info("preemption-notice-over", lager.Data{"source": source})
		return
	}
	at := h.changed
	h.Logger.Info("preemption-notice", lager.Data{"source": source, "why": why, "window": h.window().String()})
	if mirror := h.Mirror; mirror != nil {
		h.work.Add(1)
		go func() {
			defer h.work.Done()
			ctx, cancel := context.WithTimeout(context.Background(), h.window())
			defer cancel()
			result := mirror.Evacuate(ctx)
			h.Logger.Info("evacuated", lager.Data{
				"mirrored": result.Mirrored, "failed": result.Failed, "in-flight": result.InFlight,
				"took": time.Since(at).String(),
			})
		}()
	}
}

// settle records that the Node was brought to generation, or that the window
// was spent trying, and reports whether generation is still the handler's.
func (h *NoticeHandler) settle(generation int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if generation != h.generation {
		return false
	}
	if h.settled != generation {
		h.settled = generation
		h.moved.Broadcast()
	}
	return true
}

// reconcile is the one writer of the Node (see NoticeHandler).
func (h *NoticeHandler) reconcile() {
	defer func() {
		h.mu.Lock()
		h.running = false
		h.moved.Broadcast()
		h.mu.Unlock()
		close(h.done)
	}()
	h.mu.Lock()
	upToDate := h.settled == h.generation
	h.mu.Unlock()
	// next is how long to wait before the next patch.
	next := time.Duration(0)
	if upToDate {
		next = h.refresh()
	}
	wait := h.retryDelay()
	last, written, gaveUp := -1, false, false
	// withdrawn is what the Node was last brought to say. A handler starts
	// over a Node taken to be advertised, so the refresh of one that already
	// says what it should is no change, and a notice's first patch is one.
	withdrawn := false
	for {
		if next > 0 {
			select {
			case <-h.ctx.Done():
			case <-h.kick:
			case <-time.After(next):
			}
		}
		if h.ctx.Err() != nil {
			return
		}
		// What the Node should say, as of now; a change after this is seen
		// when the patch has returned.
		select {
		case <-h.kick:
		default:
		}
		h.mu.Lock()
		generation, noticed, changed := h.generation, h.noticed, h.changed
		h.mu.Unlock()
		if generation != last {
			last, written, gaveUp, wait = generation, false, false, h.retryDelay()
		}

		ctx, cancel := context.WithTimeout(h.ctx, 5*time.Second)
		var err error
		switch {
		case !noticed:
			err = h.Labeler.AddLabel(ctx)
		case written:
			// The notice still holds: its time is kept fresh.
			err = h.Labeler.Withdraw(ctx, time.Now())
		default:
			err = h.Labeler.Withdraw(ctx, changed)
		}
		cancel()
		if h.ctx.Err() != nil {
			return
		}
		if errors.Is(err, errNodeLabelRemoved) {
			// The daemon is on its way out and has said its last on the Node.
			return
		}
		if err != nil {
			// Tried again soon for the window, and seldom after it, until it
			// succeeds or what the Node should say changes.
			limit := 2 * time.Second
			if time.Since(changed) > h.window() {
				limit = 30 * time.Second
				if !gaveUp {
					gaveUp = true
					h.Logger.Error("failed-to-patch-node", err, lager.Data{"withdrawn": noticed, "tried-for": h.window().String()})
					h.settle(generation)
				}
			}
			h.Logger.Info("patch-node-failed", lager.Data{"withdrawn": noticed, "error": err.Error(), "retry-in": wait.String()})
			h.Metrics.recordNodePatchFailure(noticed)
			next = wait
			wait = min(2*wait, max(limit, h.retryDelay()))
			continue
		}
		written, wait = true, h.retryDelay()
		if withdrawn != noticed {
			withdrawn = noticed
			h.Metrics.recordNodeChange(withdrawn)
		}
		if h.settle(generation) {
			next = h.refresh()
		} else {
			next = 0
		}
	}
}

// Wait returns when what the last change of notice started has settled: the
// evacuation has ended, and the Node says what it should or the window was
// spent trying to make it.
func (h *NoticeHandler) Wait() {
	h.mu.Lock()
	for h.running && h.settled != h.generation && h.ctx.Err() == nil {
		h.moved.Wait()
	}
	h.mu.Unlock()
	h.work.Wait()
}

// Close stops the handler: it takes no further report, and when it returns
// the reconciler has ended and writes the Node no more. What is on the Node
// stays as it is.
func (h *NoticeHandler) Close() {
	h.mu.Lock()
	if h.ctx == nil {
		h.ctx, h.cancel = context.WithCancel(context.Background())
		h.moved = sync.NewCond(&h.mu)
		h.kick = make(chan struct{}, 1)
		h.active = map[string]string{}
	}
	h.cancel()
	h.moved.Broadcast()
	done := h.done
	h.mu.Unlock()
	if done != nil {
		<-done
	}
}

// ---------------------------------------------------------------------------
// Starting and stopping, as main does
// ---------------------------------------------------------------------------

// PreemptionNoticeConfig is what the daemon's notice handling is started with.
type PreemptionNoticeConfig struct {
	Logger  lager.Logger
	Client  kubernetes.Interface
	Node    string
	Labeler *NodeLabeler
	// GCEMode is --gce-preemption-notice: "auto" or "off".
	GCEMode string
	// Metadata is the metadata server to ask; nil for the machine's own.
	Metadata *GCEMetadata

	TaintInterval time.Duration
	Window        time.Duration
	RetryDelay    time.Duration
	// DetectDelay is the pause between tries to detect the metadata server.
	DetectDelay time.Duration
	// Metrics is the daemon's collectors; nil counts nothing.
	Metrics *metrics
}

// PreemptionNotice is the daemon's running notice handling.
type PreemptionNotice struct {
	config  PreemptionNoticeConfig
	handler *NoticeHandler
	stop    context.CancelFunc
	watches sync.WaitGroup
}

// StartPreemptionNotice decides, from what the sources say now, whether the
// daemon's node is advertised, and then watches the sources.
//
// A node no source gives notice for is given the ready label, and an error
// there is the caller's to end on, as it was. A node a source gives notice
// for is not advertised: it is withdrawn, as if the notice had just come,
// and is put back when the notice is taken back. So a daemon restarted
// inside its machine's last seconds does not offer the node again, and a
// machine recreated under a Node object that still carries the taint is
// offered once the taint is lifted. A source that cannot be read at start
// gives no notice.
func StartPreemptionNotice(ctx context.Context, config PreemptionNoticeConfig) (*PreemptionNotice, error) {
	if config.GCEMode != "auto" && config.GCEMode != "off" {
		return nil, fmt.Errorf("--gce-preemption-notice is %q, want auto or off", config.GCEMode)
	}
	if config.Metadata == nil {
		config.Metadata = NewGCEMetadata()
	}
	if config.DetectDelay <= 0 {
		config.DetectDelay = 2 * time.Second
	}
	logger := config.Logger.Session("preemption-notice")
	notice := &PreemptionNotice{config: config, handler: &NoticeHandler{
		Logger: logger, Window: config.Window, RetryDelay: config.RetryDelay, Metrics: config.Metrics,
	}}
	if config.Labeler != nil {
		notice.handler.Labeler = config.Labeler
	}
	taints := &NodeTaintNotice{Client: config.Client, Node: config.Node, Interval: config.TaintInterval}

	// What the sources say now, before the node is advertised.
	initial := map[string]string{}
	note := func(source string, active bool, why string) {
		if active {
			initial[source] = why
		}
	}
	if err := taints.Current(ctx, note); err != nil {
		logger.Info("node-read-failed", lager.Data{"node": config.Node, "error": err.Error()})
	}
	detected := false
	if config.GCEMode == "auto" {
		if detected = config.Metadata.Detect(ctx); detected {
			config.Metadata.Current(ctx, note)
		}
	}
	if len(initial) == 0 {
		if err := config.Labeler.AddLabel(ctx); err != nil {
			return nil, err
		}
	} else {
		logger.Info("node-held-back", lager.Data{"node": config.Node, "notice": initial})
		for source, why := range initial {
			notice.handler.Report(source, true, why)
		}
	}
	// From here on the handler's reconciler is the one writer of the Node.
	notice.handler.Run()

	watchCtx, stop := context.WithCancel(context.Background())
	notice.stop = stop
	notice.watches.Add(1)
	go func() {
		defer notice.watches.Done()
		taints.Watch(watchCtx, logger.Session("node-taint"), notice.handler.Report)
	}()
	if config.GCEMode == "auto" {
		notice.watches.Add(1)
		go func() {
			defer notice.watches.Done()
			gceLogger := logger.Session("gce-metadata")
			// A pod's network can come up a moment after its process.
			for try := 1; !detected && try < 3; try++ {
				if !sleepFor(watchCtx, config.DetectDelay) {
					return
				}
				detected = config.Metadata.Detect(watchCtx)
			}
			if !detected {
				gceLogger.Info("not-watching", lager.Data{"reason": "no metadata server answers as Google's with instance/preempted"})
				return
			}
			gceLogger.Info("watching", lager.Data{"metadata": config.Metadata.BaseURL})
			config.Metadata.Watch(watchCtx, gceLogger, notice.handler.Report)
		}()
	}
	return notice, nil
}

// SetMirror gives the notice handling the mirror to evacuate.
func (n *PreemptionNotice) SetMirror(mirror Evacuator) {
	if mirror != nil {
		n.handler.SetMirror(mirror)
	}
}

// stoppingReads is how many times, half a second apart, a stopping daemon
// reads its Node for word that the node is shutting down: the kubelet's
// status can reach the API server a moment after its signal reaches the pod.
const stoppingReads = 4

// Stopping is called when the daemon is told to stop. The sources are
// watched no more, so nothing puts the node back from here on. Then the Node
// is read: SIGTERM comes with a node shutdown and with a rollout of the
// DaemonSet alike, and only the Node tells them apart. A Node that says it is
// shutting down, or carries a termination taint, makes the stop a notice:
// the node is marked and the mirror evacuated. A Node that says neither, or
// cannot be read, is marked with nothing. It returns when that has settled
// or ctx ends.
func (n *PreemptionNotice) Stopping(ctx context.Context) {
	n.stop()
	n.watches.Wait()
	logger := n.config.Logger.Session("preemption-notice")
	ready := 0
	for read := 0; read < stoppingReads && !n.handler.Noticed(); read++ {
		if read > 0 && !sleepFor(ctx, 500*time.Millisecond) {
			break
		}
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		node, err := n.config.Client.CoreV1().Nodes().Get(readCtx, n.config.Node, metav1.GetOptions{})
		cancel()
		if err != nil {
			logger.Info("node-read-failed", lager.Data{"node": n.config.Node, "error": err.Error()})
			continue
		}
		if nodeShuttingDown(node) {
			n.handler.Report(nodeShutdownSource, true, fmt.Sprintf("node %s says it is shutting down", n.config.Node))
		} else if key, tainted := terminationTaintOn(node); tainted {
			n.handler.Report(nodeTaintSource, true, fmt.Sprintf("node %s carries the taint %s", n.config.Node, key))
		} else if nodeReadyNow(node) {
			// A node that is Ready is not shutting down: a rollout. It is
			// read once more, for a kubelet whose word had not arrived.
			if ready++; ready >= 2 {
				break
			}
		}
	}
	settled := make(chan struct{})
	go func() { n.handler.Wait(); close(settled) }()
	select {
	case <-settled:
	case <-ctx.Done():
	}
	n.handler.Close()
}

// Close ends the watches and the handler. What is on the Node stays.
func (n *PreemptionNotice) Close() {
	n.stop()
	n.watches.Wait()
	n.handler.Close()
}

func nodeReadyNow(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// drainMirror is what the daemon does with its mirror when it is told to
// stop: what failed before is tried once more and what is queued is sent at
// once rather than in turn, for the daemon may be on a node that is shutting
// down; then the pool is stopped.
func drainMirror(ctx context.Context, logger lager.Logger, mirror *Mirror) {
	result := mirror.Evacuate(ctx)
	logger.Info("mirror-evacuated", lager.Data{"mirrored": result.Mirrored, "failed": result.Failed, "in-flight": result.InFlight})
	mirror.Stop()
}
