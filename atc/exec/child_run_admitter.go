package exec

import (
	"context"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/runs"
)

// ChildRunAdmitter admits one child run for one node of one build.
//
// It is declared here rather than imported because the only production
// implementation is atc/agent/composition, and atc/exec may not name the
// agentic layer -- architecture_test.go permits exactly one core package to,
// and that package is the composition root. So exec states what it needs and
// takes whatever satisfies it; the adapter from this shape to composition's
// lives in atc/atccmd, and neither this file nor the step knows it exists.
//
// The types on the request are core's own: atc for the plan's values and
// atc/runs for admission's, which is core importing core. See
// docs/superpowers/specs/2026-09-08-run-pipeline-step-design.md.
type ChildRunAdmitter interface {
	AdmitChildRun(context.Context, ChildRunRequest) (ChildRun, error)

	// ObserveChildRun reads a child run's status. Each call is one short
	// read: a waiting step polls it and holds nothing in between.
	ObserveChildRun(context.Context, ChildRunObservation) (ChildRunStatus, error)

	// CancelChildRun asks for a child run to stop. It is nil when the run
	// was already being cancelled or had already finished, so a step
	// cancelling on its way out need not tell those apart.
	CancelChildRun(context.Context, ChildRunCancellation) error
}

// ChildRunRequest is one node of one build asking for one child run.
//
// BuildID and PlanID are the call's identity and the only things it is derived
// from: the same node asking twice re-attaches rather than admitting a second
// run. InputDigest is not part of that identity -- it is the sealed inputs,
// recorded on the first admission and compared on every later one, so that a
// re-attach whose inputs have moved is refused rather than silently answered
// with a run that was admitted for something else.
type ChildRunRequest struct {
	BuildID int
	PlanID  atc.PlanID

	Template  runs.TemplateRef
	Params    atc.RunParams
	Principal runs.Principal

	// Inputs binds the child's declared run inputs, each to a result of an
	// earlier child run. Core's replay compares them with the inputs the
	// run was first admitted with, so a moved binding is refused.
	Inputs map[string]atc.RunInputSource

	InputDigest string

	// Readmission is 0 for the call's first child run and n for the nth run
	// admitted in place of one that was interrupted (atc.RunInterruption).
	// It is part of the call's identity: the same node asking twice with
	// the same Readmission re-attaches, and each Readmission is a run of
	// its own. A step asks for one only after it has observed the run
	// before it terminal, so one child of a call runs at a time.
	Readmission int

	// ReattachOnly asks for the run already admitted for this Readmission
	// and admits none: the answer for a call that has none is a ChildRun
	// that says Absent. It is how a step that would admit no further run
	// in place of an interrupted one still finds the run a web before it
	// admitted, which it is always attached to again.
	ReattachOnly bool

	// After is the plans of the calls the same step made in the attempts
	// of an `attempts:` before this one, each with a child run of its own.
	// A run is admitted for this call only once the last run of each of
	// them has ended, and not at all when one of them says a lost run of
	// it may be alive: the answer is then a ChildRun that names that run
	// as Earlier, and nothing was admitted. A request the port already
	// holds a run for re-attaches to it whatever the earlier ones say.
	After []atc.PlanID

	// Before is the plans of the calls the same step makes in the attempts
	// of an `attempts:` after this one. Once one of them has a run, this
	// call's attempt is over: the port admits no run for it that it does
	// not already hold, and answers with a ChildRun that says Superseded.
	// A build's plan run again from the top makes the earlier attempt's
	// calls again, and the later attempt's run may be running.
	Before []atc.PlanID
}

// ChildRun is the admitted run, in the terms the step reports it in.
//
// Number rather than RunID is what the stdout line and the run's URL are built
// from: the id is a primary key nothing outside the database is addressed by,
// and the number is the ordinal a person sees in the web and passes to fly.
// Replayed distinguishes a run this call admitted from one it found.
//
// Absent answers a ReattachOnly request for which no run was ever admitted:
// there is no run, and none was admitted by the asking.
//
// Earlier answers a request with After for which nothing was admitted: the
// run of an earlier call of the step that has not ended, or that ended
// saying a lost run of it may be alive.
//
// Superseded answers a request with Before for which nothing was admitted: a
// later call of the step already has a run.
//
// EarlierReadmissions is how many runs the calls the request named as After
// were given in place of interrupted ones, by the port's own record of them.
// It is what the step's budget goes by when the build's memory holds fewer:
// a web that restarted counts an earlier attempt's runs only as that attempt
// follows them again, and an attempt cut short follows none.
type ChildRun struct {
	RunID      int
	Number     int
	Replayed   bool
	Absent     bool
	Earlier    *ChildRunStatus
	Superseded bool

	EarlierReadmissions int
}

// ChildRunObservation is a step asking after the child run it admitted, as
// the build it is running in.
type ChildRunObservation struct {
	RunID     int
	Principal runs.Principal
}

// BuildChildRuns reads what a build has by way of child runs, from the
// port's own record of the build's calls: the last run of each. The engine
// asks it as a build finishes, because what its steps left with it in memory
// (LostRuns.StoppedChildRuns) ends with the web, and a plan run again does
// not always reach the step that would leave it again. The web's adapter
// over the composition service is the one implementation.
type BuildChildRuns interface {
	ChildRunsOfBuild(context.Context, BuildChildRunsRequest) ([]ChildRunStatus, error)
}

// BuildChildRunsRequest is a build asking after its own child runs, as
// itself.
type BuildChildRunsRequest struct {
	BuildID   int
	Principal runs.Principal
}

// ChildRunStatus is a child run's status as the step reads it: running until
// the run publishes a terminal status, then that status for good.
// CancellationRequested says a stop has been asked for while the run may
// still read running.
type ChildRunStatus struct {
	RunID                 int
	Number                int
	Status                atc.RunStatus
	CancellationRequested bool
	// Interruption is set on a child run that ended errored because step
	// pods were lost with their nodes, and for no other reason.
	Interruption *atc.RunInterruption
}

// Terminal reports whether the child run has finished.
func (s ChildRunStatus) Terminal() bool { return s.Status != atc.RunStatusRunning }

// ChildRunCancellation is a step asking for the child run it admitted to be
// stopped. Reason is recorded on the run when it is not empty.
type ChildRunCancellation struct {
	RunID     int
	Principal runs.Principal
	Reason    string
}
