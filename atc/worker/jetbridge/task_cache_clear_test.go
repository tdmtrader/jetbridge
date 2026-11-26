package jetbridge_test

import (
	"context"
	"fmt"
	"strings"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/db/dbtest"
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

	// cacheDirs runs one build of job "build" step "compile" of a scenario's
	// pipeline and returns the node directory of each of its task caches.
	cacheDirs := func(scenario *dbtest.Scenario, caches ...string) []string {
		GinkgoHelper()
		handles++
		handle := fmt.Sprintf("task-cache-%d", handles)
		identity := atc.TaskCacheIdentity{JobID: scenario.Job("build").ID()}
		container, _, err := worker.FindOrCreateContainer(ctx, db.NewFixedHandleContainerOwner(handle),
			db.ContainerMetadata{Type: db.ContainerTypeTask, StepName: "compile"},
			runtime.ContainerSpec{
				TeamID:            scenario.Team.ID(),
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
})
