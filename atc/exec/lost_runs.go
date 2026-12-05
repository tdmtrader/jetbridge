package exec

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/metric"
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
	// build's plan before, and earlierPods is how the pods of such a build
	// are asked about (BuildWasRunBefore).
	runBefore   atomic.Bool
	earlierPods EarlierPods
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

// NoteLostRunMayBeAlive tells the build's LostRuns, and the record of the
// attempt the step is in, that the step leaves a lost run that may still be
// running its command, where no error of the step says so: a waited
// run_pipeline step whose child Run says it of itself ends failed.
func NoteLostRunMayBeAlive(ctx context.Context) {
	if lostRuns, ok := ctx.Value(lostRunsKey{}).(*LostRuns); ok {
		lostRuns.note()
	}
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

// EarlierPods asks the build's runtime whether a pod the build's steps were
// given is not known dead (ADR-0015: terminal, or gone from the API), and
// names one that is not. under, when it is not nil, narrows the question to
// the pods of the steps of those plans and of the plans made under them; nil
// asks about every pod of the build. An error is no answer.
type EarlierPods func(ctx context.Context, under []atc.PlanID) (notKnownDead string, err error)

// BuildWasRunBefore tells LostRuns that something ran the build's plan before
// this run of it: a web before this one, or this one on an earlier tracking
// of the build. A step of such a build may have a pod from then, and ask is
// how that pod is asked about (EarlierPodMayBeAlive).
func (l *LostRuns) BuildWasRunBefore(ask EarlierPods) {
	l.earlierPods = ask
	l.runBefore.Store(true)
}

// EarlierPodMayBeAlive reports whether something may be run beside what the
// build's steps were given before: it asks the runtime about the pods of the
// build, or of the steps of the plans under when it is not nil, and says why
// when one is not known dead or could not be asked about.
//
// It is asked when a build that an interruption ended is about to be rerun,
// and when an attempt of `attempts:` is about to be followed by another. It
// asks about the pods and not about what the plan did, because a plan that
// is run again from the top does not reach every step it reached before: a
// fail-fast in_parallel that stops scheduling, a sequence that ends at an
// earlier step, a hook that is not due, an attempt that is replayed, a step
// cancelled before its runtime looked. Each leaves a step that looked for no
// pod, with the pod a web before made for it still there.
//
// Nothing is asked in a build nothing ran before: its steps have no pod but
// the ones this run made and followed to their end. A nil LostRuns asks
// nothing. A failed listing is not an answer, and neither is the end of ctx:
// the caller of a cancelled build ends it by its cancellation.
//
// Each time the pods are asked about is counted, by the answer
// (metric.EarlierPodsAsked): here as asked before the build's rerun.
func (l *LostRuns) EarlierPodMayBeAlive(ctx context.Context, under []atc.PlanID) (string, bool) {
	return l.earlierPodMayBeAlive(ctx, under, metric.EarlierPodsBeforeRerun)
}

// EarlierPodMayBeAliveBeforeAttempt is EarlierPodMayBeAlive as `attempts:`
// asks it, of the pods of the attempt that just ended, and is counted as
// asked before an attempt.
func (l *LostRuns) EarlierPodMayBeAliveBeforeAttempt(ctx context.Context, under []atc.PlanID) (string, bool) {
	return l.earlierPodMayBeAlive(ctx, under, metric.EarlierPodsBeforeAttempt)
}

func (l *LostRuns) earlierPodMayBeAlive(ctx context.Context, under []atc.PlanID, before string) (string, bool) {
	for ; l != nil; l = l.within {
		if !l.runBefore.Load() {
			continue
		}
		if l.earlierPods == nil {
			metric.EarlierPodsAsked(before, metric.EarlierPodsCouldNotAsk)
			return "the build's pods could not be asked about (nothing asks the runtime)", true
		}
		found, err := l.earlierPods(ctx, under)
		if err != nil {
			metric.EarlierPodsAsked(before, metric.EarlierPodsCouldNotAsk)
			return "the build's pods could not be asked about (" + err.Error() + ")", true
		}
		if found != "" {
			metric.EarlierPodsAsked(before, metric.EarlierPodsNotKnownDead)
			return found + " of the build is not known to have ended", true
		}
		metric.EarlierPodsAsked(before, metric.EarlierPodsDead)
		return "", false
	}
	return "", false
}

// childReadmissions counts, for the attempts of one `attempts:`, the Runs a
// waited run_pipeline step admitted in place of interrupted ones, by the
// template it runs. Each attempt is a call of its own with a count of its
// own (ChildRunRequest.Readmission); this is what keeps the budget
// (atc.InterruptedRunReadmissions) the step's and not each attempt's.
//
// It is rebuilt, not stored: a web that restarted runs the attempts again in
// order, each re-attaches to the runs it had, and counts them here again.
type childReadmissions struct {
	mu      sync.Mutex
	counted map[string]int
}

type childReadmissionsKey struct{}

// withChildReadmissions is ctx under which the attempts of one `attempts:`
// share one count. Attempts inside attempts share the outermost.
func withChildReadmissions(ctx context.Context) context.Context {
	if _, ok := ctx.Value(childReadmissionsKey{}).(*childReadmissions); ok {
		return ctx
	}
	return context.WithValue(ctx, childReadmissionsKey{}, &childReadmissions{counted: map[string]int{}})
}

// childReadmissionsOf is the count the step's attempts share, nil for a step
// that is not under `attempts:`.
func childReadmissionsOf(ctx context.Context) *childReadmissions {
	shared, _ := ctx.Value(childReadmissionsKey{}).(*childReadmissions)
	return shared
}

// spent is how many Runs of the template were admitted in place of
// interrupted ones, in every attempt so far; own is the calling attempt's
// count, which is all there is for a step not under `attempts:`.
func (c *childReadmissions) spent(template string, own int) int {
	if c == nil {
		return own
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counted[template]
}

func (c *childReadmissions) admitted(template string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counted[template]++
}
