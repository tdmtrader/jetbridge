package exec_test

import (
	"sort"
	"strings"
	"sync"

	"github.com/concourse/concourse/atc/metric"
	"github.com/prometheus/client_golang/prometheus"

	. "github.com/onsi/gomega"
)

// The collectors are process-wide, so a spec reads what the steps it ran
// added to them: interruptionCounts is every series of the families that
// count the loss of a step's pod, and countedSince is what was added to one
// since a reading taken before.

var interruptionRegistry = sync.OnceValue(func() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	Expect(metric.Register(reg, nil)).To(Succeed())
	return reg
})

type interruptionCounts map[string]float64

func seriesKey(family string, labels map[string]string) string {
	pairs := make([]string, 0, len(labels))
	for name, value := range labels {
		pairs = append(pairs, name+"="+value)
	}
	sort.Strings(pairs)
	return family + "{" + strings.Join(pairs, ",") + "}"
}

func readInterruptionCounts() interruptionCounts {
	families, err := interruptionRegistry().Gather()
	Expect(err).NotTo(HaveOccurred())

	counts := interruptionCounts{}
	for _, family := range families {
		name := family.GetName()
		if !strings.Contains(name, "interruption") && !strings.Contains(name, "earlier_pods") {
			continue
		}
		for _, m := range family.GetMetric() {
			labels := map[string]string{}
			for _, pair := range m.GetLabel() {
				labels[pair.GetName()] = pair.GetValue()
			}
			counts[seriesKey(name, labels)] = m.GetCounter().GetValue()
			// The family's total, whatever the labels.
			counts[name] += m.GetCounter().GetValue()
		}
	}
	return counts
}

// since is what was added to the series of family with exactly these labels
// since before was read; with no labels, to the whole family.
func (before interruptionCounts) since(family string, labels map[string]string) float64 {
	key := family
	if labels != nil {
		key = seriesKey(family, labels)
	}
	return readInterruptionCounts()[key] - before[key]
}

const (
	stepInterruptionsFamily    = "concourse_steps_interruptions_total"
	stepRepeatsFamily          = "concourse_steps_interruption_repeats_total"
	stepOutcomesFamily         = "concourse_steps_interruption_outcomes_total"
	earlierPodsQuestionsFamily = "concourse_builds_earlier_pods_questions_total"
)

func outcome(name string) map[string]string { return map[string]string{"outcome": name} }
