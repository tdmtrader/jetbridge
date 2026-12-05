package metric_test

import (
	"context"

	"github.com/concourse/concourse/atc/metric"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("OTel Step Interruption", func() {
	var reader *sdkmetric.ManualReader

	BeforeEach(func() {
		reader = sdkmetric.NewManualReader()
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
		metric.InitOTelStepInterruption()
	})

	It("counts a step run again after an interruption, by reason and step type", func() {
		metric.RecordStepInterruptionRepeat(context.Background(), "preempted", "task")

		var rm metricdata.ResourceMetrics
		Expect(reader.Collect(context.Background(), &rm)).To(Succeed())

		found := false
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name != "concourse.steps.interruption_repeats" {
					continue
				}
				found = true
				sum, ok := m.Data.(metricdata.Sum[float64])
				Expect(ok).To(BeTrue())
				counted := onlyCounted(sum.DataPoints)
				Expect(counted.Value).To(BeNumerically("==", 1))
				reason, _ := counted.Attributes.Value("interruption.reason")
				Expect(reason.AsString()).To(Equal("preempted"))
				stepType, _ := counted.Attributes.Value("step.type")
				Expect(stepType.AsString()).To(Equal("task"))
			}
		}
		Expect(found).To(BeTrue())
	})

	It("counts a build rerun automatically after an interruption, by reason", func() {
		metric.RecordBuildInterruptionRerun(context.Background(), "node_lost")

		var rm metricdata.ResourceMetrics
		Expect(reader.Collect(context.Background(), &rm)).To(Succeed())

		found := false
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name != "concourse.builds.interruption_reruns" {
					continue
				}
				found = true
				sum, ok := m.Data.(metricdata.Sum[float64])
				Expect(ok).To(BeTrue())
				counted := onlyCounted(sum.DataPoints)
				Expect(counted.Value).To(BeNumerically("==", 1))
				reason, _ := counted.Attributes.Value("interruption.reason")
				Expect(reason.AsString()).To(Equal("node_lost"))
			}
		}
		Expect(found).To(BeTrue())
	})
})

// onlyCounted is the one point that is not at zero: every series is there
// from the start.
func onlyCounted(points []metricdata.DataPoint[float64]) metricdata.DataPoint[float64] {
	GinkgoHelper()
	var counted []metricdata.DataPoint[float64]
	for _, point := range points {
		if point.Value != 0 {
			counted = append(counted, point)
		}
	}
	Expect(counted).To(HaveLen(1))
	return counted[0]
}
