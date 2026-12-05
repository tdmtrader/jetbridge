package metric_test

import (
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"

	"github.com/concourse/concourse/atc/metric"
	"github.com/prometheus/client_golang/prometheus"
)

// A web that has met no interruption yet shows every series of the
// interruption families at zero: a rate() over one reads 0 and an alert on it
// is not "no data". The collectors are process-wide and the suite's specs
// count into them, so the page is read in a process of its own, before
// anything was counted.
func TestAFreshProcessCarriesEveryInterruptionSeriesAtZero(t *testing.T) {
	const inFreshProcess = "METRIC_FRESH_PROCESS"
	if os.Getenv(inFreshProcess) == "" {
		fresh := exec.Command(os.Args[0], "-test.run=^TestAFreshProcessCarriesEveryInterruptionSeriesAtZero$", "-test.count=1")
		fresh.Env = append(os.Environ(), inFreshProcess+"=1")
		if out, err := fresh.CombinedOutput(); err != nil {
			t.Fatalf("a fresh process: %v\n%s", err, out)
		}
		return
	}

	reasons := []string{"pod_deleted", "evicted", "node_lost", "preempted", "other"}
	cross := func(names []string, values ...[]string) []string {
		series := []string{""}
		for i, set := range values {
			var next []string
			for _, prefix := range series {
				for _, value := range set {
					next = append(next, prefix+names[i]+"="+value+",")
				}
			}
			series = next
		}
		sort.Strings(series)
		return series
	}
	want := map[string][]string{
		"concourse_steps_interruptions_total": cross([]string{"command_started", "reason"},
			[]string{"true", "false"}, reasons),
		"concourse_steps_interruption_repeats_total": cross([]string{"reason", "type"},
			reasons, []string{"task", "get", "put", "check"}),
		"concourse_steps_interruption_outcomes_total": cross([]string{"outcome"}, []string{
			"recovered", "budget_spent", "earlier_run_may_be_alive", "no_node", "not_started", "input_lost",
			"never_repeated", "repeats_off", "cancelled", "timed_out", "errored",
		}),
		"concourse_builds_interruption_reruns_total": cross([]string{"reason"}, reasons),
		"concourse_builds_interruption_reruns_refused_total": cross([]string{"why"}, []string{
			"no_job", "run_build", "aborted", "lost_run_may_be_alive", "earlier_pods", "stopped_child_run", "config_unreadable",
			"opted_out", "job_removed", "pipeline_archived", "pipeline_paused", "job_paused", "budget_spent",
		}),
		"concourse_builds_earlier_pods_questions_total": cross([]string{"answer", "before"},
			[]string{"known_dead", "not_known_dead", "could_not_ask"}, []string{"rerun", "attempt"}),
	}

	reg := prometheus.NewRegistry()
	if err := metric.Register(reg, nil); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, family := range families {
		if _, ours := want[family.GetName()]; !ours {
			continue
		}
		for _, m := range family.GetMetric() {
			if value := m.GetCounter().GetValue(); value != 0 {
				t.Errorf("%s: a series reads %v before anything was counted", family.GetName(), value)
			}
			var series string
			// Gather sorts a series' labels by name.
			for _, pair := range m.GetLabel() {
				series += pair.GetName() + "=" + pair.GetValue() + ","
			}
			got[family.GetName()] = append(got[family.GetName()], series)
		}
	}
	for family, series := range want {
		sort.Strings(got[family])
		if strings.Join(got[family], " ") != strings.Join(series, " ") {
			t.Errorf("%s carries\n  %v\nwant\n  %v", family, got[family], series)
		}
	}
}
