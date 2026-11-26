package db_test

import (
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/db/dbtest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("TaskCacheLifecycle", func() {
	var taskCacheLifecycle db.TaskCacheLifecycle

	BeforeEach(func() {
		taskCacheLifecycle = db.NewTaskCacheLifecycle(dbConn)
	})

	It("cleans up task caches belonging to an archived pipeline", func() {
		archivedScenario := dbtest.Setup(
			builder.WithPipeline(atc.Config{
				Jobs: []atc.JobConfig{
					{Name: "some-job"},
				},
			}),
		)
		otherScenario := dbtest.Setup(
			builder.WithPipeline(atc.Config{
				Jobs: []atc.JobConfig{
					{Name: "some-other-job"},
				},
			}),
		)
		taskCache, err := taskCacheFactory.FindOrCreate(atc.TaskCacheIdentity{JobID: archivedScenario.Job("some-job").ID()}, "some-step", "some-path")
		Expect(err).ToNot(HaveOccurred())

		_, err = taskCacheFactory.FindOrCreate(atc.TaskCacheIdentity{JobID: otherScenario.Job("some-other-job").ID()}, "some-step", "some-path")
		Expect(err).ToNot(HaveOccurred())

		err = archivedScenario.Pipeline.Archive()
		Expect(err).ToNot(HaveOccurred())

		deletedCacheIDs, err := taskCacheLifecycle.CleanUpInvalidTaskCaches()
		Expect(err).ToNot(HaveOccurred())
		Expect(deletedCacheIDs).To(ConsistOf(taskCache.ID()))
	})

	// A task cache's node directory is keyed on its row (jetbridge
	// stableCacheKey): deleting a paused job's row would empty its cache on
	// unpause and orphan the old directory on every node. Pausing is not
	// clearing, so a paused pipeline or job keeps its rows, with or without
	// a next build.
	It("keeps the task caches of a paused pipeline", func() {
		pausedScenario := dbtest.Setup(
			builder.WithPipeline(atc.Config{
				Jobs: []atc.JobConfig{
					{Name: "some-job"},
				},
			}),
		)
		_, err := taskCacheFactory.FindOrCreate(atc.TaskCacheIdentity{JobID: pausedScenario.Job("some-job").ID()}, "some-step", "some-path")
		Expect(err).ToNot(HaveOccurred())

		Expect(pausedScenario.Pipeline.Pause("tester")).To(Succeed())

		deletedCacheIDs, err := taskCacheLifecycle.CleanUpInvalidTaskCaches()
		Expect(err).ToNot(HaveOccurred())
		Expect(deletedCacheIDs).To(BeEmpty())
	})

	It("keeps the task caches of a paused job", func() {
		pausedScenario := dbtest.Setup(
			builder.WithPipeline(atc.Config{
				Jobs: []atc.JobConfig{
					{Name: "some-job"},
				},
			}),
		)
		_, err := taskCacheFactory.FindOrCreate(atc.TaskCacheIdentity{JobID: pausedScenario.Job("some-job").ID()}, "some-step", "some-path")
		Expect(err).ToNot(HaveOccurred())

		Expect(pausedScenario.Job("some-job").Pause("tester")).To(Succeed())

		deletedCacheIDs, err := taskCacheLifecycle.CleanUpInvalidTaskCaches()
		Expect(err).ToNot(HaveOccurred())
		Expect(deletedCacheIDs).To(BeEmpty())
	})
})
