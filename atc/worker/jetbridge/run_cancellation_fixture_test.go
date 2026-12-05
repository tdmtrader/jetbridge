package jetbridge

import (
	"context"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/db/lock"
	"github.com/concourse/concourse/atc/runs"
	"github.com/concourse/concourse/hangar/executioncontrol"
)

// runDatabase opens a migrated database for one spec. The suite's PostgreSQL
// belongs to the external test package, which hands it over here.
var runDatabase func() (db.DbConn, lock.LockFactory)

// SetRunDatabaseForTest is how the external test package hands over its
// PostgreSQL.
func SetRunDatabaseForTest(open func() (db.DbConn, lock.LockFactory)) { runDatabase = open }

// abortedRunBuild is a Run's build with one admitted exact execution, in a
// real database, and the Run's cancellation worker as the web wires it
// (atccmd: the factory, runs.CancellationExecutions, the factory's finality).
// Only the node plane is the spec's: the OutputSource it passes to cancel.
type abortedRunBuild struct {
	conn      db.DbConn
	factory   db.PipelineRunFactory
	build     db.Build
	admission db.RunExecutionAdmission
	// worker is the one cancellation worker's lease owner across passes.
	worker string
}

// newAbortedRunBuild creates the Run and admits its build's execution of kind
// on the node. The identity the database chose is the execution's: the step
// must be started under it.
func newAbortedRunBuild(ctx context.Context, kind db.ContainerType, node, nodeUID string) *abortedRunBuild {
	GinkgoHelper()
	conn, locks := runDatabase()
	_, err := db.SetHangarEnabled(ctx, conn, true)
	Expect(err).ToNot(HaveOccurred())
	team, err := db.NewTeamFactory(conn, locks).CreateTeam(atc.Team{Name: "run-cancellation"})
	Expect(err).ToNot(HaveOccurred())
	template, _, err := team.SavePipeline(atc.PipelineRef{Name: "caught-by-a-switch"}, atc.Config{
		Template: true,
		Jobs: atc.JobConfigs{{Name: "entry", PlanSequence: []atc.Step{{Config: &atc.TaskStep{
			Name: "task", Config: &atc.TaskConfig{Platform: "linux", Run: atc.TaskRunConfig{Path: "true"}},
		}}}}},
	}, 0, false)
	Expect(err).ToNot(HaveOccurred())

	fixture := &abortedRunBuild{conn: conn, factory: db.NewPipelineRunFactory(conn, locks), worker: uuid.NewString()}
	fixture.inTx(func(tx db.Tx) error {
		creation, err := fixture.factory.CreateRunInTx(ctx, tx, template, db.RunParams{}, "creator", db.RunCreationOpts{HangarOutput: true})
		if err != nil {
			return err
		}
		Expect(creation.EntryBuilds).To(HaveLen(1))
		fixture.build = creation.EntryBuilds[0]
		return nil
	})
	fixture.inTx(func(tx db.Tx) error {
		admission, owned, err := fixture.factory.AdmitRunExecution(ctx, tx, db.RunExecutionRequest{
			BuildID: fixture.build.ID(), PlanID: "step", Kind: kind, NodeName: node, NodeUID: nodeUID,
		})
		Expect(owned).To(BeTrue())
		fixture.admission = admission
		return err
	})
	return fixture
}

func (f *abortedRunBuild) inTx(fn func(db.Tx) error) {
	GinkgoHelper()
	tx, err := f.conn.Begin()
	Expect(err).ToNot(HaveOccurred())
	defer db.Rollback(tx)
	Expect(fn(tx)).To(Succeed())
	Expect(tx.Commit()).To(Succeed())
}

// retain is the step's recordWitness: the Run retains what the node
// acknowledged.
func (f *abortedRunBuild) retain(ctx context.Context, witness executioncontrol.Acknowledgement) error {
	tx, err := f.conn.Begin()
	if err != nil {
		return err
	}
	defer db.Rollback(tx)
	if err := f.factory.RecordRunExecutionWitness(ctx, tx, f.build.ID(), f.admission.PlanID, witness); err != nil {
		return err
	}
	return tx.Commit()
}

// abort is the operator aborting the build with no web tracking it: its
// execution is open, so the build cannot finish and a build closure is owed.
func (f *abortedRunBuild) abort() {
	GinkgoHelper()
	Expect(f.build.MarkAsAborted()).To(Succeed())
	Expect(f.build.Finish(db.BuildStatusAborted)).To(MatchError(atc.ErrRunOutputPending))
}

// cancel is one pass of the Run's cancellation worker over source, with every
// operation it backed off made due first.
func (f *abortedRunBuild) cancel(ctx context.Context, source runs.CancellationExecutionSource) {
	GinkgoHelper()
	_, err := f.conn.Exec(`UPDATE pipeline_run_cancellation_operations SET next_at=now() - interval '1 second' WHERE completed_at IS NULL`)
	Expect(err).ToNot(HaveOccurred())
	worker := &runs.CancellationWorker{Conn: f.conn, Factory: f.factory, OwnerID: f.worker,
		Actions: runs.CancellationActionSet{f.factory,
			&runs.CancellationExecutions{Conn: f.conn, Factory: f.factory, Source: source},
			runs.CancellationActionFunc(f.factory.ExecuteCancellationFinality)}}
	// A pass reports the operations it could not complete; the specs read
	// what the Run recorded instead.
	_ = worker.Run(ctx)
}

// executionClosed reports whether the Run has recorded the execution closed.
func (f *abortedRunBuild) executionClosed() bool {
	GinkgoHelper()
	var closed bool
	Expect(f.conn.QueryRow(`SELECT EXISTS(SELECT 1 FROM pipeline_run_execution_closures WHERE execution_id=$1 AND execution_fence=$2)`,
		string(f.admission.Identity.ExecutionID), int64(f.admission.Identity.Fence)).Scan(&closed)).To(Succeed())
	return closed
}

// buildAborted reports whether the build has finished as aborted.
func (f *abortedRunBuild) buildAborted() bool {
	GinkgoHelper()
	var completed bool
	var status string
	Expect(f.conn.QueryRow(`SELECT completed,status FROM builds WHERE id=$1`, f.build.ID()).Scan(&completed, &status)).To(Succeed())
	return completed && status == string(db.BuildStatusAborted)
}

// closes runs cancellation passes until the Run has recorded the execution
// closed and the build has finished, or reports what stayed open.
func (f *abortedRunBuild) closes(ctx context.Context, source runs.CancellationExecutionSource) {
	GinkgoHelper()
	Eventually(func() bool {
		f.cancel(ctx, source)
		return f.executionClosed() && f.buildAborted()
	}, 30*time.Second, 200*time.Millisecond).Should(BeTrue(), "the aborted build's execution was never recorded closed")
}
