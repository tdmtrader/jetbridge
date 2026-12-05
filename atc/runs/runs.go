// Package runs is core's publisher of pipeline-run admission.
//
// # Why the package exists
//
// atc/db.PipelineRunFactory.CreateRunInTx is the extension point every
// composition feature rests on, and every one of its non-stdlib parameters and
// refusals is an atc/db type. A package that called it directly would import
// atc/db, and that is exactly the coupling architecture_test.go's ratchet
// exists to keep out of the layers above core -- mcpserver's pin records what
// happens when a second caller reaches past core's handlers into its database:
// its authorization drifted from the route it shadowed until it no longer
// enforced the same rules.
//
// So this package sits on the seam. It is core, classified as core by
// architecture_test.go, and it may import atc/db freely. What it publishes is
// the seam re-expressed in types a caller that cannot see atc/db can name --
// its own transaction interfaces, its own run struct, its own typed refusals.
//
// # The rule, stated exactly
//
// The port's exported *method* signatures name no atc/db type. NewAdmitter
// does name three, and cannot avoid it: there is no way to construct something
// over CreateRunInTx without naming the collaborator that owns it. The
// constructor is called from the composition root (atc/atccmd) and from suite
// files -- never from a consumer. This is the shape gc.NewDestroyer already
// uses (atc/gc/destroyer.go). A consumer holds an Admitter and never builds
// one, which is what makes the boundary checkable: atc/runs/db_free_consumer_test.go
// is a consumer whose import block contains no atc/db, and
// composition_boundary_test.go asserts that from outside the package.
//
// # What the port owns, and what it does not
//
// It owns authorization, because an in-process caller has no route to own it:
// there is no request, no handler factory and no team-scoped path segment, so
// the predicate the public create route applies has to be applied here or not
// at all. It owns resolving a template from a reference, which is also what
// lets it tell "no such pipeline" from "that pipeline is not a template" --
// a distinction CreateRunInTx cannot make, because by the time it runs the
// pipeline is already resolved.
//
// It owns the one read a consumer is allowed of a run it already admitted.
// LookupRun exists because the alternative is worse: a consumer holding a run
// id it recorded and wanting the run's number would write the SELECT itself,
// and a SELECT out of an agentic package into pipeline_runs is a coupling no
// import graph can see, because SQL names no packages. Core publishes the read
// so that the reach guard keeps meaning something. It answers with Run and
// nothing more, so reading a run back tells a consumer exactly what admitting
// one tells it.
//
// It also owns the two things a build may do to a child run after admitting
// it: observe its status and request its cancellation. Both are authorized
// against the team that owns the run's template, in one short transaction of
// their own, and cancellation goes through the one operation that records the
// cancel fence.
//
// It does not own the transaction. Admission runs inside one the caller
// opened, so that a caller can commit its own rows in the same transaction as
// the run -- which is the only way a consumer-side call record and the run it
// admitted can be atomic. Begin is published for that reason and no other.
//
// It does not read any consumer's tables. A consumer's call record remains the
// consumer's. Admission retains core's scoped invocation identity atomically
// with its Run and repeats authorization before replay; there is no legacy
// admission any more.
package runs

import (
	"context"
	"database/sql"

	"github.com/Masterminds/squirrel"
	"github.com/concourse/concourse/atc"
)

// Tx is the transaction handle the port hands out and takes back.
//
// It is deliberately structural rather than an adapter: db.Tx satisfies it
// with no wrapper at the call site, so Begin can return the value BeginTx gave
// it by plain interface assignment, and AdmitVersionedRun can pass it back down. That
// assignment is the cheapest possible check that this interface is right --
// widen it wrongly and the port stops compiling.
//
// It is not stdlib-only. QueryRowContext returns squirrel.RowScanner because
// db.Tx's does; squirrel is a module dependency already and out-of-module
// imports are not what the reach guard counts, so a consumer calls .Scan() on
// the result without naming the package. Dropping the method to avoid the
// mention would buy nothing and would turn every single-row read into a
// QueryContext plus Next plus Scan.
type Tx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) squirrel.RowScanner
}

// Transaction is what a consumer holds: a Tx it may also finish.
//
// The split from Tx is not decoration. AdmitVersionedRun and the before-commit callback
// take a Tx, so neither can commit: the callback runs inside the caller's
// transaction, and a callback that could commit there would take a lifecycle
// the caller owns. Only the value Begin returned can be finished, and only by
// whoever opened it.
type Transaction interface {
	Tx

	Commit() error
	Rollback() error
}

// TemplateRef names the template to admit a run of.
//
// The team name is part of the reference rather than derived from the
// principal: an in-process caller has no team-scoped route to inherit one
// from, and admission is scoped by the template's team.
type TemplateRef struct {
	Team     string
	Pipeline atc.PipelineRef
}

// Principal is the caller's already-verified identity, in one of its two
// forms. The port does not authenticate; a caller that presents an identity it
// did not verify has already lost.
//
// The two forms are not variants of one thing, and that is why they are two
// fields rather than an interface with a method: they are authorized by
// different rules against different evidence, and a caller that sets both has
// not made a request the port can answer. See ErrPrincipalAmbiguous.
type Principal struct {
	// Claims is a verified token's claims, in the shape the API's token
	// verification produces -- the same map the request accessor reads. The
	// port derives two things from them: the role verdict on the template's
	// team, and the display identity recorded as the run's creator. Exactly
	// one of Claims and Build is set.
	Claims map[string]any

	// Build is a build acting for itself. A build carries no token and so has
	// no claims to present; what it has is the team it belongs to, and that is
	// the whole of its authority. It is authorized for that team and no other,
	// which is the rule set_pipeline already applies to a build mutating
	// pipeline configs on its own team.
	Build *BuildPrincipal

	// Queue is a landing queue acting for its team: the third form, with
	// the build form's rule (its own team and no other) and no row to verify,
	// because the queue is core's own component and not a caller across a
	// trust boundary. See QueuePrincipal.
	Queue *QueuePrincipal
}

// BuildPrincipal identifies the build a run is admitted on behalf of.
//
// Everything on it comes from the build's own step metadata, which the exec
// step already holds: the step reads no database to assemble it. The port
// does. Every field here is an assertion the caller makes about itself across
// an in-process boundary that signs nothing, so admission holds all of them
// against the builds row BuildID names -- the team it really belongs to, that
// it has not finished or been aborted, and that the names it gives are the
// ones on the row. See authorizeBuild.
//
// The names beyond TeamName are also the whole of the created_by string --
// they say which build asked, in the form a person reading
// pipeline_runs.created_by can follow back to it -- which is the other reason
// they are checked rather than trusted: a provenance record assembled from
// unverified fields is a record that can lie.
type BuildPrincipal struct {
	TeamName     string
	PipelineName string
	JobName      string
	BuildName    string
	BuildID      int
}

// Admission is one request to admit one run.
type Admission struct {
	Template  TemplateRef
	Params    atc.RunParams
	Inputs    map[string]atc.RunInputSource
	Principal Principal

	// ContractKey is the caller's identity for this invocation. Admission
	// validates the bounded alphabet and owns replay scoped to team, base
	// template and stable principal (a person's subject, or a build's team and
	// calling pipeline).
	ContractKey string

	// BeforeCommit runs inside the caller's transaction after the run and its
	// payload pipeline exist and before the caller commits. Returning an error
	// aborts creation. This is where a consumer writes the rows that must be
	// atomic with the run.
	BeforeCommit func(Tx, Run) error
}

// Run is the admitted run's identity, in the port's own terms.
//
// Deliberately a plain struct and not db.PipelineRun: the interface would drag
// atc.RunStatus's neighbours and the whole header model across the boundary,
// which is precisely the leak this package exists to prevent. LookupRun
// returns this same struct for a run that already exists: a consumer that reads
// a run back learns what a consumer that admitted one learns. The one further
// fact a consumer may learn is where the run is in its life, and only through
// ObserveRun, which authorizes the asking and answers with RunStatus.
type Run struct {
	ID         int
	Number     int
	TemplateID int
	PayloadID  int
	CreatedBy  string
}

// RunStatus is what ObserveRun answers: the run's identity, its status, and
// whether a cancellation has been requested for it.
//
// Status is atc.RunStatus, the same value GET runs/:number reports: running
// until the run's one terminal publication, then succeeded, failed, errored or
// aborted, and never anything else afterwards. CancellationRequested is the
// cancel fence. A cancelled run stays running until the cancellation worker
// settles it, so a waiter reads the two together to tell "still going" from
// "being stopped".
type RunStatus struct {
	Run                   Run
	Status                atc.RunStatus
	CancellationRequested bool
	// Interruption is set on an interrupted run: one that ended errored
	// because step pods were lost with their nodes, and for no other
	// reason. A consumer that waits on the run reads here whether to admit
	// another in its place.
	Interruption *atc.RunInterruption
}

// Terminal reports whether the run has published its final status.
func (s RunStatus) Terminal() bool { return s.Status != atc.RunStatusRunning }
