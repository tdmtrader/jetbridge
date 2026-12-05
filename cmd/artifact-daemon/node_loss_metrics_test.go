package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// What an operator on preemptible nodes reads off a daemon's /metrics: how
// often each source gave notice, whether the node was withdrawn and put
// back, whether the Node could be patched, and what an evacuation did.

// daemonMetric reads one series of the daemon's registry: 0 when it is not
// there.
func daemonMetric(t *testing.T, m *metrics, family string, labels map[string]string) float64 {
	t.Helper()
	families, err := m.registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, gathered := range families {
		if gathered.GetName() != family {
			continue
		}
	series:
		for _, metric := range gathered.GetMetric() {
			have := map[string]string{}
			for _, label := range metric.GetLabel() {
				have[label.GetName()] = label.GetValue()
			}
			for name, value := range labels {
				if have[name] != value {
					continue series
				}
			}
			if metric.GetGauge() != nil {
				return metric.GetGauge().GetValue()
			}
			return metric.GetCounter().GetValue()
		}
	}
	return 0
}

func expectDaemonMetric(t *testing.T, m *metrics, family string, labels map[string]string, want float64) {
	t.Helper()
	if got := daemonMetric(t, m, family, labels); got != want {
		t.Errorf("%s%v = %v, want %v", family, labels, got, want)
	}
}

func TestNoticeMetrics_ASourceThatBeginsToGiveNoticeIsCountedOnceAndTheNodeSaysItIsUnderNotice(t *testing.T) {
	client := fake.NewSimpleClientset(labelledNode("mine"))
	handler := testHandler(client, "mine", &evacuatorDouble{})
	handler.Metrics = newMetrics()
	defer handler.Close()

	handler.Report(gcePreemptedSource, true, "GCE metadata instance/preempted is TRUE")
	// The same source saying the same again is the same notice.
	handler.Report(gcePreemptedSource, true, "GCE metadata instance/preempted is TRUE")
	handler.Report(nodeTaintSource, true, "the taint")
	handler.Wait()

	m := handler.Metrics
	expectDaemonMetric(t, m, "artifact_daemon_preemption_notices_total", map[string]string{"source": "gce_preempted"}, 1)
	expectDaemonMetric(t, m, "artifact_daemon_preemption_notices_total", map[string]string{"source": "node_taint"}, 1)
	expectDaemonMetric(t, m, "artifact_daemon_preemption_notices_total", map[string]string{"source": "gce_maintenance_event"}, 0)
	expectDaemonMetric(t, m, "artifact_daemon_node_under_notice", nil, 1)
	// Two sources, one withdrawal.
	expectDaemonMetric(t, m, "artifact_daemon_node_advertisement_changes_total", map[string]string{"change": "withdrawn"}, 1)
	expectDaemonMetric(t, m, "artifact_daemon_node_advertisement_changes_total", map[string]string{"change": "restored"}, 0)

	handler.Report(gcePreemptedSource, false, "")
	handler.Wait()
	expectDaemonMetric(t, m, "artifact_daemon_node_under_notice", nil, 1)
	handler.Report(nodeTaintSource, false, "")
	handler.Wait()
	expectDaemonMetric(t, m, "artifact_daemon_node_under_notice", nil, 0)
	expectDaemonMetric(t, m, "artifact_daemon_node_advertisement_changes_total", map[string]string{"change": "restored"}, 1)

	// A source that gives notice again after taking it back is a new notice.
	handler.Report(nodeTaintSource, true, "the taint again")
	handler.Wait()
	expectDaemonMetric(t, m, "artifact_daemon_preemption_notices_total", map[string]string{"source": "node_taint"}, 2)
	expectDaemonMetric(t, m, "artifact_daemon_node_advertisement_changes_total", map[string]string{"change": "withdrawn"}, 2)
}

// The label is a closed set: a source the daemon does not know by name does
// not become a series of its own.
func TestNoticeMetrics_AnUnknownSourceIsCountedAsOther(t *testing.T) {
	handler := testHandler(fake.NewSimpleClientset(labelledNode("mine")), "mine", &evacuatorDouble{})
	handler.Metrics = newMetrics()
	defer handler.Close()
	handler.Report("something-new", true, "a test")
	handler.Wait()
	expectDaemonMetric(t, handler.Metrics, "artifact_daemon_preemption_notices_total", map[string]string{"source": "other"}, 1)
	expectDaemonMetric(t, handler.Metrics, "artifact_daemon_preemption_notices_total", map[string]string{"source": "something-new"}, 0)
}

func TestNoticeMetrics_ARefreshOfANodeThatAlreadySaysWhatItShouldIsNoChange(t *testing.T) {
	client := fake.NewSimpleClientset(labelledNode("mine"))
	handler := testHandler(client, "mine", &evacuatorDouble{})
	handler.Metrics = newMetrics()
	handler.Refresh = 5 * time.Millisecond
	defer handler.Close()
	var patches atomic.Int32
	client.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, apiruntime.Object, error) {
		patches.Add(1)
		return false, nil, nil
	})

	handler.Run()
	eventually(t, "the node is asserted again", func() bool { return patches.Load() >= 3 })
	expectDaemonMetric(t, handler.Metrics, "artifact_daemon_node_advertisement_changes_total", map[string]string{"change": "restored"}, 0)

	handler.Report(nodeTaintSource, true, "the taint")
	handler.Wait()
	before := patches.Load()
	eventually(t, "the notice is written again", func() bool { return patches.Load() >= before+3 })
	expectDaemonMetric(t, handler.Metrics, "artifact_daemon_node_advertisement_changes_total", map[string]string{"change": "withdrawn"}, 1)
}

func TestNoticeMetrics_APatchOfTheNodeThatFailsIsCountedByWhatItWasToDo(t *testing.T) {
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
	handler.Metrics = newMetrics()
	defer handler.Close()

	handler.Report(nodeTaintSource, true, "the taint")
	handler.Wait()
	m := handler.Metrics
	expectDaemonMetric(t, m, "artifact_daemon_node_patch_failures_total", map[string]string{"patch": "withdraw"}, 3)
	expectDaemonMetric(t, m, "artifact_daemon_node_patch_failures_total", map[string]string{"patch": "advertise"}, 0)
	expectDaemonMetric(t, m, "artifact_daemon_node_advertisement_changes_total", map[string]string{"change": "withdrawn"}, 1)

	failures.Store(2)
	handler.Report(nodeTaintSource, false, "")
	handler.Wait()
	expectDaemonMetric(t, m, "artifact_daemon_node_patch_failures_total", map[string]string{"patch": "advertise"}, 2)
	expectDaemonMetric(t, m, "artifact_daemon_node_advertisement_changes_total", map[string]string{"change": "restored"}, 1)
}

// The wiring main uses: a stop while the Node says it is shutting down is a
// notice from the node-shutdown source, and a daemon that starts under a
// taint counts the taint.
func TestNoticeMetrics_AStopWhileTheNodeShutsDownIsCountedAsANodeShutdownNotice(t *testing.T) {
	client := fake.NewSimpleClientset(shuttingDownNode("mine"))
	logger := lagertest.NewTestLogger("wiring")
	m := newMetrics()
	notice, err := StartPreemptionNotice(context.Background(), PreemptionNoticeConfig{
		Logger: logger, Client: client, Node: "mine", Labeler: NewNodeLabeler(logger, client, "mine", testLabel),
		GCEMode: "off", TaintInterval: 10 * time.Millisecond,
		Window: 2 * time.Second, RetryDelay: 5 * time.Millisecond, DetectDelay: 5 * time.Millisecond,
		Metrics: m,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(notice.Close)
	expectDaemonMetric(t, m, "artifact_daemon_preemption_notices_total", map[string]string{"source": "node_shutdown"}, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	notice.Stopping(ctx)
	expectDaemonMetric(t, m, "artifact_daemon_preemption_notices_total", map[string]string{"source": "node_shutdown"}, 1)
	expectDaemonMetric(t, m, "artifact_daemon_node_advertisement_changes_total", map[string]string{"change": "withdrawn"}, 1)
}

func TestEvacuationMetrics_AnEvacuationIsCountedWithWhatItDidWithEachKey(t *testing.T) {
	peer := newEvacuationPeer(t, "h-big/out")
	mirror := newEvacuationMirror(t, peer, 1, "h-big/out", "h-small/out")
	m := newMetrics()
	mirror.useMetrics(m)
	// The worker is busy elsewhere, so both are still queued.
	block := make(chan struct{})
	mirror.pool.Submit(func() { <-block })
	mirror.Trigger(context.Background(), "h-big/out")
	mirror.Trigger(context.Background(), "h-small/out")
	expectDaemonMetric(t, m, "artifact_daemon_unmirrored_keys", nil, 2)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	mirror.Evacuate(ctx)

	expectDaemonMetric(t, m, "artifact_daemon_evacuations_total", nil, 1)
	expectDaemonMetric(t, m, "artifact_daemon_evacuation_keys_total", map[string]string{"outcome": "mirrored"}, 1)
	expectDaemonMetric(t, m, "artifact_daemon_evacuation_keys_total", map[string]string{"outcome": "failed"}, 1)
	expectDaemonMetric(t, m, "artifact_daemon_evacuation_keys_total", map[string]string{"outcome": "in_flight"}, 0)
	// The one that failed is still the daemon's to mirror.
	expectDaemonMetric(t, m, "artifact_daemon_unmirrored_keys", nil, 1)

	close(block)
	close(peer.hold["h-big/out"])
	mirror.Stop()
}

// Every family is on the page from the start, at zero, so that a rate() over
// a preemption that has not happened reads 0 and an alert on it is not
// "no data".
func TestNoticeMetrics_EveryFamilyIsScrapeableBeforeAnythingHappens(t *testing.T) {
	recorder := httptest.NewRecorder()
	newMetrics().handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	ts := recorder.Body.String()
	for _, series := range []string{
		`artifact_daemon_preemption_notices_total{source="gce_preempted"} 0`,
		`artifact_daemon_preemption_notices_total{source="gce_maintenance_event"} 0`,
		`artifact_daemon_preemption_notices_total{source="node_taint"} 0`,
		`artifact_daemon_preemption_notices_total{source="node_shutdown"} 0`,
		`artifact_daemon_node_under_notice 0`,
		`artifact_daemon_node_advertisement_changes_total{change="withdrawn"} 0`,
		`artifact_daemon_node_advertisement_changes_total{change="restored"} 0`,
		`artifact_daemon_node_patch_failures_total{patch="withdraw"} 0`,
		`artifact_daemon_node_patch_failures_total{patch="advertise"} 0`,
		`artifact_daemon_evacuations_total 0`,
		`artifact_daemon_evacuation_keys_total{outcome="mirrored"} 0`,
		`artifact_daemon_evacuation_keys_total{outcome="failed"} 0`,
		`artifact_daemon_evacuation_keys_total{outcome="in_flight"} 0`,
	} {
		if !strings.Contains(ts, series) {
			t.Errorf("/metrics does not carry %s", series)
		}
	}
}

// The notice handling starts before the server is built, so main makes the
// collectors first and gives them to both: what the notice counted is on the
// page the server serves.
func TestNoticeMetrics_TheServerServesTheCollectorsItIsGiven(t *testing.T) {
	server, err := NewServer(lagertest.NewTestLogger("daemon"), t.TempDir(), "mine", make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	m := newMetrics()
	m.recordNotice(gcePreemptedSource)
	server.UseMetrics(m)

	recorder := httptest.NewRecorder()
	server.MetricsHandler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if want := `artifact_daemon_preemption_notices_total{source="gce_preempted"} 1`; !strings.Contains(recorder.Body.String(), want) {
		t.Errorf("/metrics does not carry %s", want)
	}
}
