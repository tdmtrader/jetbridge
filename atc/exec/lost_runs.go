package exec

import (
	"context"
	"errors"
	"strconv"
	"strings"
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
	// told is called the first time the record is told of such a run
	// (OnMayBeAlive).
	told func()
	// saidBefore is set, on the build's record, when a run of the build
	// before this one said it left such a run (SaidBefore).
	saidBefore atomic.Bool

	// stopped is, on the build's record, the child runs a waited
	// run_pipeline step asked to stop and did not see end
	// (StoppedChildRuns).
	stoppedMu sync.Mutex
	stopped   []StoppedChildRun
}

// StoppedChildRun is a child run a waited run_pipeline step asked to stop
// when its wait was cut short, and left before it ended.
type StoppedChildRun struct {
	RunID  int
	Number int
	// Observe reads the run as the build that admitted it.
	Observe func(context.Context) (ChildRunStatus, error)
}

// NoteStoppedChildRun records, on the build's record, a child run a step
// asked to stop and left before it ended.
func NoteStoppedChildRun(ctx context.Context, child StoppedChildRun) {
	l, ok := ctx.Value(lostRunsKey{}).(*LostRuns)
	if !ok {
		return
	}
	for l.within != nil {
		l = l.within
	}
	l.stoppedMu.Lock()
	defer l.stoppedMu.Unlock()
	l.stopped = append(l.stopped, child)
}

// StoppedChildRuns is the child runs the build's waited run_pipeline steps
// asked to stop and left before they ended: a `timeout` over the step, a
// sibling's failure in a fail-fast in_parallel, an abort. A run that is
// stopping is not a lost run, and the build is told nothing of it. What such
// a run says of itself when it ends is still the build's to hear, and the
// build asks before it finishes. A nil LostRuns has none.
func (l *LostRuns) StoppedChildRuns() []StoppedChildRun {
	if l == nil {
		return nil
	}
	l.stoppedMu.Lock()
	defer l.stoppedMu.Unlock()
	return append([]StoppedChildRun(nil), l.stopped...)
}

// NoteMayBeAlive tells the build's record what NoteLostRunMayBeAlive tells
// it from a step: a lost run of the build may still be running its command.
func (l *LostRuns) NoteMayBeAlive() {
	l.note()
}

// SaidBefore tells the build's record that a run of the build before this
// one said it left a lost run that may be alive: the build's row says so
// and this run of its plan has not. Which step said it is not known, so no
// `attempts:` of the build makes a further attempt (saidBeforeThisRun). It
// is set before the build's steps run, and calls nothing: the row already
// says it.
func (l *LostRuns) SaidBefore() {
	l.saidBefore.Store(true)
	l.mayBeAlive.Store(true)
}

// saidBeforeThisRun reports whether a run of the build before this one left
// a lost run that may be alive.
func (l *LostRuns) saidBeforeThisRun() bool {
	for ; l != nil; l = l.within {
		if l.saidBefore.Load() {
			return true
		}
	}
	return false
}

// note records a lost run left possibly alive, here and in every record this
// one is a part of.
func (l *LostRuns) note() {
	for ; l != nil; l = l.within {
		if l.mayBeAlive.CompareAndSwap(false, true) && l.told != nil {
			l.told()
		}
	}
}

// OnMayBeAlive has tell called, once, when a step first says it leaves a lost
// run that may be alive: on the step's goroutine, before the step returns.
// It is how the build keeps the word whatever it ends as -- a build that
// succeeds past a `try`, one that is aborted, one whose Run is cancelled and
// finished by something other than the web running it. It is set before the
// build's steps run.
func (l *LostRuns) OnMayBeAlive(tell func()) {
	l.told = tell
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
// It is asked when an attempt of `attempts:` is about to be followed by
// another, which would run a command beside the pods: there, a question
// nobody answered counts as a pod that may be alive, and no further attempt
// is made. The build's own finish asks through AskEarlierPods, and keeps the
// two apart. It asks about the pods and not about what the plan did, because a plan that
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
	found, err := l.askEarlierPods(ctx, under, before)
	if err != nil {
		return "the build's pods could not be asked about (" + err.Error() + ")", true
	}
	if found != "" {
		return found + " of the build is not known to have ended", true
	}
	return "", false
}

// ErrNoRuntimeToAsk is AskEarlierPods' error when the build has nothing that
// asks the runtime: asking again changes nothing.
var ErrNoRuntimeToAsk = errors.New("nothing asks the runtime")

// AskEarlierPods is EarlierPodMayBeAlive with the answer and the failure to
// get one kept apart: it names a pod that is not known dead, "" when there
// is none or when nothing ran the build before, and returns an error when
// the pods could not be asked about. What an unanswered question means is
// the caller's: something that would run a command beside the pods takes it
// as a pod that may be alive, and something that would only record that a
// lost run may be alive does not record a question nobody answered. It is
// what the build's own finish asks, and is counted as asked before the
// build's rerun.
func (l *LostRuns) AskEarlierPods(ctx context.Context, under []atc.PlanID) (string, error) {
	return l.askEarlierPods(ctx, under, metric.EarlierPodsBeforeRerun)
}

// askEarlierPods asks and counts the answer (metric.EarlierPodsAsked).
// Nothing is counted in a build nothing ran before: nothing was asked.
func (l *LostRuns) askEarlierPods(ctx context.Context, under []atc.PlanID, before string) (string, error) {
	for ; l != nil; l = l.within {
		if !l.runBefore.Load() {
			continue
		}
		if l.earlierPods == nil {
			metric.EarlierPodsAsked(before, metric.EarlierPodsCouldNotAsk)
			return "", ErrNoRuntimeToAsk
		}
		found, err := l.earlierPods(ctx, under)
		switch {
		case err != nil:
			metric.EarlierPodsAsked(before, metric.EarlierPodsCouldNotAsk)
		case found != "":
			metric.EarlierPodsAsked(before, metric.EarlierPodsNotKnownDead)
		default:
			metric.EarlierPodsAsked(before, metric.EarlierPodsDead)
		}
		return found, err
	}
	return "", nil
}

// childReadmissions counts, for the attempts of one `attempts:`, the Runs a
// waited run_pipeline step admitted in place of interrupted ones. Each
// attempt is a call of its own with a count of its own
// (ChildRunRequest.Readmission); this is what keeps the budget
// (atc.InterruptedRunReadmissions) the step's and not each attempt's.
//
// The count is the step's and no other's: two run_pipeline steps under the
// same `attempts:` are two steps, whatever template each runs. A step is told
// from the others by where its plan is among its attempt's (site), which is
// the same place in every attempt.
//
// It is rebuilt, not stored: a web that restarted runs the attempts again in
// order, each re-attaches to the runs it had, and counts them here again. An
// attempt that is cut short before it has followed its runs again counts
// fewer than it spent, so the step also goes by the port's record of its
// earlier calls (ChildRun.EarlierReadmissions) and keeps the larger. The
// attempts of one step run one after another, so the count a step reads does
// not depend on the order its siblings are replayed in.
type childReadmissions struct {
	counts *childReadmissionCounts
	// within names the `attempts:` this one is inside an attempt of, for
	// the steps of an `attempts:` inside another: "" for the outermost.
	within string
	// places is where each plan of the attempt is among the attempt's
	// plans.
	places map[atc.PlanID]int
	// attempts is the plans of every attempt of the `attempts:`, index is
	// which of them this is, and outer is the attempt of another
	// `attempts:` this one is inside, nil for the outermost.
	attempts [][]atc.PlanID
	index    int
	outer    *childReadmissions
}

type childReadmissionCounts struct {
	mu      sync.Mutex
	counted map[string]int
}

type childReadmissionsKey struct{}

// countsOfAttempts is the counts the attempts of one `attempts:` share: the
// outermost's, for one inside an attempt of another.
func countsOfAttempts(ctx context.Context) *childReadmissionCounts {
	if outer, ok := ctx.Value(childReadmissionsKey{}).(*childReadmissions); ok {
		return outer.counts
	}
	return &childReadmissionCounts{counted: map[string]int{}}
}

// withChildReadmissions is ctx under which the steps of attempt index of the
// attempts whose plans are attempts count in counts with the steps in the
// same places of the other attempts.
func withChildReadmissions(ctx context.Context, counts *childReadmissionCounts, attempts [][]atc.PlanID, index int) context.Context {
	var plans []atc.PlanID
	if index < len(attempts) {
		plans = attempts[index]
	}
	attempt := &childReadmissions{counts: counts, places: make(map[atc.PlanID]int, len(plans)), attempts: attempts, index: index}
	for place, plan := range plans {
		attempt.places[plan] = place
	}
	if outer, ok := ctx.Value(childReadmissionsKey{}).(*childReadmissions); ok {
		attempt.outer = outer
		if len(attempts) > 0 && len(attempts[0]) > 0 {
			attempt.within = outer.site(attempts[0][0]) + "."
		}
	}
	return context.WithValue(ctx, childReadmissionsKey{}, attempt)
}

// childReadmissionsOf is the count the step's attempts share, nil for a step
// that is not under `attempts:`.
func childReadmissionsOf(ctx context.Context) *childReadmissions {
	shared, _ := ctx.Value(childReadmissionsKey{}).(*childReadmissions)
	return shared
}

// placeOf is where plan is among its attempt's plans. A plan made while the
// build runs -- the steps an across makes -- has the id of one of the
// attempt's plans before a "/": it is at that plan's place, and after is
// what follows.
func (c *childReadmissions) placeOf(plan atc.PlanID) (place int, after string, known bool) {
	if place, ok := c.places[plan]; ok {
		return place, "", true
	}
	id := string(plan)
	for cut := strings.LastIndex(id, "/"); cut > 0; cut = strings.LastIndex(id[:cut], "/") {
		if place, ok := c.places[atc.PlanID(id[:cut])]; ok {
			return place, id[cut:], true
		}
	}
	return 0, "", false
}

// site names the step of plan across the attempts: where the plan is among
// its attempt's. A plan the attempt was not told of is named by its id, and
// counts on its own.
func (c *childReadmissions) site(plan atc.PlanID) string {
	if place, after, known := c.placeOf(plan); known {
		return c.within + strconv.Itoa(place) + after
	}
	return c.within + "plan " + string(plan)
}

// earlier is the plans of the step of plan in the attempts before this one:
// the calls the step made before this call, each with a child Run of its
// own. For an `attempts:` inside an attempt of another, they include every
// attempt of it in the outer one's earlier attempts. It is nil for a step
// that is not under `attempts:`, in a first attempt, or of a plan the attempt
// was not told of.
func (c *childReadmissions) earlier(plan atc.PlanID) []atc.PlanID {
	if c == nil {
		return nil
	}
	place, after, known := c.placeOf(plan)
	if !known {
		return nil
	}
	var same []atc.PlanID
	for _, attempt := range c.attempts {
		if place < len(attempt) {
			same = append(same, atc.PlanID(string(attempt[place])+after))
		}
	}
	var earlier []atc.PlanID
	if c.outer != nil {
		for _, plan := range same {
			earlier = append(earlier, c.outer.earlier(plan)...)
		}
	}
	return append(earlier, same[:min(c.index, len(same))]...)
}

// later is the plans of the step of plan in the attempts after this one: the
// calls the step makes once this attempt is over. For an `attempts:` inside
// an attempt of another, they include every attempt of it in the outer
// one's later attempts. It is nil for a step that is not under `attempts:`,
// in a last attempt, or of a plan the attempt was not told of.
func (c *childReadmissions) later(plan atc.PlanID) []atc.PlanID {
	if c == nil {
		return nil
	}
	place, after, known := c.placeOf(plan)
	if !known {
		return nil
	}
	var same []atc.PlanID
	for _, attempt := range c.attempts {
		if place < len(attempt) {
			same = append(same, atc.PlanID(string(attempt[place])+after))
		}
	}
	var later []atc.PlanID
	if c.index+1 < len(same) {
		later = append(later, same[c.index+1:]...)
	}
	if c.outer != nil {
		for _, plan := range same {
			later = append(later, c.outer.later(plan)...)
		}
	}
	return later
}

// spent is how many Runs the step of plan admitted in place of interrupted
// ones, in every attempt so far; own is the calling attempt's count, which is
// all there is for a step not under `attempts:`.
func (c *childReadmissions) spent(plan atc.PlanID, own int) int {
	if c == nil {
		return own
	}
	c.counts.mu.Lock()
	defer c.counts.mu.Unlock()
	return c.counts.counted[c.site(plan)]
}

// admitted counts a Run the step of plan admitted, or found already admitted,
// in place of an interrupted one.
func (c *childReadmissions) admitted(plan atc.PlanID) {
	if c == nil {
		return
	}
	c.counts.mu.Lock()
	defer c.counts.mu.Unlock()
	c.counts.counted[c.site(plan)]++
}
