package jetbridge_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/db/dbtest"
	"github.com/concourse/concourse/atc/gc"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/atc/worker/jetbridge"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// fly clear-task-cache deletes a job's task_caches rows and nothing else; no
// node is reached. The cache stays cleared because the row's id is part of
// the cache's node directory: the next build of the step makes a new row and
// so mounts a new, empty directory, on whichever node it lands. Before, the
// directory was keyed on the job, step and path alone, so no row was ever
// written, the clear removed nothing, and the next build found the old bytes.
var _ = Describe("Clearing a task cache", func() {
	var (
		ctx       context.Context
		database  jetbridgeDB
		clientset *fake.Clientset
		worker    *jetbridge.Worker
		teamA     *dbtest.Scenario
		teamB     *dbtest.Scenario
		handles   int
	)

	pipelineConfig := atc.Config{
		Jobs: atc.JobConfigs{{
			Name: "build",
			PlanSequence: []atc.Step{{Config: &atc.TaskStep{
				Name:   "compile",
				Config: &atc.TaskConfig{Platform: "linux", Run: atc.TaskRunConfig{Path: "true"}},
			}}},
		}},
	}

	BeforeEach(func() {
		ctx = context.Background()
		database = useJetbridgeDB()
		dbWorker, err := persistNamedWorker(database, "k8s-worker-1")
		Expect(err).NotTo(HaveOccurred())
		clientset = fake.NewSimpleClientset()
		cfg := jetbridge.NewConfig("test-namespace", "")
		cfg.ArtifactDaemonHostPath = "/var/concourse/artifacts"
		worker = jetbridge.NewWorker(dbWorker, clientset, cfg, jetbridge.WorkerDeps{
			Executor:   &fakeExecExecutor{},
			TaskCaches: db.NewTaskCacheFactory(database.Conn),
		})

		teamA = dbtest.Setup(database.Builder.WithTeam("team-a"), database.Builder.WithPipeline(pipelineConfig))
		teamB = dbtest.Setup(database.Builder.WithTeam("team-b"), database.Builder.WithPipeline(pipelineConfig))
		handles = 0
	})

	// cacheDirsOf runs step "compile" in the container the handle names (made,
	// or found again) under a task cache identity, and returns the node
	// directory of each of its task caches as its pod mounts it.
	cacheDirsOf := func(handle string, teamID int, identity atc.TaskCacheIdentity, caches ...string) []string {
		GinkgoHelper()
		container, _, err := worker.FindOrCreateContainer(ctx, db.NewFixedHandleContainerOwner(handle),
			db.ContainerMetadata{Type: db.ContainerTypeTask, StepName: "compile"},
			runtime.ContainerSpec{
				TeamID:            teamID,
				TaskCacheIdentity: &identity,
				StepName:          "compile",
				Dir:               "/tmp/build/workdir",
				Caches:            caches,
				ImageSpec:         runtime.ImageSpec{ImageURL: "docker:///busybox"},
			}, &noopDelegate{})
		Expect(err).NotTo(HaveOccurred())
		_, err = container.Run(ctx, runtime.ProcessSpec{Path: "/bin/true"}, runtime.ProcessIO{})
		Expect(err).NotTo(HaveOccurred())

		pod, err := clientset.CoreV1().Pods("test-namespace").Get(ctx, handle, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		var dirs []string
		for _, volume := range pod.Spec.Volumes {
			if strings.HasPrefix(volume.Name, "cache-") {
				Expect(volume.HostPath).NotTo(BeNil(), "a task cache with an identity is kept on the node")
				dirs = append(dirs, volume.HostPath.Path)
			}
		}
		Expect(dirs).To(HaveLen(len(caches)))
		return dirs
	}

	// cacheDirs runs one build of job "build" step "compile" of a scenario's
	// pipeline, in a new container, and returns its task caches' directories.
	cacheDirs := func(scenario *dbtest.Scenario, caches ...string) []string {
		GinkgoHelper()
		handles++
		return cacheDirsOf(fmt.Sprintf("task-cache-%d", handles), scenario.Team.ID(),
			atc.TaskCacheIdentity{JobID: scenario.Job("build").ID()}, caches...)
	}

	It("keeps a cache's directory from build to build until it is cleared", func() {
		first := cacheDirs(teamA, "my-cache")
		Expect(cacheDirs(teamA, "my-cache")).To(Equal(first))

		removed, err := teamA.Job("build").ClearTaskCache("compile", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(removed).To(Equal(int64(1)), "the build wrote the row the clear deletes")

		cleared := cacheDirs(teamA, "my-cache")
		Expect(cleared[0]).NotTo(Equal(first[0]), "the build after a clear must not mount the cleared directory")
		Expect(cleared[0]).To(HavePrefix("/var/concourse/artifacts/caches/job-"))
		Expect(cacheDirs(teamA, "my-cache")).To(Equal(cleared), "the new directory is the cache from then on")
	})

	It("clears only the path it is given", func() {
		first := cacheDirs(teamA, "deps", "objects")

		removed, err := teamA.Job("build").ClearTaskCache("compile", "deps")
		Expect(err).NotTo(HaveOccurred())
		Expect(removed).To(Equal(int64(1)))

		after := cacheDirs(teamA, "deps", "objects")
		Expect(after[0]).NotTo(Equal(first[0]), "the cleared path starts empty")
		Expect(after[1]).To(Equal(first[1]), "the other path keeps its bytes")
	})

	It("never reaches another team's cache", func() {
		before := cacheDirs(teamB, "my-cache")
		cacheDirs(teamA, "my-cache")

		_, err := teamA.Job("build").ClearTaskCache("compile", "")
		Expect(err).NotTo(HaveOccurred())

		Expect(cacheDirs(teamB, "my-cache")).To(Equal(before),
			"team-a's clear changed the directory of team-b's identically named job and step")
	})

	It("keeps a paused job's cache through garbage collection", func() {
		// The collector runs every 10 seconds. Had it deleted a paused job's
		// row, unpausing would mount a new, empty directory and orphan the old
		// one on every node.
		first := cacheDirs(teamA, "my-cache")
		collector := gc.NewTaskCacheCollector(db.NewTaskCacheLifecycle(database.Conn))

		Expect(teamA.Pipeline.Pause("tester")).To(Succeed())
		Expect(teamA.Job("build").Pause("tester")).To(Succeed())
		Expect(collector.Run(ctx)).To(Succeed())
		Expect(teamA.Job("build").Unpause()).To(Succeed())
		Expect(teamA.Pipeline.Unpause()).To(Succeed())

		Expect(cacheDirs(teamA, "my-cache")).To(Equal(first))
	})

	It("leaves a running container's directory alone and gives the next container a new one", func() {
		identity := atc.TaskCacheIdentity{JobID: teamA.Job("build").ID()}
		running := cacheDirsOf("running-task", teamA.Team.ID(), identity, "my-cache")

		_, err := teamA.Job("build").ClearTaskCache("compile", "")
		Expect(err).NotTo(HaveOccurred())

		Expect(cacheDirsOf("running-task", teamA.Team.ID(), identity, "my-cache")).To(Equal(running),
			"finding the running container again must not move the pod it already has")
		Expect(cacheDirs(teamA, "my-cache")).NotTo(Equal(running),
			"the next container after a clear must start with an empty cache")
	})

	It("clears a Run's shared task cache through the run job's name", func() {
		template, _, err := teamA.Team.SavePipeline(atc.PipelineRef{Name: "cached-template"}, atc.Config{
			Template:   true,
			CacheScope: atc.CacheScopeTemplate,
			Jobs:       atc.JobConfigs{{Name: "deploy"}},
		}, 0, false)
		Expect(err).NotTo(HaveOccurred())
		creation, err := dbtest.CreateRun(database.Conn, db.NewPipelineRunFactory(database.Conn, database.LockFactory), ctx, template, db.RunParams{}, "creator")
		Expect(err).NotTo(HaveOccurred())
		Expect(creation.EntryBuilds).To(HaveLen(1))
		build, found, err := database.BuildFactory.Build(creation.EntryBuilds[0].ID())
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		identity, found := build.TaskCacheIdentity()
		Expect(found).To(BeTrue(), "a template with cache_scope: template gives its run builds a shared scope")

		first := cacheDirsOf("run-task-1", teamA.Team.ID(), identity, "my-cache")
		Expect(cacheDirsOf("run-task-2", teamA.Team.ID(), identity, "my-cache")).To(Equal(first))

		payload, found, err := teamA.Team.Pipeline(atc.PipelineRef{Name: "cached-template", InstanceVars: atc.InstanceVars{"run": float64(creation.Run.Number())}})
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		runJob, found, err := payload.Job("deploy")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		removed, err := runJob.ClearTaskCache("compile", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(removed).To(Equal(int64(1)), "the clear through the run job hits the row its build made")

		Expect(cacheDirsOf("run-task-3", teamA.Team.ID(), identity, "my-cache")).NotTo(Equal(first))
	})
})
