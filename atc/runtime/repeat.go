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

// RepeatFrom is the repeat ctx runs a step under, or nil for a step's first
// run. Steps a step runs inside itself (the get of a task's image) see the
// same repeat.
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
