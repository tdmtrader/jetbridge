package metric

import (
	"context"

	"github.com/concourse/concourse/atc/db"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelmetric "go.opentelemetry.io/otel/metric"
)

var (
	stepInterruptionRepeatsCounter        otelmetric.Float64Counter
	buildInterruptionRerunsCounter        otelmetric.Float64Counter
	stepInterruptionsCounter              otelmetric.Float64Counter
	stepInterruptionOutcomesCounter       otelmetric.Float64Counter
	buildInterruptionRerunsRefusedCounter otelmetric.Float64Counter
	earlierPodsQuestionsCounter           otelmetric.Float64Counter
)

// InitOTelStepInterruption creates the OTel instruments for steps run again
// in place, and builds rerun, after an interruption. Each carries every
// member of its attributes from the start, at zero, as the /metrics page
// does.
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

	c, err = meter.Float64Counter(
		"concourse.steps.interruptions",
		otelmetric.WithDescription("Runs of a step that ended by the loss of the step's pod"),
	)
	if err == nil {
		stepInterruptionsCounter = c
	}

	c, err = meter.Float64Counter(
		"concourse.steps.interruption_outcomes",
		otelmetric.WithDescription("How a step that lost a run to an interruption ended"),
	)
	if err == nil {
		stepInterruptionOutcomesCounter = c
	}

	c, err = meter.Float64Counter(
		"concourse.builds.interruption_reruns_refused",
		otelmetric.WithDescription("Builds that ended by an interruption and were not rerun automatically"),
	)
	if err == nil {
		buildInterruptionRerunsRefusedCounter = c
	}

	c, err = meter.Float64Counter(
		"concourse.builds.earlier_pods_questions",
		otelmetric.WithDescription("Times a build that was run before was asked about its pods before something was run beside them"),
	)
	if err == nil {
		earlierPodsQuestionsCounter = c
	}

	ctx := context.Background()
	for _, reason := range interruptionReasonLabels {
		for _, started := range []bool{true, false} {
			addStepInterruption(ctx, 0, reason, started)
		}
		for _, stepType := range repeatedStepTypeLabels {
			addStepInterruptionRepeat(ctx, 0, reason, stepType)
		}
		addBuildInterruptionRerun(ctx, 0, reason)
	}
	for _, outcome := range stepInterruptionOutcomeLabels {
		addStepInterruptionOutcome(ctx, 0, outcome)
	}
	for _, refusal := range db.InterruptionRerunRefusals() {
		addBuildInterruptionRerunRefused(ctx, 0, string(refusal))
	}
	for _, before := range earlierPodsBeforeLabels {
		for _, answer := range earlierPodsAnswerLabels {
			addEarlierPodsAsked(ctx, 0, before, answer)
		}
	}
}

// RecordStepInterruption counts one run of a step that ended by an
// interruption of the given reason.
func RecordStepInterruption(ctx context.Context, reason string, commandStarted bool) {
	addStepInterruption(ctx, 1, reason, commandStarted)
}

func addStepInterruption(ctx context.Context, count float64, reason string, commandStarted bool) {
	if stepInterruptionsCounter == nil {
		return
	}
	stepInterruptionsCounter.Add(ctx, count,
		otelmetric.WithAttributes(
			attribute.String("interruption.reason", reason),
			attribute.Bool("interruption.command_started", commandStarted),
		),
	)
}

// RecordStepInterruptionOutcome counts how one step that lost a run to an
// interruption ended.
func RecordStepInterruptionOutcome(ctx context.Context, outcome string) {
	addStepInterruptionOutcome(ctx, 1, outcome)
}

func addStepInterruptionOutcome(ctx context.Context, count float64, outcome string) {
	if stepInterruptionOutcomesCounter == nil {
		return
	}
	stepInterruptionOutcomesCounter.Add(ctx, count, otelmetric.WithAttributes(attribute.String("outcome", outcome)))
}

// RecordBuildInterruptionRerunRefused counts one build that ended by an
// interruption and was not rerun automatically, by why.
func RecordBuildInterruptionRerunRefused(ctx context.Context, why string) {
	addBuildInterruptionRerunRefused(ctx, 1, why)
}

func addBuildInterruptionRerunRefused(ctx context.Context, count float64, why string) {
	if buildInterruptionRerunsRefusedCounter == nil {
		return
	}
	buildInterruptionRerunsRefusedCounter.Add(ctx, count, otelmetric.WithAttributes(attribute.String("why", why)))
}

// RecordEarlierPodsAsked counts one time a build's earlier pods were asked
// about, by what was about to run beside them and the answer.
func RecordEarlierPodsAsked(ctx context.Context, before, answer string) {
	addEarlierPodsAsked(ctx, 1, before, answer)
}

func addEarlierPodsAsked(ctx context.Context, count float64, before, answer string) {
	if earlierPodsQuestionsCounter == nil {
		return
	}
	earlierPodsQuestionsCounter.Add(ctx, count,
		otelmetric.WithAttributes(
			attribute.String("before", before),
			attribute.String("answer", answer),
		),
	)
}

// RecordBuildInterruptionRerun counts one build rerun automatically after it
// ended by an interruption of the given reason.
func RecordBuildInterruptionRerun(ctx context.Context, reason string) {
	addBuildInterruptionRerun(ctx, 1, reason)
}

func addBuildInterruptionRerun(ctx context.Context, count float64, reason string) {
	if buildInterruptionRerunsCounter == nil {
		return
	}
	buildInterruptionRerunsCounter.Add(ctx, count,
		otelmetric.WithAttributes(attribute.String("interruption.reason", reason)),
	)
}

// RecordStepInterruptionRepeat counts one step run again in place after an
// interruption of the given reason.
func RecordStepInterruptionRepeat(ctx context.Context, reason, stepType string) {
	addStepInterruptionRepeat(ctx, 1, reason, stepType)
}

func addStepInterruptionRepeat(ctx context.Context, count float64, reason, stepType string) {
	if stepInterruptionRepeatsCounter == nil {
		return
	}
	stepInterruptionRepeatsCounter.Add(ctx, count,
		otelmetric.WithAttributes(
			attribute.String("interruption.reason", reason),
			attribute.String("step.type", stepType),
		),
	)
}
