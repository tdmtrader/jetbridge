package composition_test

import (
	"context"
	"strings"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/agent/composition"
	"github.com/concourse/concourse/atc/runs"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("admitting a child run", func() {
	var (
		ctx context.Context
		req composition.Request
	)

	BeforeEach(func() {
		ctx = context.Background()
		req = composition.Request{
			BuildID:     buildID,
			PlanID:      atc.PlanID("1/2"),
			Template:    templateRef,
			Principal:   principal,
			InputDigest: "sha256:aaa",
		}
	})

	// A1. Every run id read here comes from composition_iterations, never from
	// composition_calls: the call row deliberately has no run id column.
	Describe("idempotence under (build_id, plan_id)", func() {
		It("re-attaches to the run it already admitted", func() {
			first, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(first.Replayed).To(BeFalse())
			Expect(first.RunID).To(BeNumerically(">", 0))

			second, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(second.RunID).To(Equal(first.RunID))
			Expect(second.Replayed).To(BeTrue())

			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(1))
			Expect(countOf("SELECT count(*) FROM composition_calls")).To(Equal(1))
			Expect(countOf("SELECT count(*) FROM composition_iterations")).To(Equal(1))

			// One payload pipeline for the run, and the iteration row names
			// exactly the run both calls reported.
			Expect(countOf("SELECT count(*) FROM pipelines WHERE pipeline_run_id = $1", first.RunID)).
				To(Equal(1))
			Expect(iterationRunID(buildID, "1/2")).To(Equal(first.RunID))
		})
	})

	// The attempts of an `attempts:` are calls of their own, and one child of
	// the step runs at a time across them: a call that names the calls
	// before it is given no Run while the last Run of one of them has not
	// ended, or beside one that says a lost run of it may be alive.
	Describe("a call after earlier calls of the same step", func() {
		var later composition.Request

		ended := func(runID int, status string, interruption any) {
			GinkgoHelper()
			_, err := dbConn.Exec(`ALTER TABLE pipeline_runs DISABLE TRIGGER run_terminal_result_match`)
			Expect(err).NotTo(HaveOccurred())
			defer func() {
				_, err := dbConn.Exec(`ALTER TABLE pipeline_runs ENABLE TRIGGER run_terminal_result_match`)
				Expect(err).NotTo(HaveOccurred())
			}()
			_, err = dbConn.Exec(`UPDATE pipeline_runs SET status = $2, completed_at = now(), result_manifest = '{}', interruption = $3 WHERE id = $1`,
				runID, status, interruption)
			Expect(err).NotTo(HaveOccurred())
		}

		BeforeEach(func() {
			later = req
			later.PlanID = atc.PlanID("1/3")
			later.After = []atc.PlanID{"1/2", "1/never-called"}
		})

		It("is given no Run while the earlier call's Run has not ended, and names that Run", func() {
			first, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			held, err := service.Admit(ctx, later)
			Expect(err).NotTo(HaveOccurred())
			Expect(held.RunID).To(BeZero())
			Expect(held.Earlier).NotTo(BeNil())
			Expect(held.Earlier.Run.ID).To(Equal(first.RunID))
			Expect(held.Earlier.Status).To(Equal(atc.RunStatusRunning))
			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(1))
			Expect(countOf("SELECT count(*) FROM composition_calls")).To(Equal(1))
		})

		It("is admitted once the earlier call's Run has ended", func() {
			first, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			ended(first.RunID, "aborted", nil)

			admitted, err := service.Admit(ctx, later)
			Expect(err).NotTo(HaveOccurred())
			Expect(admitted.Earlier).To(BeNil())
			Expect(admitted.RunID).NotTo(Equal(first.RunID))
			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(2))
		})

		It("is given no Run beside an earlier one that ended saying a lost run of it may be alive", func() {
			first, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			ended(first.RunID, "aborted", `{"job":"unit","ended_otherwise":true,"lost_run_may_be_alive":true,"not_repeated":"a lost run could not be shown to have ended"}`)

			held, err := service.Admit(ctx, later)
			Expect(err).NotTo(HaveOccurred())
			Expect(held.Earlier).NotTo(BeNil())
			Expect(held.Earlier.Status).To(Equal(atc.RunStatusAborted))
			Expect(held.Earlier.Interruption.MayBeAlive()).To(BeTrue())
			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(1))
		})

		// The step's budget of Runs in place of interrupted ones is one
		// across its attempts, and a web that restarted may not have
		// counted an earlier attempt's: this record is what it goes by.
		It("says how many Runs the earlier calls were given in place of interrupted ones", func() {
			first, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(first.EarlierReadmissions).To(BeZero())
			ended(first.RunID, "errored", nil)
			again := req
			again.Readmission = 1
			second, err := service.Admit(ctx, again)
			Expect(err).NotTo(HaveOccurred())
			ended(second.RunID, "errored", nil)
			again.Readmission = 2
			third, err := service.Admit(ctx, again)
			Expect(err).NotTo(HaveOccurred())
			ended(third.RunID, "errored", nil)

			admitted, err := service.Admit(ctx, later)
			Expect(err).NotTo(HaveOccurred())
			Expect(admitted.RunID).NotTo(BeZero())
			Expect(admitted.EarlierReadmissions).To(Equal(2))

			By("re-attaching says the same")
			replayed, err := service.Admit(ctx, later)
			Expect(err).NotTo(HaveOccurred())
			Expect(replayed.Replayed).To(BeTrue())
			Expect(replayed.EarlierReadmissions).To(Equal(2))
		})

		It("re-attaches to its own Run whatever the earlier ones say", func() {
			_, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			unasked := later
			unasked.After = nil
			admitted, err := service.Admit(ctx, unasked)
			Expect(err).NotTo(HaveOccurred())

			By("the earlier call's Run is still running")
			again, err := service.Admit(ctx, later)
			Expect(err).NotTo(HaveOccurred())
			Expect(again.Earlier).To(BeNil())
			Expect(again.Replayed).To(BeTrue())
			Expect(again.RunID).To(Equal(admitted.RunID))
		})
	})

	// An attempt that a later attempt of the same step has followed is over.
	// A web that restarted runs it again from the top: it re-attaches to
	// what it had, and admits nothing more, because the later attempt's Run
	// may be running.
	Describe("a call that a later call of the same step has followed", func() {
		var earlier, later composition.Request

		BeforeEach(func() {
			earlier = req
			earlier.Before = []atc.PlanID{"1/3", "1/never-called"}
			later = req
			later.PlanID = atc.PlanID("1/3")
		})

		It("is given no Run in place of its interrupted one once the later call has a Run", func() {
			first, err := service.Admit(ctx, earlier)
			Expect(err).NotTo(HaveOccurred())
			second, err := service.Admit(ctx, later)
			Expect(err).NotTo(HaveOccurred())
			Expect(second.RunID).NotTo(Equal(first.RunID))

			again := earlier
			again.Readmission = 1
			refused, err := service.Admit(ctx, again)
			Expect(err).NotTo(HaveOccurred())
			Expect(refused.Superseded).To(BeTrue())
			Expect(refused.RunID).To(BeZero())
			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(2))
			Expect(countOf("SELECT count(*) FROM composition_iterations")).To(Equal(2))
		})

		It("is given no first Run either, when it never had one", func() {
			_, err := service.Admit(ctx, later)
			Expect(err).NotTo(HaveOccurred())

			refused, err := service.Admit(ctx, earlier)
			Expect(err).NotTo(HaveOccurred())
			Expect(refused.Superseded).To(BeTrue())
			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(1))
		})

		It("re-attaches to the Runs it already has", func() {
			first, err := service.Admit(ctx, earlier)
			Expect(err).NotTo(HaveOccurred())
			again := earlier
			again.Readmission = 1
			second, err := service.Admit(ctx, again)
			Expect(err).NotTo(HaveOccurred())
			_, err = service.Admit(ctx, later)
			Expect(err).NotTo(HaveOccurred())

			replayed, err := service.Admit(ctx, earlier)
			Expect(err).NotTo(HaveOccurred())
			Expect(replayed.Superseded).To(BeFalse())
			Expect(replayed.Replayed).To(BeTrue())
			Expect(replayed.RunID).To(Equal(first.RunID))

			replayed, err = service.Admit(ctx, again)
			Expect(err).NotTo(HaveOccurred())
			Expect(replayed.Replayed).To(BeTrue())
			Expect(replayed.RunID).To(Equal(second.RunID))
			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(3))
		})

		// Whatever else the request asks: an attempt that is over is told
		// so, and is not held for an earlier attempt's Run or told its Run
		// is merely absent.
		It("is told so when it asks only for a Run it already has, and when it names earlier calls too", func() {
			_, err := service.Admit(ctx, later)
			Expect(err).NotTo(HaveOccurred())

			only := earlier
			only.ExistingOnly = true
			refused, err := service.Admit(ctx, only)
			Expect(err).NotTo(HaveOccurred())
			Expect(refused.Superseded).To(BeTrue())
			Expect(refused.Absent).To(BeFalse())

			between := earlier
			between.PlanID = atc.PlanID("1/2b")
			between.After = []atc.PlanID{"1/never-called"}
			refused, err = service.Admit(ctx, between)
			Expect(err).NotTo(HaveOccurred())
			Expect(refused.Superseded).To(BeTrue())
			Expect(refused.Earlier).To(BeNil())
			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(1))
		})

		It("is admitted as ever while no later call has a Run", func() {
			admitted, err := service.Admit(ctx, earlier)
			Expect(err).NotTo(HaveOccurred())
			Expect(admitted.Superseded).To(BeFalse())
			Expect(admitted.RunID).NotTo(BeZero())
		})
	})

	// A run admitted in place of an interrupted one is the same call's next
	// iteration: a Run of its own, under a key of its own, and idempotent
	// under (build_id, plan_id, readmission).
	Describe("a readmission", func() {
		It("admits a Run of its own as the call's next iteration, and re-attaches when asked again", func() {
			first, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			again := req
			again.Readmission = 1
			second, err := service.Admit(ctx, again)
			Expect(err).NotTo(HaveOccurred())
			Expect(second.Replayed).To(BeFalse())
			Expect(second.RunID).NotTo(Equal(first.RunID))

			replayed, err := service.Admit(ctx, again)
			Expect(err).NotTo(HaveOccurred())
			Expect(replayed.Replayed).To(BeTrue())
			Expect(replayed.RunID).To(Equal(second.RunID))

			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(2))
			Expect(countOf("SELECT count(*) FROM composition_calls")).To(Equal(1))
			Expect(countOf("SELECT count(*) FROM composition_iterations")).To(Equal(2))
			Expect(iterationRunID(buildID, "1/2")).To(Equal(first.RunID))
			Expect(countOf(`SELECT i.run_id FROM composition_iterations i JOIN composition_calls c ON c.id = i.call_id
				WHERE c.build_id = $1 AND c.plan_id = '1/2' AND i.ordinal = 2`, buildID)).To(Equal(second.RunID))

			By("the first run is still what the call's first iteration re-attaches to")
			back, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(back.Replayed).To(BeTrue())
			Expect(back.RunID).To(Equal(first.RunID))
		})

		It("is refused for a call that never admitted the run before it, and admits nothing", func() {
			again := req
			again.Readmission = 1
			_, err := service.Admit(ctx, again)
			Expect(err).To(MatchError(ContainSubstring("readmission 1 of a call that has no run 1")))

			_, err = service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			skipped := req
			skipped.Readmission = 2
			_, err = service.Admit(ctx, skipped)
			Expect(err).To(MatchError(ContainSubstring("readmission 2 of a call that has no run 2")))
			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(1))
		})

		// A step that would admit nothing more still finds what the call
		// already has, and the asking admits nothing.
		It("is found, and not admitted, by a request for the existing Run only", func() {
			_, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			only := req
			only.Readmission = 1
			only.ExistingOnly = true
			none, err := service.Admit(ctx, only)
			Expect(err).NotTo(HaveOccurred())
			Expect(none).To(Equal(composition.Result{Absent: true}))
			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(1))
			Expect(countOf("SELECT count(*) FROM composition_iterations")).To(Equal(1))

			again := req
			again.Readmission = 1
			second, err := service.Admit(ctx, again)
			Expect(err).NotTo(HaveOccurred())

			found, err := service.Admit(ctx, only)
			Expect(err).NotTo(HaveOccurred())
			Expect(found.Absent).To(BeFalse())
			Expect(found.Replayed).To(BeTrue())
			Expect(found.RunID).To(Equal(second.RunID))
			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(2))
		})

		It("is refused when its digest is not the call's", func() {
			_, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			moved := req
			moved.Readmission = 1
			moved.InputDigest = "sha256:bbb"
			_, err = service.Admit(ctx, moved)
			var conflict composition.DigestConflictError
			Expect(errorsAs(err, &conflict)).To(BeTrue())
			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(1))
		})

		It("has a valid invocation key of its own", func() {
			long := atc.PlanID(strings.Repeat("a", 200))
			seen := map[string]bool{composition.ContractKey(buildID, "1/2"): true, composition.ContractKey(buildID, long): true}
			for _, plan := range []atc.PlanID{"5a", "1/2", long} {
				for readmission := 1; readmission <= 2; readmission++ {
					key := composition.ReadmissionKey(buildID, plan, readmission)
					Expect(atc.ValidRunInvocationToken(key)).To(BeTrue(), key)
					Expect(seen).NotTo(HaveKey(key))
					seen[key] = true
				}
			}
			Expect(composition.ReadmissionKey(7, "5a", 0)).To(Equal(composition.ContractKey(7, "5a")))
			Expect(composition.ReadmissionKey(7, "5a", 1)).To(Equal("build.7.plan.5a.again.1"))
		})
	})

	// A3.
	Describe("a moved sealed-input digest", func() {
		It("is a typed conflict naming both digests, and admits nothing", func() {
			first, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			moved := req
			moved.InputDigest = "sha256:bbb"

			_, err = service.Admit(ctx, moved)

			var conflict composition.DigestConflictError
			Expect(errorsAs(err, &conflict)).To(BeTrue())
			Expect(conflict.Recorded).To(Equal("sha256:aaa"))
			Expect(conflict.Presented).To(Equal("sha256:bbb"))

			// The variant the criterion asks for: an implementation that
			// admitted on a moved digest would have keyed on the digest, and
			// the run count would have moved with it. It did not.
			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(1))
			Expect(countOf("SELECT count(*) FROM composition_calls")).To(Equal(1))
			Expect(countOf("SELECT count(*) FROM composition_iterations")).To(Equal(1))
			Expect(iterationRunID(buildID, "1/2")).To(Equal(first.RunID))

			// The recorded digest is not overwritten by the presented one.
			Expect(callDigest(buildID, "1/2")).To(Equal("sha256:aaa"))
		})
	})

	// A4.
	Describe("distinctness", func() {
		It("treats a new build_id as a new invocation", func() {
			first, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(first.Replayed).To(BeFalse())

			rerun := req
			rerun.BuildID = otherBuildID

			second, err := service.Admit(ctx, rerun)
			Expect(err).NotTo(HaveOccurred())
			Expect(second.Replayed).To(BeFalse())
			Expect(second.RunID).NotTo(Equal(first.RunID))

			Expect(countOf("SELECT count(*) FROM composition_calls")).To(Equal(2))
			Expect(countOf("SELECT count(*) FROM composition_iterations")).To(Equal(2))
			Expect(iterationRunID(buildID, "1/2")).To(Equal(first.RunID))
			Expect(iterationRunID(otherBuildID, "1/2")).To(Equal(second.RunID))

			// The earlier run is untouched and still reachable.
			Expect(countOf("SELECT count(*) FROM pipeline_runs WHERE id = $1", first.RunID)).
				To(Equal(1))
		})

		It("treats a second plan id in the same build as a new invocation", func() {
			first, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(first.Replayed).To(BeFalse())

			sibling := req
			sibling.PlanID = atc.PlanID("1/3")

			second, err := service.Admit(ctx, sibling)
			Expect(err).NotTo(HaveOccurred())
			Expect(second.Replayed).To(BeFalse())
			Expect(second.RunID).NotTo(Equal(first.RunID))

			Expect(countOf("SELECT count(*) FROM composition_calls")).To(Equal(2))
			Expect(countOf("SELECT count(*) FROM composition_iterations")).To(Equal(2))
			Expect(iterationRunID(buildID, "1/2")).To(Equal(first.RunID))
			Expect(iterationRunID(buildID, "1/3")).To(Equal(second.RunID))
			Expect(countOf("SELECT count(*) FROM pipeline_runs WHERE id = $1", first.RunID)).
				To(Equal(1))
		})
	})

	// The number is what a person is shown -- fly and the web address a run by
	// it, never by its id -- so the caller reports it, and it has to survive
	// the replay path as well as the admitting one. The two paths get it from
	// different places: the first off the run the port hands the before-commit
	// hook, the second by asking the port to read the run back. Neither of
	// them selects from pipeline_runs here, which is the point.
	Describe("the run's number", func() {
		It("reports the admitted run's own number", func() {
			result, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Replayed).To(BeFalse())

			// Against the core table, not against a constant: a service that
			// reported a plausible number belonging to some other run would
			// satisfy "equals 1" on a database with one run in it.
			Expect(result.Number).To(Equal(runNumber(result.RunID)))
			Expect(result.Number).To(Equal(1))
		})

		It("reports the same number when it re-attaches", func() {
			first, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			second, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(second.Replayed).To(BeTrue())
			Expect(second.RunID).To(Equal(first.RunID))
			Expect(second.Number).To(Equal(first.Number))
			Expect(second.Number).To(Equal(runNumber(second.RunID)))
		})

		// Two calls, two runs of one template, so the numbers differ -- and
		// each call's replay reports its own. This is what makes the spec
		// above falsifiable: a replay that looked up the wrong run, or read
		// the template's latest number instead of the run's, agrees with a
		// database holding a single run and disagrees here.
		It("reports each call's own number, not the template's latest", func() {
			first, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			sibling := req
			sibling.BuildID = otherBuildID

			second, err := service.Admit(ctx, sibling)
			Expect(err).NotTo(HaveOccurred())
			Expect(second.Number).NotTo(Equal(first.Number))

			firstReplayed, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(firstReplayed.Replayed).To(BeTrue())
			Expect(firstReplayed.Number).To(Equal(first.Number))

			secondReplayed, err := service.Admit(ctx, sibling)
			Expect(err).NotTo(HaveOccurred())
			Expect(secondReplayed.Replayed).To(BeTrue())
			Expect(secondReplayed.Number).To(Equal(second.Number))
		})
	})

	// Exactly one dedup path exists. The
	// server-scoped key record decides; the call and iteration rows are a join
	// that follows it and can neither admit nor suppress a Run.
	Describe("the call record is a join, not a dedup path", func() {
		It("replays through the key when the call record is gone", func() {
			first, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			_, err = dbConn.Exec(`DELETE FROM composition_calls`)
			Expect(err).NotTo(HaveOccurred())

			again, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(again.Replayed).To(BeTrue())
			Expect(again.RunID).To(Equal(first.RunID))
			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(1))
			Expect(iterationRunID(buildID, "1/2")).To(Equal(first.RunID))
		})

		It("admits through the key even when a stale call record names another run", func() {
			first, err := service.Admit(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			// A call record the key has never seen, pointing at the first run.
			_, err = dbConn.Exec(`WITH c AS (INSERT INTO composition_calls (build_id, plan_id, input_digest)
				VALUES ($1, '9/9', 'sha256:aaa') RETURNING id)
				INSERT INTO composition_iterations (call_id, ordinal, run_id) SELECT id, 1, $2 FROM c`, buildID, first.RunID)
			Expect(err).NotTo(HaveOccurred())

			stale := req
			stale.PlanID = atc.PlanID("9/9")
			second, err := service.Admit(ctx, stale)
			Expect(err).NotTo(HaveOccurred())
			Expect(second.Replayed).To(BeFalse())
			Expect(second.RunID).NotTo(Equal(first.RunID))
			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(2))
			Expect(iterationRunID(buildID, "9/9")).To(Equal(second.RunID))
		})
	})

	// The inputs go to the port as they are. The template declares none, so
	// the port refuses any; a service that dropped them would admit instead.
	Describe("bound inputs", func() {
		It("forwards them to the port, which refuses inputs the template does not declare", func() {
			bound := req
			bound.Inputs = map[string]atc.RunInputSource{"composition": {RunID: 1, Result: "composition"}}

			_, err := service.Admit(ctx, bound)
			Expect(err).To(BeIdenticalTo(atc.ErrInvalidRunInputs))
			Expect(runs.IsRefusal(err)).To(BeTrue())

			Expect(countOf("SELECT count(*) FROM pipeline_runs")).To(Equal(0))
			Expect(countOf("SELECT count(*) FROM composition_calls")).To(Equal(0))
		})
	})

	Describe("the contract key it supplies to the port", func() {
		It("is derived from the call identity alone, with no round trip", func() {
			Expect(composition.ContractKey(buildID, atc.PlanID("1/2"))).
				To(Equal(composition.ContractKey(buildID, atc.PlanID("1/2"))))
			Expect(composition.ContractKey(buildID, atc.PlanID("1/2"))).
				NotTo(Equal(composition.ContractKey(buildID, atc.PlanID("1/3"))))
			Expect(composition.ContractKey(buildID, atc.PlanID("1/2"))).
				NotTo(Equal(composition.ContractKey(otherBuildID, atc.PlanID("1/2"))))
			Expect(composition.ContractKey(buildID, atc.PlanID("1/2"))).NotTo(BeEmpty())
		})

		// The build-side value must be a valid versioned invocation key, so
		// that moving run_pipeline onto versioned admission changes nothing a
		// caller supplies.
		It("is always a valid versioned invocation key, one per call identity", func() {
			long := atc.PlanID(strings.Repeat("a", 200))
			plans := []atc.PlanID{"5a", "5a/image-get", "5a/sidecar/db", "1/2", "has space", long, long + "b"}
			seen := map[string]atc.PlanID{}
			for _, build := range []int{buildID, otherBuildID, 2147483647} {
				for _, plan := range plans {
					key := composition.ContractKey(build, plan)
					Expect(atc.ValidRunInvocationToken(key)).To(BeTrue(), key)
					Expect(seen).NotTo(HaveKey(key))
					seen[key] = plan
				}
			}
			Expect(composition.ContractKey(7, "5a")).To(Equal("build.7.plan.5a"))
		})
	})
})
