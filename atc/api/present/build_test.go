package present_test

import (
	"encoding/json"
	"fmt"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/api/accessor"
	"github.com/concourse/concourse/atc/api/present"
	"github.com/concourse/concourse/atc/db"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Build", func() {
	var (
		team    db.Team
		dbBuild db.BuildForAPI
	)

	Describe("Comments", func() {
		var comment string = "🎉 Comments Work! 🥳"

		BeforeEach(func() {
			var err error
			team, err = teamFactory.CreateTeam(atc.Team{
				Name: "some-team",
				Auth: atc.TeamAuth{accessor.ViewerRole: {"users": {"test:some-user"}}},
			})
			Expect(err).NotTo(HaveOccurred())

			build, err := team.CreateOneOffBuild()
			Expect(err).NotTo(HaveOccurred())
			Expect(build.SetComment(comment)).To(Succeed())

			var found bool
			dbBuild, found, err = buildFactory.BuildForAPI(build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(dbBuild.Comment()).To(Equal(comment))
		})

		checkComment := func(expect bool, job db.Job, access accessor.Access) {
			GinkgoHelper()

			build := present.Build(dbBuild, job, access)

			if expect {
				Expect(build.Comment).To(Equal(comment))
			} else {
				Expect(build.Comment).To(BeEmpty())
			}
		}

		// jobWithVisibility saves a pipeline whose only job carries the given
		// public flag and hands back the job row as PostgreSQL stored it.
		jobWithVisibility := func(public bool) db.Job {
			GinkgoHelper()

			pipeline, _, err := team.SavePipeline(
				atc.PipelineRef{Name: fmt.Sprintf("public-%v-pipeline", public)},
				atc.Config{Jobs: atc.JobConfigs{{Name: "some-job", Public: public}}},
				db.ConfigVersion(0),
				false,
			)
			Expect(err).NotTo(HaveOccurred())

			job, found, err := pipeline.Job("some-job")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(job.Public()).To(Equal(public))
			return job
		}

		// accessFor builds the accessor a request would really carry: the team
		// grants its viewer role to test:some-user and to nobody else.
		accessFor := func(authorized bool) accessor.Access {
			userID := "some-other-user"
			if authorized {
				userID = "some-user"
			}

			return accessor.NewAccessor(
				accessor.Verification{
					HasToken:     true,
					IsTokenValid: true,
					RawClaims: map[string]any{
						"federated_claims": map[string]any{
							"connector_id": "test",
							"user_id":      userID,
						},
					},
				},
				accessor.ViewerRole,
				"sub",
				[]string{"system"},
				[]db.Team{team},
				nil,
			)
		}

		It("should not be set if neither job nor accessor is passed in", func() {
			checkComment(false, nil, nil)
		})

		for _, v := range []bool{false, true} {
			It(fmt.Sprintf("should be set if job is public (%v)", v), func() {
				checkComment(v, jobWithVisibility(v), nil)
			})

			It(fmt.Sprintf("should be set if accessor allows it (%v)", v), func() {
				access := accessFor(v)
				Expect(access.IsAuthorized(dbBuild.TeamName())).To(Equal(v))

				checkComment(v, nil, access)
			})
		}
	})

	// A build lost with its node says so in its JSON, and the rerun made for
	// it says it was made automatically (ADR-0016).
	Describe("an interruption", func() {
		var original, rerun db.BuildForAPI

		BeforeEach(func() {
			team, err := teamFactory.CreateTeam(atc.Team{Name: "some-team"})
			Expect(err).NotTo(HaveOccurred())
			pipeline, _, err := team.SavePipeline(
				atc.PipelineRef{Name: "some-pipeline"},
				atc.Config{Jobs: atc.JobConfigs{{Name: "some-job"}}},
				db.ConfigVersion(0),
				false,
			)
			Expect(err).NotTo(HaveOccurred())
			job, found, err := pipeline.Job("some-job")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())

			build, err := job.CreateBuild("some-user")
			Expect(err).NotTo(HaveOccurred())
			started, err := build.Start(atc.Plan{ID: "the-plan"})
			Expect(err).NotTo(HaveOccurred())
			Expect(started).To(BeTrue())
			Expect(build.Reload()).To(BeTrue())

			outcome, err := build.FinishInterrupted(db.InterruptedBuild{Interruption: atc.BuildInterruption{
				Reason: "preempted", Pod: "task-abc", Node: "spot-1", CommandStarted: true,
			}})
			Expect(err).NotTo(HaveOccurred())
			Expect(outcome.Build).NotTo(BeNil())

			original, found, err = buildFactory.BuildForAPI(build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			rerun, found, err = buildFactory.BuildForAPI(outcome.Build.ID())
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
		})

		It("is on the build it ended, and its rerun is marked automatic", func() {
			presented, err := json.Marshal(present.Build(original, nil, nil))
			Expect(err).NotTo(HaveOccurred())
			Expect(presented).To(MatchJSON(fmt.Sprintf(`{
				"id": %d, "team_name": "some-team", "name": "1", "status": "errored",
				"api_url": "/api/v1/builds/%d",
				"job_name": "some-job", "pipeline_id": %d, "pipeline_name": "some-pipeline",
				"start_time": %d, "end_time": %d,
				"created_by": "some-user",
				"interruption": {"reason": "preempted", "pod": "task-abc", "node": "spot-1", "command_started": true, "lost_run_may_be_alive": false}
			}`, original.ID(), original.ID(), original.PipelineID(), original.StartTime().Unix(), original.EndTime().Unix())))

			presented, err = json.Marshal(present.Build(rerun, nil, nil))
			Expect(err).NotTo(HaveOccurred())
			Expect(presented).To(MatchJSON(fmt.Sprintf(`{
				"id": %d, "team_name": "some-team", "name": "1.1", "status": "pending",
				"api_url": "/api/v1/builds/%d",
				"job_name": "some-job", "pipeline_id": %d, "pipeline_name": "some-pipeline",
				"rerun_number": 1, "rerun_of": {"id": %d, "name": "1"},
				"automatic_rerun": true
			}`, rerun.ID(), rerun.ID(), rerun.PipelineID(), original.ID())))
		})

		It("is absent from the JSON of a build that was not interrupted", func() {
			presented, err := json.Marshal(present.Build(rerun, nil, nil))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(presented)).NotTo(ContainSubstring("interruption"))
		})
	})
})
