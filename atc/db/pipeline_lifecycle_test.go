package db_test

import (
	"context"
	"fmt"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/db/dbtest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("PipelineLifecycle", func() {
	var (
		pl  db.PipelineLifecycle
		err error
	)

	BeforeEach(func() {
		pl = db.NewPipelineLifecycle(dbConn, lockFactory)
	})

	Describe("ArchiveAbandonedPipelines", func() {
		JustBeforeEach(func() {
			err = pl.ArchiveAbandonedPipelines()
			Expect(err).NotTo(HaveOccurred())
		})

		Context("child pipeline is set by a job in a pipeline", func() {
			var (
				childPipeline db.Pipeline
				setChildBuild db.Build
			)

			BeforeEach(func() {
				setChildBuild, _ = defaultJob.CreateBuild(defaultBuildCreatedBy)
				childPipeline, _, _ = setChildBuild.SavePipeline(atc.PipelineRef{Name: "child-pipeline"}, defaultTeam.ID(), defaultPipelineConfig, db.ConfigVersion(0), false)
				setChildBuild.Finish(db.BuildStatusSucceeded)
			})

			Context("parent and child pipelines happily exist", func() {
				It("neither pipeline should be archived", func() {
					childPipeline.Reload()
					defaultPipeline.Reload()
					Expect(childPipeline.Archived()).To(BeFalse())
					Expect(defaultPipeline.Archived()).To(BeFalse())
				})
			})

			Context("parent pipeline is destroyed", func() {
				BeforeEach(func() {
					err := defaultPipeline.Destroy()
					Expect(err).ToNot(HaveOccurred())
				})

				It("should archive all child pipelines", func() {
					childPipeline.Reload()
					Expect(childPipeline.Archived()).To(BeTrue())
				})
			})

			Context("needs to be archived but is already archived", func() {
				var lastUpdated time.Time

				BeforeEach(func() {
					err := childPipeline.Archive()
					Expect(err).ToNot(HaveOccurred())

					reloaded, err := childPipeline.Reload()
					Expect(err).ToNot(HaveOccurred())
					Expect(reloaded).To(BeTrue())

					lastUpdated = childPipeline.LastUpdated()

					err = defaultPipeline.Destroy()
					Expect(err).ToNot(HaveOccurred())
				})

				It("should not rearchive pipeline if it is already archived", func() {
					reloaded, err := childPipeline.Reload()
					Expect(err).ToNot(HaveOccurred())
					Expect(reloaded).To(BeTrue())

					Expect(childPipeline.Archived()).To(BeTrue())
					Expect(childPipeline.LastUpdated()).To(Equal(lastUpdated))
				})
			})

			Context("parent pipeline is archived", func() {
				BeforeEach(func() {
					err := defaultPipeline.Archive()
					Expect(err).ToNot(HaveOccurred())
				})

				It("should archive all child pipelines", func() {
					childPipeline.Reload()
					Expect(childPipeline.Archived()).To(BeTrue())
				})
			})

			Context("job is removed from the parent pipeline", func() {
				BeforeEach(func() {
					defaultPipelineConfig.Jobs = atc.JobConfigs{
						{
							Name: "a-different-job",
						},
					}
					defaultTeam.SavePipeline(defaultPipelineRef, defaultPipelineConfig, defaultPipeline.ConfigVersion(), false)
				})

				It("archives all child pipelines set by the deleted job", func() {
					childPipeline.Reload()
					Expect(childPipeline.Archived()).To(BeTrue())
				})
			})

			Context("when build that set child pipeline is later than latest completed build", func() {
				BeforeEach(func() {
					err := childPipeline.SetParentIDs(defaultJob.ID(), setChildBuild.ID()+1)
					Expect(err).ToNot(HaveOccurred())
				})

				It("should not archive child pipeline", func() {
					childPipeline.Reload()
					Expect(childPipeline.Archived()).To(BeFalse())
				})
			})

			Context("when build that set child pipeline is not most recent", func() {
				BeforeEach(func() {
					setChildBuild, _ = defaultJob.CreateBuild(defaultBuildCreatedBy)
					setChildBuild.Finish(db.BuildStatusSucceeded)
				})

				It("should archive child pipeline", func() {
					childPipeline.Reload()
					Expect(childPipeline.Archived()).To(BeTrue())
				})
			})

			Context("when build that set child pipeline is not most recent but was not successful", func() {
				BeforeEach(func() {
					setChildBuild, _ = defaultJob.CreateBuild(defaultBuildCreatedBy)
					setChildBuild.Finish(db.BuildStatusFailed)
				})

				It("should not archive child pipeline", func() {
					childPipeline.Reload()
					Expect(childPipeline.Archived()).To(BeFalse())
				})
			})
		})

		Context("the child pipeline set by a job is a template", func() {
			var childTemplate db.Pipeline

			BeforeEach(func() {
				setTemplateBuild, _ := defaultJob.CreateBuild(defaultBuildCreatedBy)

				var saveErr error
				childTemplate, _, saveErr = setTemplateBuild.SavePipeline(
					atc.PipelineRef{Name: "child-template"},
					defaultTeam.ID(),
					atc.Config{Template: true, Jobs: atc.JobConfigs{{Name: "entry"}}},
					db.ConfigVersion(0),
					false,
				)
				Expect(saveErr).ToNot(HaveOccurred())
				setTemplateBuild.Finish(db.BuildStatusSucceeded)

				Expect(defaultPipeline.Destroy()).To(Succeed())
			})

			It("leaves the template alone so its body survives the parent job", func() {
				// This fails if the automatic archiver erases a template's jobs
				// and resources, which is unrecoverable and takes every future
				// run of that template with it.
				Expect(childTemplate.Reload()).To(BeTrue())
				Expect(childTemplate.Archived()).To(BeFalse())

				config, configErr := childTemplate.Config()
				Expect(configErr).ToNot(HaveOccurred())
				Expect(config.Template).To(BeTrue())
				Expect(config.Jobs).To(HaveLen(1))
			})
		})

		Context("a successful build no longer sets the template its job set", func() {
			var childTemplate db.Pipeline

			BeforeEach(func() {
				setTemplateBuild, _ := defaultJob.CreateBuild(defaultBuildCreatedBy)

				var saveErr error
				childTemplate, _, saveErr = setTemplateBuild.SavePipeline(
					atc.PipelineRef{Name: "child-template"},
					defaultTeam.ID(),
					atc.Config{Template: true, Jobs: atc.JobConfigs{{Name: "entry"}}},
					db.ConfigVersion(0),
					false,
				)
				Expect(saveErr).ToNot(HaveOccurred())
				Expect(setTemplateBuild.Finish(db.BuildStatusSucceeded)).To(Succeed())

				laterBuild, _ := defaultJob.CreateBuild(defaultBuildCreatedBy)
				Expect(laterBuild.Finish(db.BuildStatusSucceeded)).To(Succeed())
			})

			It("leaves the template and its jobs alone", func() {
				Expect(childTemplate.Reload()).To(BeTrue())
				Expect(childTemplate.Archived()).To(BeFalse())

				config, configErr := childTemplate.Config()
				Expect(configErr).ToNot(HaveOccurred())
				Expect(config.Jobs).To(HaveLen(1))
			})
		})

		Context("builds of the setting job that finish around one another", func() {
			var child db.Pipeline

			create := func() db.Build {
				build, err := defaultJob.CreateBuild(defaultBuildCreatedBy)
				Expect(err).ToNot(HaveOccurred())
				return build
			}
			finish := func(build db.Build, status db.BuildStatus) {
				Expect(build.Finish(status)).To(Succeed())
			}
			rerun := func(build db.Build) db.Build {
				found, err := build.Reload()
				Expect(err).ToNot(HaveOccurred())
				Expect(found).To(BeTrue())
				again, err := defaultJob.RerunBuild(build, defaultBuildCreatedBy)
				Expect(err).ToNot(HaveOccurred())
				return again
			}
			set := func(build db.Build) {
				ref := atc.PipelineRef{Name: "child-pipeline"}
				from := db.ConfigVersion(0)
				existing, found, err := defaultTeam.Pipeline(ref)
				Expect(err).ToNot(HaveOccurred())
				if found {
					from = existing.ConfigVersion()
				}
				child, _, err = build.SavePipeline(ref, defaultTeam.ID(), defaultPipelineConfig, from, false)
				Expect(err).ToNot(HaveOccurred())
			}
			archived := func() bool {
				Expect(pl.ArchiveAbandonedPipelines()).To(Succeed())
				found, err := child.Reload()
				Expect(err).ToNot(HaveOccurred())
				Expect(found).To(BeTrue())
				return child.Archived()
			}

			It("archives a child dropped by a success that a failure follows before the collector runs", func() {
				setter := create()
				set(setter)
				finish(setter, db.BuildStatusSucceeded)
				finish(create(), db.BuildStatusSucceeded)
				finish(create(), db.BuildStatusFailed)

				Expect(archived()).To(BeTrue())
			})

			It("archives on a successful rerun, newer than the setter, of a build that did not set it", func() {
				older := create()
				finish(older, db.BuildStatusSucceeded)
				setter := create()
				set(setter)
				finish(setter, db.BuildStatusSucceeded)
				finish(rerun(older), db.BuildStatusSucceeded)

				Expect(archived()).To(BeTrue())
			})

			It("keeps the child through a failed rerun", func() {
				setter := create()
				set(setter)
				finish(setter, db.BuildStatusSucceeded)
				finish(rerun(setter), db.BuildStatusFailed)

				Expect(archived()).To(BeFalse())
			})

			It("keeps the child when a successful rerun sets it again", func() {
				setter := create()
				set(setter)
				finish(setter, db.BuildStatusSucceeded)
				again := rerun(setter)
				set(again)
				finish(again, db.BuildStatusSucceeded)

				Expect(archived()).To(BeFalse())
			})

			It("keeps the child when an older build succeeds after a newer one set it", func() {
				older, newer := create(), create()
				set(newer)
				finish(newer, db.BuildStatusSucceeded)
				finish(older, db.BuildStatusSucceeded)

				Expect(archived()).To(BeFalse())
			})

			It("keeps the child while a newer build is still running", func() {
				setter := create()
				set(setter)
				finish(setter, db.BuildStatusSucceeded)
				create()

				Expect(archived()).To(BeFalse())
			})

			It("archives a child that an older build sets after a newer one succeeded without it", func() {
				older, newer := create(), create()
				finish(newer, db.BuildStatusSucceeded)
				set(older)
				finish(older, db.BuildStatusSucceeded)

				Expect(archived()).To(BeTrue())
			})
		})

		Context("child pipelines set further pipelines", func() {
			var chain []db.Pipeline

			BeforeEach(func() {
				build, _ := defaultJob.CreateBuild(defaultBuildCreatedBy)
				child, _, _ := build.SavePipeline(atc.PipelineRef{Name: "child"}, defaultTeam.ID(), defaultPipelineConfig, db.ConfigVersion(0), false)
				Expect(build.Finish(db.BuildStatusSucceeded)).To(Succeed())

				job, _, _ := child.Job("some-job")
				childBuild, _ := job.CreateBuild(defaultBuildCreatedBy)
				grandchild, _, _ := childBuild.SavePipeline(atc.PipelineRef{Name: "grandchild"}, defaultTeam.ID(), defaultPipelineConfig, db.ConfigVersion(0), false)
				Expect(childBuild.Finish(db.BuildStatusSucceeded)).To(Succeed())
				chain = []db.Pipeline{child, grandchild}

				laterBuild, _ := defaultJob.CreateBuild(defaultBuildCreatedBy)
				Expect(laterBuild.Finish(db.BuildStatusSucceeded)).To(Succeed())
			})

			It("archives one more level on each pass", func() {
				Expect(chain[0].Reload()).To(BeTrue())
				Expect(chain[1].Reload()).To(BeTrue())
				Expect(chain[0].Archived()).To(BeTrue())
				Expect(chain[1].Archived()).To(BeFalse())

				Expect(pl.ArchiveAbandonedPipelines()).To(Succeed())

				Expect(chain[1].Reload()).To(BeTrue())
				Expect(chain[1].Archived()).To(BeTrue())
			})
		})

		Context("the pipeline is the payload of a numbered run", func() {
			var payload db.Pipeline

			BeforeEach(func() {
				template, _, saveErr := defaultTeam.SavePipeline(
					atc.PipelineRef{Name: "archiver-template"},
					atc.Config{Template: true, Jobs: atc.JobConfigs{{Name: "entry"}}},
					0,
					false,
				)
				Expect(saveErr).ToNot(HaveOccurred())

				factory := db.NewPipelineRunFactory(dbConn, lockFactory)
				creation, runErr := dbtest.CreateRun(dbConn, factory, context.Background(), template, db.RunParams{}, defaultBuildCreatedBy)
				Expect(runErr).ToNot(HaveOccurred())

				var found bool
				var lookupErr error
				payload, found, lookupErr = factory.InstancePipeline(creation.Run)
				Expect(lookupErr).ToNot(HaveOccurred())
				Expect(found).To(BeTrue())
			})

			It("is never archived by the abandoned-pipeline collector", func() {
				// This fails if a live run's materialized body is erased out from
				// under its running builds. Regression pin: payloads are created
				// with a NULL parent_job_id, so this also holds today -- it pins
				// the exclusion locally rather than by an invariant set in
				// another file.
				Expect(payload.Reload()).To(BeTrue())
				Expect(payload.Archived()).To(BeFalse())
			})
		})

		Context("pipeline does not have a parent job and build ID", func() {
			It("Should not archive the pipeline", func() {
				defaultPipeline.Reload()
				Expect(defaultPipeline.Archived()).To(BeFalse())
			})
		})
	})

	Describe("RemoveBuildEventsForDeletedPipelines", func() {
		var (
			pipeline1 db.Pipeline
			pipeline2 db.Pipeline
		)

		BeforeEach(func() {
			pipeline1, _, err = defaultTeam.SavePipeline(atc.PipelineRef{Name: "pipeline1"}, defaultPipelineConfig, 0, false)
			Expect(err).ToNot(HaveOccurred())
			pipeline2, _, err = defaultTeam.SavePipeline(atc.PipelineRef{Name: "pipeline2"}, defaultPipelineConfig, 0, false)
			Expect(err).ToNot(HaveOccurred())
		})

		pipelineBuildEventsExists := func(id int) bool {
			GinkgoHelper()
			var exists bool
			err = dbConn.QueryRow(fmt.Sprintf("SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = 'pipeline_build_events_%d')", id)).Scan(&exists)
			Expect(err).ToNot(HaveOccurred())

			return exists
		}

		It("drops the pipeline_build_events_x table for each deleted pipeline", func() {
			destroy(pipeline1)
			destroy(pipeline2)

			err := pl.RemoveBuildEventsForDeletedPipelines()
			Expect(err).ToNot(HaveOccurred())

			Expect(pipelineBuildEventsExists(pipeline1.ID())).To(BeFalse())
			Expect(pipelineBuildEventsExists(pipeline2.ID())).To(BeFalse())
		})

		It("clears the deleted_pipelines table", func() {
			destroy(pipeline1)
			err := pl.RemoveBuildEventsForDeletedPipelines()
			Expect(err).ToNot(HaveOccurred())

			var count int
			err = dbConn.QueryRow("SELECT COUNT(*) FROM deleted_pipelines").Scan(&count)
			Expect(err).ToNot(HaveOccurred())
			Expect(count).To(Equal(0))
		})

		It("is resilient to pipeline_build_events_x tables not existing", func() {
			destroy(pipeline1)
			_, err := dbConn.Exec(fmt.Sprintf("DROP TABLE pipeline_build_events_%d", pipeline1.ID()))
			Expect(err).ToNot(HaveOccurred())

			err = pl.RemoveBuildEventsForDeletedPipelines()
			Expect(err).ToNot(HaveOccurred())
		})
	})
})
