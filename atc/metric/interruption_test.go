package metric_test

import (
	"context"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/metric"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	otelattribute "go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("What the loss of a step's pod cost, on the /metrics page", func() {
	It("counts an interrupted run by reason and by whether the command had started", func() {
		reg := freshRegistry()
		started := map[string]string{"reason": "preempted", "command_started": "true"}
		notStarted := map[string]string{"reason": "preempted", "command_started": "false"}
		before, beforeNot := gathered(reg, "concourse_steps_interruptions_total", started), gathered(reg, "concourse_steps_interruptions_total", notStarted)

		metric.StepInterrupted("preempted", true)
		metric.StepInterrupted("preempted", true)
		metric.StepInterrupted("preempted", false)

		Expect(gathered(reg, "concourse_steps_interruptions_total", started) - before).To(BeNumerically("==", 2))
		Expect(gathered(reg, "concourse_steps_interruptions_total", notStarted) - beforeNot).To(BeNumerically("==", 1))
	})

	It("counts a reason it does not know as other, so the label stays a closed set", func() {
		reg := freshRegistry()
		other := map[string]string{"reason": "other"}
		otherStarted := map[string]string{"reason": "other", "command_started": "true"}
		before := gathered(reg, "concourse_steps_interruptions_total", otherStarted)
		beforeRerun := gathered(reg, "concourse_builds_interruption_reruns_total", other)

		metric.StepInterrupted("pod spot-1-abc went away", true)
		metric.BuildInterruptionRerun("")

		Expect(gathered(reg, "concourse_steps_interruptions_total", otherStarted) - before).To(BeNumerically("==", 1))
		Expect(seriesOf(reg, "concourse_steps_interruptions_total", "reason")).NotTo(ContainElement("pod spot-1-abc went away"))
		Expect(gathered(reg, "concourse_builds_interruption_reruns_total", other) - beforeRerun).To(BeNumerically("==", 1))
	})

	It("counts a repeat started by reason and step type", func() {
		reg := freshRegistry()
		labels := map[string]string{"reason": "node_lost", "type": "task"}
		before := gathered(reg, "concourse_steps_interruption_repeats_total", labels)

		metric.StepInterruptionRepeated("node_lost", "task")

		Expect(gathered(reg, "concourse_steps_interruption_repeats_total", labels) - before).To(BeNumerically("==", 1))
	})

	It("counts how an interrupted step ended, and carries every outcome from the start", func() {
		reg := freshRegistry()
		for _, outcome := range []string{
			metric.StepInterruptionRecovered, metric.StepInterruptionBudgetSpent,
			metric.StepInterruptionEarlierRunMayBeAlive, metric.StepInterruptionNoNode,
			metric.StepInterruptionNotStarted, metric.StepInterruptionInputLost,
			metric.StepInterruptionNeverRepeated, metric.StepInterruptionRepeatsOff,
			metric.StepInterruptionCancelled, metric.StepInterruptionTimedOut, metric.StepInterruptionErrored,
		} {
			Expect(seriesOf(reg, "concourse_steps_interruption_outcomes_total", "outcome")).To(ContainElement(outcome))
		}
		spent := map[string]string{"outcome": "budget_spent"}
		before := gathered(reg, "concourse_steps_interruption_outcomes_total", spent)

		metric.StepInterruptionOutcome(metric.StepInterruptionBudgetSpent)

		Expect(gathered(reg, "concourse_steps_interruption_outcomes_total", spent) - before).To(BeNumerically("==", 1))
	})

	It("counts an automatic rerun by reason and a refusal by why, and carries every refusal from the start", func() {
		reg := freshRegistry()
		for _, refusal := range db.InterruptionRerunRefusals() {
			Expect(seriesOf(reg, "concourse_builds_interruption_reruns_refused_total", "why")).To(ContainElement(string(refusal)))
		}
		rerun := map[string]string{"reason": "preempted"}
		optedOut := map[string]string{"why": "opted_out"}
		beforeRerun := gathered(reg, "concourse_builds_interruption_reruns_total", rerun)
		beforeRefused := gathered(reg, "concourse_builds_interruption_reruns_refused_total", optedOut)

		metric.BuildInterruptionRerun("preempted")
		metric.BuildInterruptionRerunRefused(db.RerunRefusedOptedOut)
		// A build that had already been finished was refused nothing.
		metric.BuildInterruptionRerunRefused("")

		Expect(gathered(reg, "concourse_builds_interruption_reruns_total", rerun) - beforeRerun).To(BeNumerically("==", 1))
		Expect(gathered(reg, "concourse_builds_interruption_reruns_refused_total", optedOut) - beforeRefused).To(BeNumerically("==", 1))
		Expect(seriesOf(reg, "concourse_builds_interruption_reruns_refused_total", "why")).NotTo(ContainElement(""))
	})

	It("counts each time a build's earlier pods were asked about, by what was about to run and the answer", func() {
		reg := freshRegistry()
		Expect(seriesOf(reg, "concourse_builds_earlier_pods_questions_total", "answer")).To(ConsistOf(
			"known_dead", "not_known_dead", "could_not_ask", "known_dead", "not_known_dead", "could_not_ask"))
		labels := map[string]string{"before": "rerun", "answer": "could_not_ask"}
		before := gathered(reg, "concourse_builds_earlier_pods_questions_total", labels)

		metric.EarlierPodsAsked(metric.EarlierPodsBeforeRerun, metric.EarlierPodsCouldNotAsk)

		Expect(gathered(reg, "concourse_builds_earlier_pods_questions_total", labels) - before).To(BeNumerically("==", 1))
	})
})

var _ = Describe("What the loss of a step's pod cost, as OTel instruments", func() {
	var reader *sdkmetric.ManualReader

	BeforeEach(func() {
		reader = sdkmetric.NewManualReader()
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
		metric.InitOTelStepInterruption()
	})

	points := func(name string) []metricdata.DataPoint[float64] {
		GinkgoHelper()
		var rm metricdata.ResourceMetrics
		Expect(reader.Collect(context.Background(), &rm)).To(Succeed())
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name == name {
					return m.Data.(metricdata.Sum[float64]).DataPoints
				}
			}
		}
		return nil
	}
	attribute := func(point metricdata.DataPoint[float64], key string) string {
		value, _ := point.Attributes.Value(otelattribute.Key(key))
		return value.Emit()
	}

	counted := func(name string) metricdata.DataPoint[float64] {
		GinkgoHelper()
		point := onlyCounted(points(name))
		Expect(point.Value).To(BeNumerically("==", 1))
		return point
	}

	It("carries every member of every attribute from the start, at zero", func() {
		for name, series := range map[string]int{
			"concourse.steps.interruptions":                10,
			"concourse.steps.interruption_repeats":         20,
			"concourse.steps.interruption_outcomes":        11,
			"concourse.builds.interruption_reruns":         5,
			"concourse.builds.interruption_reruns_refused": len(db.InterruptionRerunRefusals()),
			"concourse.builds.earlier_pods_questions":      6,
		} {
			Expect(points(name)).To(HaveLen(series), name)
			for _, point := range points(name) {
				Expect(point.Value).To(BeZero(), name)
			}
		}
	})

	It("records each count the page carries", func() {
		metric.StepInterrupted("evicted", false)
		metric.StepInterruptionRepeated("evicted", "get")
		metric.StepInterruptionOutcome(metric.StepInterruptionNoNode)
		metric.BuildInterruptionRerun("evicted")
		metric.BuildInterruptionRerunRefused(db.RerunRefusedBudgetSpent)
		metric.EarlierPodsAsked(metric.EarlierPodsBeforeAttempt, metric.EarlierPodsNotKnownDead)

		interrupted := counted("concourse.steps.interruptions")
		Expect(attribute(interrupted, "interruption.reason")).To(Equal("evicted"))
		Expect(attribute(interrupted, "interruption.command_started")).To(Equal("false"))

		repeated := counted("concourse.steps.interruption_repeats")
		Expect(attribute(repeated, "interruption.reason")).To(Equal("evicted"))
		Expect(attribute(repeated, "step.type")).To(Equal("get"))

		Expect(attribute(counted("concourse.steps.interruption_outcomes"), "outcome")).To(Equal("no_node"))
		Expect(attribute(counted("concourse.builds.interruption_reruns"), "interruption.reason")).To(Equal("evicted"))
		Expect(attribute(counted("concourse.builds.interruption_reruns_refused"), "why")).To(Equal("budget_spent"))

		asked := counted("concourse.builds.earlier_pods_questions")
		Expect(attribute(asked, "before")).To(Equal("attempt"))
		Expect(attribute(asked, "answer")).To(Equal("not_known_dead"))
	})
})

// seriesOf lists the value of label on every series family carries.
func seriesOf(reg *prometheus.Registry, family, label string) []string {
	GinkgoHelper()

	families, err := reg.Gather()
	Expect(err).NotTo(HaveOccurred())

	var values []string
	for _, gatheredFamily := range families {
		if gatheredFamily.GetName() != family {
			continue
		}
		for _, m := range gatheredFamily.GetMetric() {
			for _, pair := range m.GetLabel() {
				if pair.GetName() == label {
					values = append(values, pair.GetValue())
				}
			}
		}
	}
	return values
}
