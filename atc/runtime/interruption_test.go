package runtime

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestInterruptionErrorPreservesCauseAndCarriesWhatWasLost(t *testing.T) {
	cause := errors.New("pod disappeared")
	lost := Interruption{Reason: InterruptionNodeLost, Pod: "task-abc", Node: "spot-1", CommandStarted: true}
	err := NewInterruptionError(lost, cause)

	if !errors.Is(err, cause) {
		t.Fatalf("error does not preserve cause: %v", err)
	}
	if err.InterruptionReason() != InterruptionNodeLost {
		t.Fatalf("reason = %q, want %q", err.InterruptionReason(), InterruptionNodeLost)
	}
	if err.Interruption() != lost {
		t.Fatalf("interruption = %+v, want %+v", err.Interruption(), lost)
	}

	// Wrapped by the layers between the runtime and the engine, the typed
	// cause is still there to be read.
	wrapped := fmt.Errorf("run step: %w", fmt.Errorf("exec in pod: %w", err))
	got, ok := InterruptionOf(wrapped)
	if !ok || got != lost {
		t.Fatalf("InterruptionOf(wrapped) = (%+v, %t), want (%+v, true)", got, ok, lost)
	}
	if _, ok := InterruptionOf(errors.New("exit status 1")); ok {
		t.Fatal("an ordinary error was read as an interruption")
	}
}

// IsRetryable means only "nothing of the command ran". An interruption that
// found the command started carries its reason all the same.
func TestInterruptionIsRetryableOnlyWhenTheCommandNeverStarted(t *testing.T) {
	notStarted := NewInterruptionError(Interruption{Reason: InterruptionPreempted}, nil)
	if !notStarted.IsRetryable() {
		t.Fatal("an interruption before the command started is not retryable")
	}
	started := NewInterruptionError(Interruption{Reason: InterruptionPreempted, CommandStarted: true}, nil)
	if started.IsRetryable() {
		t.Fatal("an interruption of a started command claims it is safe to run again")
	}
	if started.InterruptionReason() != InterruptionPreempted {
		t.Fatalf("reason = %q, want %q", started.InterruptionReason(), InterruptionPreempted)
	}
}

func TestInterruptionStatesPlainlyWhatHappened(t *testing.T) {
	for _, tc := range []struct {
		lost Interruption
		want string
	}{
		{Interruption{Reason: InterruptionPreempted, Pod: "task-abc", Node: "spot-1", CommandStarted: true},
			"the step's pod task-abc was lost: it was preempted on node spot-1; its command had started"},
		{Interruption{Reason: InterruptionEvicted, Pod: "task-abc", Node: "spot-1"},
			"the step's pod task-abc was lost: it was evicted from node spot-1; its command had not started"},
		{Interruption{Reason: InterruptionNodeLost, Pod: "task-abc", Node: "spot-1", CommandStarted: true},
			"the step's pod task-abc was lost: node spot-1 was lost; its command had started"},
		{Interruption{Reason: InterruptionNodeLost, CommandStarted: true},
			"the step's pod was lost: its node was lost; its command had started"},
		{Interruption{Reason: InterruptionPodDeleted, Pod: "task-abc"},
			"the step's pod task-abc was lost: it was deleted; its command had not started"},
	} {
		if got := tc.lost.String(); got != tc.want {
			t.Errorf("String() = %q, want %q", got, tc.want)
		}
	}

	err := NewInterruptionError(
		Interruption{Reason: InterruptionPodDeleted, Pod: "task-abc", Node: "n1", CommandStarted: true},
		errors.New("pod deleted externally: Running"))
	want := "the step's pod task-abc was lost: it was deleted on node n1; its command had started (pod deleted externally: Running)"
	if err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
}

// A repeat that no node took is still a repeat that was not started, says
// what it said, and can be told from the other reasons one is not started.
func TestNoNodeForRepeatMarksAnErrorAndAddsNothingToWhatItSays(t *testing.T) {
	refused := fmt.Errorf("%w: no node is ready", ErrRepeatNotStarted)
	err := fmt.Errorf("find or create container: %w", NoNodeForRepeat(refused))

	if !errors.Is(err, ErrNoNodeForRepeat) || !errors.Is(err, ErrRepeatNotStarted) {
		t.Fatalf("err = %v, want it to be ErrNoNodeForRepeat and ErrRepeatNotStarted", err)
	}
	if got, want := err.Error(), "find or create container: the step could not be run again: no node is ready"; got != want {
		t.Fatalf("err says %q, want %q", got, want)
	}
	if errors.Is(refused, ErrNoNodeForRepeat) {
		t.Fatal("an unmarked refusal says no node took the repeat")
	}
	if NoNodeForRepeat(nil) != nil {
		t.Fatal("NoNodeForRepeat(nil) is an error")
	}
}

func TestARuntimeTellsTheStepThatItsRepeatStarted(t *testing.T) {
	told := 0
	ctx := WithRepeatStarted(context.Background(), func() { told++ })

	RepeatStarted(ctx)
	if told != 1 {
		t.Fatalf("the step was told %d times, want once", told)
	}

	// A step that runs inside this one is not this one's repeat.
	RepeatStarted(WithoutRepeat(ctx))
	if told != 1 {
		t.Fatalf("a step run inside the repeated one told the outer step its repeat started")
	}

	// A first run has nothing to tell.
	RepeatStarted(context.Background())
}
