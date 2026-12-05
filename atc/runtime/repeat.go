package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
)

// Repeat says that a step is being run again in place because an interruption
// took the pod of its earlier run. A runtime given one disposes of what the
// earlier run left (its Job or pod), makes a new pod, and keeps that pod off
// the nodes named.
type Repeat struct {
	// Number is 1 for the first repeat of the step.
	Number int
	// ID is unique to this one run of the step, in this process. A runtime
	// marks what it makes for the repeat with it, and so knows its own Job
	// or pod from one an earlier repeat left, whatever that one's number: a
	// web that restarted and found nothing of the lost run counts its
	// repeats from 1 again.
	ID string
	// LostNodes are the nodes that took the pods of the step's earlier runs,
	// each once, in the order they were lost. A run whose node the runtime
	// never learned adds none.
	LostNodes []string
}

type repeatKey struct{}

// WithRepeat marks ctx as running a step again after an interruption.
func WithRepeat(ctx context.Context, repeat Repeat) context.Context {
	return context.WithValue(ctx, repeatKey{}, &repeat)
}

// WithoutRepeat is ctx with no repeat: what a step that runs inside another
// is given, so that the outer step's repeat is not taken for its own, and
// the outer step is not told that its repeat started by a run of the inner
// one (WithRepeatStarted).
func WithoutRepeat(ctx context.Context) context.Context {
	if RepeatFrom(ctx) != nil {
		ctx = context.WithValue(ctx, repeatKey{}, (*Repeat)(nil))
	}
	if started, _ := ctx.Value(repeatStartedKey{}).(func()); started != nil {
		ctx = context.WithValue(ctx, repeatStartedKey{}, (func())(nil))
	}
	return ctx
}

type repeatStartedKey struct{}

// WithRepeatStarted is ctx under which a runtime that sets a repeat up tells
// the step so, by calling started (RepeatStarted). Until then the step has
// only asked for the repeat: the runtime may yet refuse it
// (ErrRepeatNotStarted, ErrNeverRepeated), and a step that ends before it
// reaches the runtime never ran again at all.
func WithRepeatStarted(ctx context.Context, started func()) context.Context {
	return context.WithValue(ctx, repeatStartedKey{}, started)
}

// RepeatStarted is called by a runtime once it has set a repeat up: every
// earlier run is known dead, what it left is gone, and there is a node the
// repeat's pod can go to. What the runtime makes next is the repeat's own.
// It does nothing under a ctx that carries no repeat to tell of.
func RepeatStarted(ctx context.Context) {
	if started, _ := ctx.Value(repeatStartedKey{}).(func()); started != nil {
		started()
	}
}

// RepeatFrom is the repeat ctx runs a step under, or nil for a step's first
// run. A step that runs inside another (the get of a task's image) drops the
// outer step's repeat before it reads its own (WithoutRepeat).
func RepeatFrom(ctx context.Context) *Repeat {
	repeat, _ := ctx.Value(repeatKey{}).(*Repeat)
	return repeat
}

// ErrInputLost is in the chain of an error that says an input of a step can
// no longer be read: no copy of it is on the node that held it or on any
// peer. After an interruption it means the input went with the node.
var ErrInputLost = errors.New("an input is no longer readable")

// ErrNeverRepeated is in the chain of the error a runtime returns when it is
// asked to repeat a step it must never run again in place: a Run's exact
// execution, whose command runs at most once. Lost with its node, its outcome
// is the one its node recorded, or stays unresolved.
var ErrNeverRepeated = errors.New("an exact execution is never run again in place")

// ErrRepeatNotStarted is in the chain of the error a runtime returns when a
// repeat could not be started at all: the earlier run could not be shown to
// be dead, what it left could not be removed, or no node can take the repeat.
// Nothing of the repeat ran. The step ends with the interruption that asked
// for the repeat still its cause.
var ErrRepeatNotStarted = errors.New("the step could not be run again")

// ErrNoNodeForRepeat is in the chain of the error a runtime returns when a
// repeat was not started, or its pod was never scheduled, because no node
// took it: none that can take a step pod but the lost ones, or none with
// room. It is an ErrRepeatNotStarted as well, and says which of the reasons
// a repeat is not started this one was (NoNodeForRepeat).
var ErrNoNodeForRepeat = errors.New("no node took the repeat")

// NoNodeForRepeat is err, marked as an ErrNoNodeForRepeat. It adds nothing
// to what err says.
func NoNodeForRepeat(err error) error {
	if err == nil {
		return nil
	}
	return noNodeForRepeat{err}
}

type noNodeForRepeat struct{ error }

func (e noNodeForRepeat) Unwrap() error { return e.error }

func (e noNodeForRepeat) Is(target error) bool { return target == ErrNoNodeForRepeat }

// ErrEarlierRunMayBeAlive is in the chain of the error of a step whose lost
// run could not be shown to be dead: its pod had not ended, or what it left
// could not be removed. The node may still be running the command. Nothing
// is run beside it: not a repeat of the step (the error is then an
// ErrRepeatNotStarted as well), and not a rerun of the build either.
var ErrEarlierRunMayBeAlive = errors.New("the earlier run may still be running")

// LostRunConfirmer is implemented by the error a runtime returns for an
// interruption when it can show the run the interruption took to be dead.
// An interruption says the pod was being taken, not that its command has
// ended.
type LostRunConfirmer interface {
	// ConfirmLostRunDead disposes of what the lost run left and returns once
	// its command is known to have ended. It returns an error when that
	// cannot be known; what may still be running is then left as it is.
	ConfirmLostRunDead(context.Context) error
}

// ConfirmLostRunDead has the runtime that returned err, a step's
// interruption, show the lost run dead. It is what a step that is not run
// again asks before it ends: a repeat's setup shows the earlier run dead,
// and with no repeat nothing else would before the build is rerun.
//
// It returns nil when the run is known dead, and when err carries no way to
// ask (a runtime with nothing to confirm). Any other answer is an
// ErrEarlierRunMayBeAlive. It waits as long as the runtime does, and stops
// when ctx is done.
func ConfirmLostRunDead(ctx context.Context, err error) error {
	var lost LostRunConfirmer
	if !errors.As(err, &lost) {
		return nil
	}
	alive := lost.ConfirmLostRunDead(ctx)
	if alive == nil {
		return nil
	}
	// A wait that was cut short -- the step cancelled by a failed sibling of
	// a fail-fast in_parallel -- showed nothing. Its error is given without
	// the cancellation in its chain: what drops a cancelled step's error
	// must not drop the word that the run may be alive.
	if errors.Is(alive, context.Canceled) || errors.Is(alive, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %v", ErrEarlierRunMayBeAlive, alive)
	}
	if errors.Is(alive, ErrEarlierRunMayBeAlive) {
		return alive
	}
	return fmt.Errorf("%w: %w", ErrEarlierRunMayBeAlive, alive)
}

// LostRunsDisposal is how a step learns that the runtime disposed of what
// its earlier runs left, in setting a repeat up. The step would otherwise ask
// about those runs itself when it ends (ConfirmLostRunDead), and that asks by
// the step's name: once a repeat's pod stands under that name, asking would
// take the repeat's pod for the lost one.
type LostRunsDisposal struct {
	disposed atomic.Bool
}

type lostRunsDisposalKey struct{}

// WithLostRunsDisposal is ctx under which a runtime that disposes of a
// step's earlier runs says so to the returned LostRunsDisposal.
func WithLostRunsDisposal(ctx context.Context) (context.Context, *LostRunsDisposal) {
	disposal := new(LostRunsDisposal)
	return context.WithValue(ctx, lostRunsDisposalKey{}, disposal), disposal
}

// Disposed reports whether the runtime disposed of the step's earlier runs.
func (d *LostRunsDisposal) Disposed() bool { return d != nil && d.disposed.Load() }

// LostRunsDisposed is called by a runtime once every earlier run of the step
// it is setting a repeat up for is known dead and what it left is gone.
func LostRunsDisposed(ctx context.Context) {
	if disposal, ok := ctx.Value(lostRunsDisposalKey{}).(*LostRunsDisposal); ok {
		disposal.disposed.Store(true)
	}
}

// LostRunCounter is implemented by the error a runtime returns for an
// interruption when it knows which run of the step was lost: 0 for the first
// run, a repeat's number for a repeat. A runtime that finds the lost run
// after a web restart reads it from what that run left (its Job or pod), so
// the step's repeats are counted on from it and not from 1 again.
type LostRunCounter interface {
	LostRunRepeat() int
}

// LostRunRepeat is which run of the step err, a step's interruption, took,
// as far as the runtime that returned it knows: 0 when it says nothing.
func LostRunRepeat(err error) int {
	var counted LostRunCounter
	if !errors.As(err, &counted) {
		return 0
	}
	return max(counted.LostRunRepeat(), 0)
}
