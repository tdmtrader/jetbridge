package exec

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/concourse/concourse/atc/runtime"
)

// LostRuns is what a build remembers of the runs interruptions took from its
// steps: whether any of them was left as one that may still be running its
// command (runtime.ErrEarlierRunMayBeAlive).
//
// The step's error says so too (InterruptedRunMayBeAlive), but an error does
// not always reach the build's end: a `try` swallows it, `attempts` goes on
// past it, an in_parallel drops a cancelled step's. The build is rerun only
// when nothing was left alive, so it is told here, where nothing between the
// step and the build can drop it.
type LostRuns struct {
	mayBeAlive atomic.Bool
}

type lostRunsKey struct{}

// WithLostRuns is ctx under which every step tells the returned LostRuns of a
// lost run it could not show dead.
func WithLostRuns(ctx context.Context) (context.Context, *LostRuns) {
	lostRuns := new(LostRuns)
	return context.WithValue(ctx, lostRunsKey{}, lostRuns), lostRuns
}

// MayBeAlive reports whether a step of the build left a lost run that may
// still be running its command. A nil LostRuns was told nothing.
func (l *LostRuns) MayBeAlive() bool {
	return l != nil && l.mayBeAlive.Load()
}

// noteLostRun tells the build's LostRuns of err, a step's error, when it says
// a lost run may still be alive, and returns err as it is.
func noteLostRun(ctx context.Context, err error) error {
	if err != nil && errors.Is(err, runtime.ErrEarlierRunMayBeAlive) {
		if lostRuns, ok := ctx.Value(lostRunsKey{}).(*LostRuns); ok {
			lostRuns.mayBeAlive.Store(true)
		}
	}
	return err
}

// noteUnsettledLostRuns asks about each run a step lost that nothing has
// shown dead, as the step ends with err, and tells the build's LostRuns of
// one that may still be alive. It changes nothing of how the step ended.
//
// A step that was cancelled waits on no pod: its runs were not shown dead,
// and are told as such. An err that already says a run may be alive has
// asked.
func noteUnsettledLostRuns(ctx context.Context, unsettled []error, err error) {
	if len(unsettled) == 0 || errors.Is(err, runtime.ErrEarlierRunMayBeAlive) {
		return
	}
	lostRuns, ok := ctx.Value(lostRunsKey{}).(*LostRuns)
	if !ok {
		return
	}
	if ctx.Err() != nil {
		lostRuns.mayBeAlive.Store(true)
		return
	}
	for _, lost := range unsettled {
		if runtime.ConfirmLostRunDead(ctx, lost) != nil {
			lostRuns.mayBeAlive.Store(true)
			return
		}
	}
}
