package metric

import (
	"context"
	"slices"
	"strconv"

	"github.com/concourse/concourse/atc/db"
)

// What the loss of a step's pod with its node cost and what was done about
// it, as an operator on preemptible nodes reads it (ADR-0015, ADR-0016).
// Every label value below is one of a closed set.

// How a step that lost a run to an interruption ended.
const (
	// A repeat ran to its end: the step went on with that run's result.
	StepInterruptionRecovered = "recovered"
	// The step's repeats were spent and its pod was lost again.
	StepInterruptionBudgetSpent = "budget_spent"
	// A repeat was not started: the earlier run could not be shown dead.
	StepInterruptionEarlierRunMayBeAlive = "earlier_run_may_be_alive"
	// A repeat was not started, or its pod never scheduled: no node took it.
	StepInterruptionNoNode = "no_node"
	// A repeat was not started for another reason of the runtime's.
	StepInterruptionNotStarted = "not_started"
	// A repeat could not fetch an input that was only on the lost node.
	StepInterruptionInputLost = "input_lost"
	// The runtime refused: an exact execution is never run again in place.
	StepInterruptionNeverRepeated = "never_repeated"
	// The step's job says repeat_on_node_loss: false, or the step is one
	// that is told not to repeat.
	StepInterruptionRepeatsOff = "repeats_off"
	// The build was aborted, or the step cancelled, with the run lost.
	StepInterruptionCancelled = "cancelled"
	// The step passed its timeout with the run lost.
	StepInterruptionTimedOut = "timed_out"
	// A repeat ended with an error of its own.
	StepInterruptionErrored = "errored"
)

// What a build's pods were asked about before, and what the answer was.
const (
	EarlierPodsBeforeRerun   = "rerun"
	EarlierPodsBeforeAttempt = "attempt"

	EarlierPodsDead         = "known_dead"
	EarlierPodsNotKnownDead = "not_known_dead"
	EarlierPodsCouldNotAsk  = "could_not_ask"
)

// interruptionReasonLabels are the reasons an interruption has
// (runtime.InterruptionReason), and "other": what a reason that is none of
// them is counted as, so that the label is a closed set whatever a caller
// passes.
var interruptionReasonLabels = []string{"pod_deleted", "evicted", "node_lost", "preempted", "other"}

func interruptionReasonLabel(reason string) string {
	if reason != "other" && slices.Contains(interruptionReasonLabels, reason) {
		return reason
	}
	return "other"
}

// repeatedStepTypeLabels are the steps that are run again in place.
var repeatedStepTypeLabels = []string{
	string(db.ContainerTypeTask), string(db.ContainerTypeGet), string(db.ContainerTypePut), string(db.ContainerTypeCheck),
}

var (
	earlierPodsBeforeLabels = []string{EarlierPodsBeforeRerun, EarlierPodsBeforeAttempt}
	earlierPodsAnswerLabels = []string{EarlierPodsDead, EarlierPodsNotKnownDead, EarlierPodsCouldNotAsk}
)

var stepInterruptionOutcomeLabels = []string{
	StepInterruptionRecovered, StepInterruptionBudgetSpent, StepInterruptionEarlierRunMayBeAlive,
	StepInterruptionNoNode, StepInterruptionNotStarted, StepInterruptionInputLost,
	StepInterruptionNeverRepeated, StepInterruptionRepeatsOff, StepInterruptionCancelled,
	StepInterruptionTimedOut, StepInterruptionErrored,
}

// Every family carries every member of its labels from the start, at zero: a
// rate() over a reason or an outcome that has not happened reads 0, and an
// alert on it is not "no data" on a cluster that has lost no node yet. The
// sets are small and closed: 10, 20, 11, 5, 12 and 6 series.
func init() {
	for _, reason := range interruptionReasonLabels {
		for _, started := range []bool{true, false} {
			stepInterruptions.WithLabelValues(reason, strconv.FormatBool(started))
		}
		for _, stepType := range repeatedStepTypeLabels {
			stepInterruptionRepeats.WithLabelValues(reason, stepType)
		}
		buildInterruptionReruns.WithLabelValues(reason)
	}
	for _, outcome := range stepInterruptionOutcomeLabels {
		stepInterruptionOutcomes.WithLabelValues(outcome)
	}
	for _, refusal := range db.InterruptionRerunRefusals() {
		buildInterruptionRerunsNot.WithLabelValues(string(refusal))
	}
	for _, before := range earlierPodsBeforeLabels {
		for _, answer := range earlierPodsAnswerLabels {
			buildEarlierPodsQuestions.WithLabelValues(before, answer)
		}
	}
}

// StepInterrupted counts one run of a step that ended by an interruption.
func StepInterrupted(reason string, commandStarted bool) {
	reason = interruptionReasonLabel(reason)
	stepInterruptions.WithLabelValues(reason, strconv.FormatBool(commandStarted)).Inc()
	RecordStepInterruption(context.Background(), reason, commandStarted)
}

// StepInterruptionRepeated counts one repeat started: a step of stepType run
// again in place after an interruption of the given reason.
func StepInterruptionRepeated(reason, stepType string) {
	reason = interruptionReasonLabel(reason)
	stepInterruptionRepeats.WithLabelValues(reason, stepType).Inc()
	RecordStepInterruptionRepeat(context.Background(), reason, stepType)
}

// StepInterruptionOutcome counts how one step that lost a run to an
// interruption ended.
func StepInterruptionOutcome(outcome string) {
	stepInterruptionOutcomes.WithLabelValues(outcome).Inc()
	RecordStepInterruptionOutcome(context.Background(), outcome)
}

// BuildInterruptionRerun counts one build rerun automatically after it ended
// by an interruption of the given reason.
func BuildInterruptionRerun(reason string) {
	reason = interruptionReasonLabel(reason)
	buildInterruptionReruns.WithLabelValues(reason).Inc()
	RecordBuildInterruptionRerun(context.Background(), reason)
}

// BuildInterruptionRerunRefused counts one build that ended by an
// interruption and was not rerun automatically. An empty refusal is a build
// that had already been finished, and is not counted.
func BuildInterruptionRerunRefused(why db.InterruptionRerunRefusal) {
	if why == "" {
		return
	}
	buildInterruptionRerunsNot.WithLabelValues(string(why)).Inc()
	RecordBuildInterruptionRerunRefused(context.Background(), string(why))
}

// EarlierPodsAsked counts one time a build that was run before was asked
// about its pods, before its rerun or before the next attempt of attempts:.
func EarlierPodsAsked(before, answer string) {
	buildEarlierPodsQuestions.WithLabelValues(before, answer).Inc()
	RecordEarlierPodsAsked(context.Background(), before, answer)
}
