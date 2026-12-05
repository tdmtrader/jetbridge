package metric

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelmetric "go.opentelemetry.io/otel/metric"
)

var stepInterruptionRepeatsCounter otelmetric.Float64Counter

// InitOTelStepInterruption creates the OTel instrument for steps run again
// after an interruption.
func InitOTelStepInterruption() {
	meter := otel.Meter("concourse")

	c, err := meter.Float64Counter(
		"concourse.steps.interruption_repeats",
		otelmetric.WithDescription("Steps run again in place after the loss of their pod"),
	)
	if err == nil {
		stepInterruptionRepeatsCounter = c
	}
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
