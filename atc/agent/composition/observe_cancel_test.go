package composition_test

import (
	"context"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/agent/composition"
	"github.com/concourse/concourse/atc/runs"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Observe and Cancel are the port's, passed through: the port authorizes and
// runs its own transaction, and the service adds nothing to either.
var _ = Describe("observing and cancelling a child run", func() {
	var (
		ctx   context.Context
		child composition.Result
	)

	BeforeEach(func() {
		ctx = context.Background()

		var err error
		child, err = service.Admit(ctx, composition.Request{
			BuildID:     buildID,
			PlanID:      atc.PlanID("4/1"),
			Template:    templateRef,
			Principal:   principal,
			InputDigest: "sha256:aaa",
		})
		Expect(err).NotTo(HaveOccurred())
	})

	It("observes the run the call admitted", func() {
		observed, err := service.Observe(ctx, child.RunID, principal)
		Expect(err).NotTo(HaveOccurred())
		Expect(observed.Run.ID).To(Equal(child.RunID))
		Expect(observed.Run.Number).To(Equal(child.Number))
		Expect(observed.Status).To(Equal(atc.RunStatusRunning))
		Expect(observed.CancellationRequested).To(BeFalse())
	})

	It("cancels it, and a second cancel is not an error", func() {
		Expect(service.Cancel(ctx, child.RunID, principal, "parent aborted")).To(Succeed())
		Expect(service.Cancel(ctx, child.RunID, principal, "again")).To(Succeed())

		observed, err := service.Observe(ctx, child.RunID, principal)
		Expect(err).NotTo(HaveOccurred())
		Expect(observed.CancellationRequested).To(BeTrue())

		var by, reason string
		Expect(dbConn.QueryRow(`SELECT cancel_requested_by, cancel_reason FROM pipeline_runs WHERE id = $1`, child.RunID).
			Scan(&by, &reason)).To(Succeed())
		Expect(by).To(Equal("local:composer"))
		Expect(reason).To(Equal("parent aborted"))
	})

	// What a build's calls have, read from the calls this package recorded:
	// the engine asks it as a build finishes, whatever its plan reached
	// this time.
	It("reads the last run of every call of a build, and of no other build", func() {
		again, err := service.Admit(ctx, composition.Request{
			BuildID: buildID, PlanID: atc.PlanID("4/1"), Template: templateRef, Principal: principal,
			InputDigest: "sha256:aaa", Readmission: 1,
		})
		Expect(err).NotTo(HaveOccurred())
		other, err := service.Admit(ctx, composition.Request{
			BuildID: buildID, PlanID: atc.PlanID("4/2"), Template: templateRef, Principal: principal, InputDigest: "sha256:bbb",
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = service.Admit(ctx, composition.Request{
			BuildID: otherBuildID, PlanID: atc.PlanID("4/1"), Template: templateRef, Principal: principal, InputDigest: "sha256:ccc",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(service.Cancel(ctx, other.RunID, principal, "its wait was cut short")).To(Succeed())

		statuses, err := service.RunsOfBuild(ctx, buildID, principal)
		Expect(err).NotTo(HaveOccurred())
		Expect(statuses).To(HaveLen(2))
		Expect(statuses[0].Run.ID).To(Equal(again.RunID))
		Expect(statuses[0].CancellationRequested).To(BeFalse())
		Expect(statuses[1].Run.ID).To(Equal(other.RunID))
		Expect(statuses[1].CancellationRequested).To(BeTrue())
		Expect(statuses[1].Status).To(Equal(atc.RunStatusRunning))
	})

	It("reads nothing for a build that made no call", func() {
		build, err := defaultTeam.CreateOneOffBuild()
		Expect(err).NotTo(HaveOccurred())
		Expect(service.RunsOfBuild(ctx, build.ID(), principal)).To(BeEmpty())
	})

	It("passes the port's refusals through unchanged", func() {
		stranger := runs.Principal{Claims: map[string]any{
			"sub":              "local:stranger",
			"name":             "stranger",
			"federated_claims": map[string]any{"connector_id": "local", "user_id": "stranger-id"},
		}}

		_, err := service.Observe(ctx, child.RunID, stranger)
		Expect(err).To(BeIdenticalTo(runs.ErrUnauthorized))
		Expect(service.Cancel(ctx, child.RunID, stranger, "")).To(BeIdenticalTo(runs.ErrUnauthorized))
	})
})
