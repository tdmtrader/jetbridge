package runtime

import (
	"context"
	"errors"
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
	// web that restarted counts its repeats from 1 again.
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
// is given, so that the outer step's repeat is not taken for its own.
func WithoutRepeat(ctx context.Context) context.Context {
	if RepeatFrom(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, repeatKey{}, (*Repeat)(nil))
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
// execution, whose lost outcome stays unresolved.
var ErrNeverRepeated = errors.New("an exact execution is never run again in place")

// ErrRepeatNotStarted is in the chain of the error a runtime returns when a
// repeat could not be started at all: the earlier run could not be shown to
// be dead, what it left could not be removed, or no node can take the repeat.
// Nothing of the repeat ran. The step ends with the interruption that asked
// for the repeat still its cause.
var ErrRepeatNotStarted = errors.New("the step could not be run again")

// ErrEarlierRunMayBeAlive is in the chain of an ErrRepeatNotStarted when the
// repeat was not started because the earlier run could not be shown to be
// dead: its pod had not ended, or what it left could not be removed. The
// node may still be running the command. Nothing is run beside it: not the
// repeat, and not a rerun of the build either.
var ErrEarlierRunMayBeAlive = errors.New("the earlier run may still be running")
