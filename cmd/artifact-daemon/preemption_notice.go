package main

// Notice that this daemon's node is being taken, and what the daemon does in
// the time the notice gives (ADR-0017).
//
// Two sources, both about this node only:
//
//   - NodeTaintNotice: a termination taint on the daemon's own Node, read
//     with the get on nodes the daemon already has. No cloud API.
//   - GCEMetadata: the machine's own metadata server, where one answers as
//     Google's. instance/preempted turns TRUE when a Spot VM is preempted, and
//     instance/maintenance-event says when host maintenance will terminate
//     the machine. Off Compute Engine nothing answers and nothing is watched.
//
// On the first notice (NoticeHandler) the daemon, at once and in parallel:
//
//   - takes the artifact-cache ready label off its Node, so no new step pod is
//     placed there, and writes the time of the notice on the Node
//     (PreemptionNoticeAnnotation), which is how the web knows a step pod
//     lost there was preempted;
//   - mirrors every output it was asked to mirror and has not
//     (Mirror.Evacuate), so that a later step finds a copy on a peer.
//
// It changes no Pod: the daemon reads this node's Pods and has no verb that
// changes one, and the notice is the node's, so the Node carries it.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"code.cloudfoundry.org/lager/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// PreemptionNoticeAnnotation is written on the daemon's Node with the time
// (RFC 3339) the daemon had notice that the node is being taken. The web
// reads it (atc/worker/jetbridge/node_notice.go: preemptionAnnotation) and
// believes it for a quarter of an hour. AddLabel clears it when a daemon
// starts, for a Node object that outlived its machine.
const PreemptionNoticeAnnotation = "concourse-ci.org/preemption-notice"

// terminationTaints are the taints on a Node that say its machine is being
// taken. The web reads the same list (node_notice.go: terminationTaints).
var terminationTaints = []string{
	"cloud.google.com/impending-node-termination",
}

// defaultNoticeWindow bounds the evacuation a notice starts. A preempted GCE
// Spot VM is powered off 30 seconds after its notice; on GKE the kubelet's
// node shutdown ends the daemon's own pod sooner than that, and the daemon's
// SIGTERM handling then has what is left of --shutdown-timeout.
const defaultNoticeWindow = 30 * time.Second

// ---------------------------------------------------------------------------
// GCE metadata
// ---------------------------------------------------------------------------

const (
	gceMetadataFlavorHeader = "Metadata-Flavor"
	gceMetadataFlavor       = "Google"
	gcePreemptedKey         = "instance/preempted"
	gceMaintenanceEventKey  = "instance/maintenance-event"
	// gceWaitSeconds is how long one waiting read is left open server-side.
	gceWaitSeconds = 30
)

// GCEMetadata reads the Compute Engine metadata server of the machine the
// daemon runs on.
type GCEMetadata struct {
	// BaseURL is the server's address, with no path.
	BaseURL string
	Client  *http.Client
	// Interval is the least time between two reads of one key.
	Interval time.Duration
}

// NewGCEMetadata addresses the metadata server by the name every Compute
// Engine machine resolves, or by GCE_METADATA_HOST where that is set. Off
// Compute Engine the name does not resolve, so detection fails fast.
func NewGCEMetadata() *GCEMetadata {
	host := os.Getenv("GCE_METADATA_HOST")
	if host == "" {
		host = "metadata.google.internal"
	}
	return &GCEMetadata{BaseURL: "http://" + host, Client: &http.Client{}, Interval: time.Second}
}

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
// instance/preempted. Anything else -- no answer, another cloud's server, a
// server that proxies only part of the metadata -- is no source of notice.
func (g *GCEMetadata) Detect(ctx context.Context) bool {
	_, _, err := g.read(ctx, gcePreemptedKey, "")
	return err == nil
}

// AwaitNotice returns what the metadata said once it says the machine is
// being taken, or false when ctx ends. A read that fails is tried again and is
// never a notice.
func (g *GCEMetadata) AwaitNotice(ctx context.Context, logger lager.Logger) (string, bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	noticed := make(chan string, 2)
	watch := func(key string, taken func(string) bool) {
		etag, waits, failing := "", true, false
		for ctx.Err() == nil {
			held := ""
			if waits {
				held = etag
			}
			value, next, err := g.read(ctx, key, held)
			switch {
			case err != nil && ctx.Err() != nil:
				return
			case err != nil:
				if held != "" {
					// A server that does not hold a request open for this
					// key is asked plainly from here on.
					waits = false
				}
				if !failing {
					logger.Info("gce-metadata-read-failed", lager.Data{"key": key, "error": err.Error()})
				}
				failing = true
			default:
				failing, etag = false, next
				if taken(value) {
					noticed <- fmt.Sprintf("GCE metadata %s is %s", key, value)
					return
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(g.Interval):
			}
		}
	}
	go watch(gcePreemptedKey, func(value string) bool { return value == "TRUE" })
	go watch(gceMaintenanceEventKey, func(value string) bool { return value == "TERMINATE_ON_HOST_MAINTENANCE" })
	select {
	case source := <-noticed:
		return source, true
	case <-ctx.Done():
		return "", false
	}
}

// ---------------------------------------------------------------------------
// The daemon's own Node
// ---------------------------------------------------------------------------

// NodeTaintNotice reads the daemon's own Node for a termination taint. It
// polls: the daemon has get on nodes and no watch.
type NodeTaintNotice struct {
	Client   kubernetes.Interface
	Node     string
	Interval time.Duration
}

// AwaitNotice returns which taint the node carries once it carries one, or
// false when ctx ends. A read that fails is tried again.
func (n *NodeTaintNotice) AwaitNotice(ctx context.Context, logger lager.Logger) (string, bool) {
	interval := n.Interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	failing := false
	for {
		readCtx, cancel := context.WithTimeout(ctx, interval+2*time.Second)
		node, err := n.Client.CoreV1().Nodes().Get(readCtx, n.Node, metav1.GetOptions{})
		cancel()
		if err != nil {
			if !failing && ctx.Err() == nil {
				logger.Info("node-read-failed", lager.Data{"node": n.Node, "error": err.Error()})
			}
			failing = true
		} else {
			failing = false
			for _, taint := range node.Spec.Taints {
				for _, key := range terminationTaints {
					if taint.Key == key {
						return fmt.Sprintf("node %s carries the taint %s", n.Node, key), true
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", false
		case <-time.After(interval):
		}
	}
}

// ---------------------------------------------------------------------------
// What a notice starts
// ---------------------------------------------------------------------------

// Evacuator mirrors what is unmirrored within the context it is given.
type Evacuator interface {
	Evacuate(context.Context) EvacuationResult
}

// NoticeHandler acts on the first notice it is given and on no other.
type NoticeHandler struct {
	Logger lager.Logger
	// Labeler withdraws the node; nil for a daemon that labels no node.
	Labeler *NodeLabeler
	// Mirror is evacuated; nil for a daemon that mirrors nothing.
	Mirror Evacuator
	// Window bounds the evacuation.
	Window time.Duration

	once sync.Once
	work sync.WaitGroup
}

// Notice withdraws the node and evacuates the mirror, in parallel, and
// returns at once. The evacuation does not wait for the API server.
func (h *NoticeHandler) Notice(source string) {
	h.once.Do(func() {
		at := time.Now()
		window := h.Window
		if window <= 0 {
			window = defaultNoticeWindow
		}
		h.Logger.Info("preemption-notice", lager.Data{"source": source, "window": window.String()})
		if h.Labeler != nil {
			h.work.Add(1)
			go func() {
				defer h.work.Done()
				ctx, cancel := context.WithTimeout(context.Background(), window)
				defer cancel()
				if err := h.Labeler.Withdraw(ctx, at); err != nil {
					h.Logger.Error("failed-to-withdraw-node", err)
				}
			}()
		}
		if h.Mirror != nil {
			h.work.Add(1)
			go func() {
				defer h.work.Done()
				ctx, cancel := context.WithTimeout(context.Background(), window)
				defer cancel()
				result := h.Mirror.Evacuate(ctx)
				h.Logger.Info("evacuated", lager.Data{
					"mirrored": result.Mirrored, "failed": result.Failed, "in-flight": result.InFlight,
					"took": time.Since(at).String(),
				})
			}()
		}
	})
}

// Wait returns when what a notice started has ended.
func (h *NoticeHandler) Wait() { h.work.Wait() }
