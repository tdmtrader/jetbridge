package main

import (
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// metrics holds the artifact-daemon Prometheus collectors. They live on a
// dedicated registry (not the global default) so each Server instance — and
// each test — is isolated.
type metrics struct {
	registry        *prometheus.Registry
	resolveRequests *prometheus.CounterVec
	refusals        *prometheus.CounterVec
	resolveDuration *prometheus.HistogramVec
	peerFetch       *prometheus.CounterVec

	// What the daemon does about notice that its node is being taken
	// (ADR-0018). Every label below is a closed set.
	preemptionNotices *prometheus.CounterVec
	nodeUnderNotice   prometheus.Gauge
	nodeChanges       *prometheus.CounterVec
	nodePatchFailures *prometheus.CounterVec
	evacuations       prometheus.Counter
	evacuationKeys    *prometheus.CounterVec

	unmirroredOnce sync.Once
}

// The sources a notice is counted under, the changes of what the Node says,
// the patches that can fail and what an evacuation did with a key: the label
// values of the families below, each a closed set.
var (
	noticeSourceLabels = map[string]string{
		gcePreemptedSource:   "gce_preempted",
		gceMaintenanceSource: "gce_maintenance_event",
		nodeTaintSource:      "node_taint",
		nodeShutdownSource:   "node_shutdown",
	}
	nodeChangeLabels       = []string{"withdrawn", "restored"}
	nodePatchLabels        = []string{"withdraw", "advertise"}
	evacuationOutcomeLabel = []string{"mirrored", "failed", "in_flight"}
)

// newMetrics builds and registers the daemon metric collectors.
func newMetrics() *metrics {
	reg := prometheus.NewRegistry()
	m := &metrics{
		registry: reg,
		resolveRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "artifact_daemon",
			Name:      "resolve_requests_total",
			Help:      "Total artifact resolve requests, by resolution method (registry/filesystem/peer/exhausted) and status (ok/error/not_found).",
		}, []string{"method", "status"}),
		resolveDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "artifact_daemon",
			Name:      "resolve_duration_seconds",
			Help:      "Artifact resolve duration in seconds, by resolution method.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"method"}),
		refusals: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "artifact_daemon",
			Name:      "refusals_total",
			Help:      "Requests refused, by route and reason. Every refusal is a build that failed or a caller that was turned away, and none of them were visible before this existed. Both labels are BOUNDED SETS -- never derive a label from a key, path or error string, which would give this metric one series per request.",
		}, []string{"route", "reason"}),
		peerFetch: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "artifact_daemon",
			Name:      "peer_fetch_total",
			Help:      "Total cross-node peer artifact fetches, by status (ok/error).",
		}, []string{"status"}),
		preemptionNotices: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "artifact_daemon",
			Name:      "preemption_notices_total",
			Help:      "Times a source began to give notice that this daemon's node is being taken, by source (gce_preempted/gce_maintenance_event/node_taint/node_shutdown/other). A source that goes on giving the same notice is counted once.",
		}, []string{"source"}),
		nodeUnderNotice: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "artifact_daemon",
			Name:      "node_under_notice",
			Help:      "1 while any source gives notice that this daemon's node is being taken and the daemon holds the node withdrawn from new step pods; 0 otherwise.",
		}),
		nodeChanges: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "artifact_daemon",
			Name:      "node_advertisement_changes_total",
			Help:      "Times the daemon changed what its Node says: withdrawn (ready label taken off and the notice written, on notice) or restored (label put back and the notice cleared, when the notice was taken back).",
		}, []string{"change"}),
		nodePatchFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "artifact_daemon",
			Name:      "node_patch_failures_total",
			Help:      "Patches of the daemon's own Node that failed, by what the patch was to do (withdraw/advertise). Each is tried again; a counter that keeps rising is a node that does not say what it should.",
		}, []string{"patch"}),
		evacuations: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "artifact_daemon",
			Name:      "evacuations_total",
			Help:      "Evacuations of the mirror: on notice that the node is being taken, and when the daemon is told to stop.",
		}),
		evacuationKeys: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "artifact_daemon",
			Name:      "evacuation_keys_total",
			Help:      "Outputs an evacuation took, by outcome: mirrored (reached a peer that is staying, or had nothing to send), failed (no peer took it or the window ended; it stays unmirrored), in_flight (already being sent by the pool and left to it).",
		}, []string{"outcome"}),
	}
	reg.MustRegister(m.resolveRequests, m.refusals, m.resolveDuration, m.peerFetch,
		m.preemptionNotices, m.nodeUnderNotice, m.nodeChanges, m.nodePatchFailures, m.evacuations, m.evacuationKeys)

	// Initialize peer-fetch series to 0 so the family is always scrapeable and
	// rate() works from the first fetch (CounterVecs emit no series until a
	// label set is observed).
	m.peerFetch.WithLabelValues("ok")
	m.peerFetch.WithLabelValues("error")

	// The same for the notice families: a rate() over a preemption that has
	// not happened yet reads 0, not "no data".
	for _, source := range noticeSourceLabels {
		m.preemptionNotices.WithLabelValues(source)
	}
	for _, change := range nodeChangeLabels {
		m.nodeChanges.WithLabelValues(change)
	}
	for _, patch := range nodePatchLabels {
		m.nodePatchFailures.WithLabelValues(patch)
	}
	for _, outcome := range evacuationOutcomeLabel {
		m.evacuationKeys.WithLabelValues(outcome)
	}

	return m
}

// recordResolve records the outcome of a single resolveOne call. A nil receiver
// is a no-op so Servers constructed without metrics stay safe.
func (m *metrics) recordResolve(method, status string, d time.Duration) {
	if m == nil {
		return
	}
	if method == "" {
		method = "unknown"
	}
	if status == "" {
		status = "unknown"
	}
	m.resolveRequests.WithLabelValues(method, status).Inc()
	m.resolveDuration.WithLabelValues(method).Observe(d.Seconds())
	if method == "peer" {
		m.peerFetch.WithLabelValues(status).Inc()
	}
}

// handler returns the Prometheus scrape handler for these metrics.
func (m *metrics) handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

func (m *metrics) recordRefusal(route, reason string) {
	if m == nil {
		return
	}
	if route == "" {
		route = "unknown"
	}
	if reason == "" {
		reason = "unknown"
	}
	m.refusals.WithLabelValues(route, reason).Inc()
}

// recordNotice counts a source that began to give notice. A source the
// daemon does not know is counted as "other": the label is a closed set.
func (m *metrics) recordNotice(source string) {
	if m == nil {
		return
	}
	label, known := noticeSourceLabels[source]
	if !known {
		label = "other"
	}
	m.preemptionNotices.WithLabelValues(label).Inc()
}

// setUnderNotice says whether any source gives notice now.
func (m *metrics) setUnderNotice(noticed bool) {
	if m == nil {
		return
	}
	if noticed {
		m.nodeUnderNotice.Set(1)
		return
	}
	m.nodeUnderNotice.Set(0)
}

// recordNodeChange counts a patch that changed what the Node says:
// withdrawn is true for a withdrawal, false for a restoration.
func (m *metrics) recordNodeChange(withdrawn bool) {
	if m == nil {
		return
	}
	if withdrawn {
		m.nodeChanges.WithLabelValues("withdrawn").Inc()
		return
	}
	m.nodeChanges.WithLabelValues("restored").Inc()
}

// recordNodePatchFailure counts a patch of the Node that failed: withdraw
// is true for a withdrawal, false for an advertisement.
func (m *metrics) recordNodePatchFailure(withdraw bool) {
	if m == nil {
		return
	}
	if withdraw {
		m.nodePatchFailures.WithLabelValues("withdraw").Inc()
		return
	}
	m.nodePatchFailures.WithLabelValues("advertise").Inc()
}

// recordEvacuation counts one evacuation and what it did with its keys.
func (m *metrics) recordEvacuation(result EvacuationResult) {
	if m == nil {
		return
	}
	m.evacuations.Inc()
	m.evacuationKeys.WithLabelValues("mirrored").Add(float64(result.Mirrored))
	m.evacuationKeys.WithLabelValues("failed").Add(float64(result.Failed))
	m.evacuationKeys.WithLabelValues("in_flight").Add(float64(result.InFlight))
}

// watchUnmirrored publishes count, the outputs the daemon was asked to
// mirror and has not, as a gauge read at each scrape. The first mirror to
// ask is the one that is read.
func (m *metrics) watchUnmirrored(count func() int) {
	if m == nil {
		return
	}
	m.unmirroredOnce.Do(func() {
		m.registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: "artifact_daemon",
			Name:      "unmirrored_keys",
			Help:      "Outputs the daemon was asked to mirror and has not: queued, being sent, or failed. One that failed is tried again only by an evacuation, so a level that stays above 0 is outputs with one copy, on this node.",
		}, func() float64 { return float64(count()) }))
	})
}

// Refusal reasons. A BOUNDED SET, because they are Prometheus labels: deriving
// one from a key, path or error string would give the metric a series per
// request and eventually take the scrape down.
const (
	reasonInvalidKey     = "invalid_key"
	reasonUncontained    = "uncontained_path"
	reasonStructuralName = "structural_name"
	reasonInvalidJSON    = "invalid_json"
	reasonMissingField   = "missing_field"
	reasonBodyTooLarge   = "body_too_large"
	reasonCapability     = "capability"
	reasonArchive        = "archive"
	reasonNotFound       = "not_found"
	reasonNotDirectory   = "not_directory"
	reasonClientCert     = "client_cert"
	reasonSymlinkedPath  = "symlinked_path"

	// The output plane's hold. This daemon has no output-bucket credential and
	// no business changing a capture's state, but its destructive paths can be
	// pointed at a source some capture is about to seal -- so it asks the
	// read-only ledger classifier first and refuses under this label.
	reasonCaptureHeld = "capture_held"
)

// refusalRoute is the bounded route label for a refusal.
//
// Taken from r.Pattern — the pattern the request MATCHED in the mux — not from
// r.URL.Path, which contains the artifact key and would give the metric a
// series per request. Using the registered pattern also means a new route
// labels itself correctly instead of falling into a catch-all.
//
// It is why this function does not read the request URL: an architecture guard
// keeps URL reads confined to requestKey so a key is derived in exactly one
// place, and that guard caught an earlier version of this that scanned the path.
func refusalRoute(r *http.Request) string {
	if r == nil || r.Pattern == "" {
		return "unknown"
	}
	return r.Pattern
}
