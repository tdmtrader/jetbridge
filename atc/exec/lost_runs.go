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
	// runBefore is set, on the build's record, when something ran the
	// build's plan before, and notAsked when a step of such a build ended
	// without having asked what its earlier runs left
	// (askedAboutEarlierRuns).
	runBefore atomic.Bool
	notAsked  atomic.Bool
	// within is the record this one is a part of: the build's, for the
	// record of one attempt of a step (lostRunsOfAttempt).
	within *LostRuns
}

// note records a lost run left possibly alive, here and in every record this
// one is a part of.
func (l *LostRuns) note() {
	for ; l != nil; l = l.within {
		l.mayBeAlive.Store(true)
	}
}

// lostRunsOfAttempt is ctx under which the steps of one attempt of
// `attempts:` tell the returned record, as well as the build's, of a lost run
// left possibly alive. The word is not always in the attempt's error: a step
// past its timeout ends with none, and a repeat that failed before it
// reached the runtime ends with its own.
func lostRunsOfAttempt(ctx context.Context) (context.Context, *LostRuns) {
	within, _ := ctx.Value(lostRunsKey{}).(*LostRuns)
	attempt := &LostRuns{within: within}
	return context.WithValue(ctx, lostRunsKey{}, attempt), attempt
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
			lostRuns.note()
		}
	}
	return err
}

// noteLostRunNotShownDead tells the build's LostRuns of err when it is an
// interruption that is about to be dropped or reported as something else: a
// step past its timeout ends as a timeout, whatever its error was, and waits
// on no pod. The run the interruption took was not shown dead, and is told
// as one that may be alive. A step that an interruption ended
// (InterruptedStepError) has asked, and says what it found.
func noteLostRunNotShownDead(ctx context.Context, err error) {
	if err == nil {
		return
	}
	var ended *InterruptedStepError
	if !errors.Is(err, runtime.ErrEarlierRunMayBeAlive) {
		if errors.As(err, &ended) {
			return
		}
		if _, lost := runtime.InterruptionOf(err); !lost {
			return
		}
	}
	if lostRuns, ok := ctx.Value(lostRunsKey{}).(*LostRuns); ok {
		lostRuns.note()
	}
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
		lostRuns.note()
		return
	}
	for _, lost := range unsettled {
		if runtime.ConfirmLostRunDead(ctx, lost) != nil {
			lostRuns.note()
			return
		}
	}
}

// BuildWasRunBefore tells LostRuns that something ran the build's plan before
// this run of it: a web before this one, or this one on an earlier tracking
// of the build. A step of such a build may have a pod from then.
func (l *LostRuns) BuildWasRunBefore() {
	l.runBefore.Store(true)
}

// wasRunBefore reports whether the build this record is of, or is a part of,
// was run before.
func (l *LostRuns) wasRunBefore() bool {
	for ; l != nil; l = l.within {
		if l.runBefore.Load() {
			return true
		}
	}
	return false
}

// noteNotAsked records a step that ended before its earlier run was asked
// about, here and in every record this one is a part of.
func (l *LostRuns) noteNotAsked() {
	for ; l != nil; l = l.within {
		l.notAsked.Store(true)
	}
}

// EarlierRunNotAsked reports whether a step that may have a pod from before
// ended without its runtime having answered what its earlier runs left
// (runtime.WithEarlierRunsAnswer). Nobody looked for that pod, and the build
// is not rerun beside it. A nil LostRuns was told nothing.
func (l *LostRuns) EarlierRunNotAsked() bool {
	return l != nil && l.notAsked.Load()
}

// askedAboutEarlierRuns runs a step of the build, from the top, and tells the
// build's LostRuns when the step may have a pod from before and did not
// succeed before its runtime answered what its earlier runs left. A step that
// failed with no error counts as one that ended in an error: a put or a get
// whose timeout expired while its runtime was reading that pod says so in
// the build's log and fails, the timeout's error swallowed where it is logged.
//
// The step's runtime looks for a pod of an earlier run when it is about to
// make one, and answers under the ctx given here. A step that ends before
// that -- cancelled by a failed sibling of a fail-fast in_parallel while it
// fetched its image, or in the middle of that look -- asked about no pod,
// and its error is the cancellation, which the in_parallel drops. A step
// that ended by the interruption of a step inside it never looked for its
// own pod either. The build is told, and the step's error is left as it is:
// a build that is being aborted still ends by its cancellation.
//
// A step that succeeded is not asked about: it ran, or found its result
// already there. Nothing is watched in a build nothing ran before, whose
// steps have no pod from before.
func askedAboutEarlierRuns(ctx context.Context, run func(context.Context) (bool, error)) (bool, error) {
	lostRuns, _ := ctx.Value(lostRunsKey{}).(*LostRuns)
	if !lostRuns.wasRunBefore() {
		return run(ctx)
	}
	ctx, answered := runtime.WithEarlierRunsAnswer(ctx)
	ok, err := run(ctx)
	if (err != nil || !ok) && !answered() {
		lostRuns.noteNotAsked()
	}
	return ok, err
}
