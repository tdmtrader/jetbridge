package metric

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelmetric "go.opentelemetry.io/otel/metric"
)

var (
	stepInterruptionRepeatsCounter otelmetric.Float64Counter
	buildInterruptionRerunsCounter otelmetric.Float64Counter
)

// InitOTelStepInterruption creates the OTel instruments for steps run again
// in place, and builds rerun, after an interruption.
func InitOTelStepInterruption() {
	meter := otel.Meter("concourse")

	c, err := meter.Float64Counter(
		"concourse.steps.interruption_repeats",
		otelmetric.WithDescription("Steps run again in place after the loss of their pod"),
	)
	if err == nil {
		stepInterruptionRepeatsCounter = c
	}

	c, err = meter.Float64Counter(
		"concourse.builds.interruption_reruns",
		otelmetric.WithDescription("Builds rerun automatically after ending by the loss of a step's pod"),
	)
	if err == nil {
		buildInterruptionRerunsCounter = c
	}
}

// RecordBuildInterruptionRerun counts one build rerun automatically after it
// ended by an interruption of the given reason.
func RecordBuildInterruptionRerun(ctx context.Context, reason string) {
	if buildInterruptionRerunsCounter == nil {
		return
	}
	buildInterruptionRerunsCounter.Add(ctx, 1,
		otelmetric.WithAttributes(attribute.String("interruption.reason", reason)),
	)
}

// RecordStepInterruptionRepeat counts one step run again in place after an
// interruption of the given reason.
func RecordStepInterruptionRepeat(ctx context.Context, reason, stepType string) {
	if stepInterruptionRepeatsCounter == nil {
		return
	}
	stepInterruptionRepeatsCounter.Add(ctx, 1,
		otelmetric.WithAttributes(
			attribute.String("interruption.reason", reason),
			attribute.String("step.type", stepType),
		),
	)
}
