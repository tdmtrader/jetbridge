package engine_test

import (
	"sync"

	"github.com/concourse/concourse/atc/metric"
	"github.com/prometheus/client_golang/prometheus"

	. "github.com/onsi/gomega"
)

var rerunRegistry = sync.OnceValue(func() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	Expect(metric.Register(reg, nil)).To(Succeed())
	return reg
})

// rerunCount reads one series of the counters of automatic reruns: the
// family's series with this value of its one label. The collectors are
// process-wide, so a spec compares a reading before with one after.
func rerunCount(family, label, value string) float64 {
	families, err := rerunRegistry().Gather()
	Expect(err).NotTo(HaveOccurred())

	for _, gathered := range families {
		if gathered.GetName() != family {
			continue
		}
		for _, m := range gathered.GetMetric() {
			for _, pair := range m.GetLabel() {
				if pair.GetName() == label && pair.GetValue() == value {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func rerunsCreated(reason string) float64 {
	return rerunCount("concourse_builds_interruption_reruns_total", "reason", reason)
}

func rerunsRefused(why string) float64 {
	return rerunCount("concourse_builds_interruption_reruns_refused_total", "why", why)
}
