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
				Expect(sum.DataPoints).To(HaveLen(1))
				Expect(sum.DataPoints[0].Value).To(BeNumerically("==", 1))
				reason, _ := sum.DataPoints[0].Attributes.Value("interruption.reason")
				Expect(reason.AsString()).To(Equal("preempted"))
				stepType, _ := sum.DataPoints[0].Attributes.Value("step.type")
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
				Expect(sum.DataPoints).To(HaveLen(1))
				Expect(sum.DataPoints[0].Value).To(BeNumerically("==", 1))
				reason, _ := sum.DataPoints[0].Attributes.Value("interruption.reason")
				Expect(reason.AsString()).To(Equal("node_lost"))
			}
		}
		Expect(found).To(BeTrue())
	})
})
