package composition_test

import (
	"context"
	"sync"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/agent/composition"
	"github.com/concourse/concourse/atc/runs"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// gatedAdmitter is the real port with a barrier in front of Begin.
//
// It embeds the real Admitter and overrides one method -- the house pattern
// for injecting a condition without a double. AdmitVersionedRun, the claim, the
// transaction and the connection underneath are all the production ones; the
// only thing added is that neither goroutine issues its claim until both have
// a transaction open.
//
// The gate is at Begin and not at the claim, and that is forced rather than
// chosen. Under READ COMMITTED the loser's INSERT ... ON CONFLICT DO NOTHING
// does not return until the winner's transaction ends, so a barrier that
// waited for both claims to be *attempted* before releasing the winner's
// commit would deadlock: the loser is parked inside Postgres and the winner
// inside Go.
//
// What the gate buys, stated so nobody mistakes it for more: it makes the
// blocking path expected, not guaranteed. Once both Begins have returned,
// scheduling can still let the winner admit and commit before the loser issues
// its claim, in which case the loser finds the committed iteration row on its
// first read and never blocks. That is acceptable -- every outcome asserted
// below is required of both schedules -- and it is not what makes this
// falsifiable. The falsifier is dropping the unique constraint, which fails
// under any schedule at all, including a fully serial one.
type gatedAdmitter struct {
	runs.Admitter

	opened     chan struct{}
	peerOpened chan struct{}
}

func (a gatedAdmitter) Begin(ctx context.Context) (runs.Transaction, error) {
	tx, err := a.Admitter.Begin(ctx)
	if err != nil {
		return nil, err
	}

	close(a.opened)
	<-a.peerOpened

	return tx, nil
}

// A2.
var _ = Describe("two admissions of the same call, racing on two connections", func() {
	var (
		ctx      context.Context
		services [2]*composition.Service
	)

	BeforeEach(func() {
		ctx = context.Background()

		gates := [2]chan struct{}{make(chan struct{}), make(chan struct{})}

		for i := range services {
			// A connection of its own, not a second handle on the suite's:
			// two goroutines sharing one pool would serialize on it and the
			// race would never happen. One connection each, which is also the
			// budget an admission has to fit in -- so this is two racing
			// admissions on exactly two connections, not two on a slack pool.
			conn := postgresRunner.OpenConn()
			DeferCleanup(func() {
				Expect(conn.Close()).To(Succeed())
			})

			services[i] = composition.NewService(gatedAdmitter{
				Admitter:   newAdmitter(conn),
				opened:     gates[i],
				peerOpened: gates[1-i],
			})
		}
	})

	// Deliberately no lock.NewBuildTrackingLockID anywhere in this file. The
	// lock is what makes the two-tracker version of this test pass vacuously,
	// and it is released while a draining web's goroutine is still live -- so
	// the consumer has to be correct with it out of the picture entirely.
	It("admits exactly one run, and both callers get it", func() {
		req := composition.Request{
			BuildID:     buildID,
			PlanID:      atc.PlanID("race/1"),
			Template:    templateRef,
			Principal:   principal,
			InputDigest: "sha256:raced",
		}

		var (
			results [2]composition.Result
			errs    [2]error
			wg      sync.WaitGroup
		)

		wg.Add(len(services))
		for i, service := range services {
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				results[i], errs[i] = service.Admit(ctx, req)
			}()
		}
		wg.Wait()

		Expect(errs[0]).NotTo(HaveOccurred())
		Expect(errs[1]).NotTo(HaveOccurred())

		Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(1))
		Expect(countOf("SELECT count(*) FROM composition_calls")).To(Equal(1))
		Expect(countOf("SELECT count(*) FROM composition_iterations")).To(Equal(1))

		Expect(results[0].RunID).To(Equal(results[1].RunID))
		Expect(results[0].RunID).To(Equal(iterationRunID(buildID, "race/1")))

		// Exactly one of them admitted; the other re-attached. Which one is
		// the schedule's business, not the contract's.
		Expect(results[0].Replayed).NotTo(Equal(results[1].Replayed))

		// And both report the run's number, which is the fact a caller shows a
		// person. The two got it by different routes -- the winner off the run
		// the port handed its before-commit hook, the loser by reading it back
		// through the port inside the transaction it was already holding --
		// and the second of those routes runs here on its own connection,
		// under the blocking claim, which is the only place in this suite it
		// does.
		Expect(results[0].Number).To(Equal(results[1].Number))
		Expect(results[0].Number).To(Equal(runNumber(results[0].RunID)))
	})
})

// metAdmitter is the real port with a meeting point in front of the
// admission itself: by then a request has made every check this package
// makes of the step's other attempts. Each side says it has arrived and
// waits for the other, for a while: two requests that are serialized never
// both arrive, and the one that holds the way goes on alone.
type metAdmitter struct {
	runs.Admitter

	arrived     chan struct{}
	peerArrived chan struct{}
}

func (a metAdmitter) AdmitVersionedRun(ctx context.Context, tx runs.Tx, admission runs.Admission) (runs.Run, bool, error) {
	close(a.arrived)
	select {
	case <-a.peerArrived:
	case <-time.After(time.Second):
	}
	return a.Admitter.AdmitVersionedRun(ctx, tx, admission)
}

// One child of a step runs at a time across its attempts. Two webs can ask
// for the same build at once -- the tracking lock is released while a
// draining web's step is still live -- and they need not ask the same thing:
// the web that is draining asks for a Run in place of the earlier attempt's
// interrupted one, while the web that took the build over, whose own run of
// that attempt was cut short, asks for the later attempt's first.
var _ = Describe("an earlier attempt's readmission and a later attempt's first admission, racing on two connections", func() {
	It("admits one of them, and tells the other of it", func() {
		ctx := context.Background()
		earlier := composition.Request{
			BuildID:     buildID,
			PlanID:      atc.PlanID("race/first"),
			Template:    templateRef,
			Principal:   principal,
			InputDigest: "sha256:raced",
			Before:      []atc.PlanID{"race/second"},
		}
		first, err := service.Admit(ctx, earlier)
		Expect(err).NotTo(HaveOccurred())
		_, err = dbConn.Exec(`ALTER TABLE pipeline_runs DISABLE TRIGGER run_terminal_result_match`)
		Expect(err).NotTo(HaveOccurred())
		_, err = dbConn.Exec(`UPDATE pipeline_runs SET status = 'errored', completed_at = now(), result_manifest = '{}' WHERE id = $1`, first.RunID)
		Expect(err).NotTo(HaveOccurred())
		_, err = dbConn.Exec(`ALTER TABLE pipeline_runs ENABLE TRIGGER run_terminal_result_match`)
		Expect(err).NotTo(HaveOccurred())

		again := earlier
		again.Readmission = 1
		later := composition.Request{
			BuildID:     buildID,
			PlanID:      atc.PlanID("race/second"),
			Template:    templateRef,
			Principal:   principal,
			InputDigest: "sha256:raced",
			After:       []atc.PlanID{"race/first"},
		}

		meet := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
		var services [2]*composition.Service
		for i := range services {
			conn := postgresRunner.OpenConn()
			DeferCleanup(func() {
				Expect(conn.Close()).To(Succeed())
			})
			services[i] = composition.NewService(metAdmitter{
				Admitter:    newAdmitter(conn),
				arrived:     meet[i],
				peerArrived: meet[1-i],
			})
		}

		var (
			results [2]composition.Result
			errs    [2]error
			wg      sync.WaitGroup
		)
		wg.Add(2)
		for i, req := range []composition.Request{again, later} {
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				results[i], errs[i] = services[i].Admit(ctx, req)
			}()
		}
		wg.Wait()
		Expect(errs[0]).NotTo(HaveOccurred())
		Expect(errs[1]).NotTo(HaveOccurred())

		Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(2), "both were admitted: two children of one step run at once")
		readmitted, followed := results[0], results[1]
		if readmitted.RunID != 0 {
			By("the earlier attempt's readmission was first: the later attempt is held for its Run")
			Expect(followed.RunID).To(BeZero())
			Expect(followed.Earlier).NotTo(BeNil())
			Expect(followed.Earlier.Run.ID).To(Equal(readmitted.RunID))
		} else {
			By("the later attempt was first: the earlier attempt is over")
			Expect(readmitted.Superseded).To(BeTrue())
			Expect(followed.RunID).NotTo(BeZero())
		}
	})
})

// countedAdmitter is the real port, telling the spec of each transaction a
// request is about to open, before it is opened: between two of them the
// request holds nothing, and whatever another web commits there is what the
// next one has to see.
type countedAdmitter struct {
	runs.Admitter

	begins *int
	before func(n int)
}

func (a countedAdmitter) Begin(ctx context.Context) (runs.Transaction, error) {
	*a.begins++
	a.before(*a.begins)
	return a.Admitter.Begin(ctx)
}

// A later attempt is told how many Runs the step's earlier calls were given
// in place of interrupted ones, and keeps the step's budget by it. That is
// only worth what it was when the later attempt's own Run was admitted: once
// it has one, the earlier calls are given no more.
var _ = Describe("an earlier attempt's replacement Run admitted, and ended, while a later attempt's request is being made", func() {
	It("is counted in what the later attempt is told", func() {
		ctx := context.Background()
		earlier := composition.Request{
			BuildID:     buildID,
			PlanID:      atc.PlanID("count/first"),
			Template:    templateRef,
			Principal:   principal,
			InputDigest: "sha256:counted",
			Before:      []atc.PlanID{"count/second"},
		}
		end := func(runID int) {
			GinkgoHelper()
			_, err := dbConn.Exec(`ALTER TABLE pipeline_runs DISABLE TRIGGER run_terminal_result_match`)
			Expect(err).NotTo(HaveOccurred())
			_, err = dbConn.Exec(`UPDATE pipeline_runs SET status = 'errored', completed_at = now(), result_manifest = '{}' WHERE id = $1`, runID)
			Expect(err).NotTo(HaveOccurred())
			_, err = dbConn.Exec(`ALTER TABLE pipeline_runs ENABLE TRIGGER run_terminal_result_match`)
			Expect(err).NotTo(HaveOccurred())
		}
		first, err := service.Admit(ctx, earlier)
		Expect(err).NotTo(HaveOccurred())
		end(first.RunID)

		conn := postgresRunner.OpenConn()
		DeferCleanup(func() {
			Expect(conn.Close()).To(Succeed())
		})
		begins := 0
		later := composition.NewService(countedAdmitter{
			Admitter: newAdmitter(conn),
			begins:   &begins,
			// After the request's first reading of its own tables, and
			// before its next: another web is given the earlier attempt's
			// replacement, which ends at once.
			before: func(n int) {
				if n != 2 {
					return
				}
				defer GinkgoRecover()
				again := earlier
				again.Readmission = 1
				replacement, err := service.Admit(ctx, again)
				Expect(err).NotTo(HaveOccurred())
				Expect(replacement.RunID).NotTo(BeZero())
				end(replacement.RunID)
			},
		})

		admitted, err := later.Admit(ctx, composition.Request{
			BuildID:     buildID,
			PlanID:      atc.PlanID("count/second"),
			Template:    templateRef,
			Principal:   principal,
			InputDigest: "sha256:counted",
			After:       []atc.PlanID{"count/first"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(admitted.RunID).NotTo(BeZero())
		Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(3))
		Expect(admitted.EarlierReadmissions).To(Equal(1), "the replacement was admitted before this Run and is not in its count")
	})
})
