package jetbridge

// An exact execution on the job step runtime -- a task, and a check, get or
// put -- against a real artifact daemon output plane
// (exact_execution_harness_test.go).
//
// The launcher is played by the spec: it asks the web's real envelope
// handler for its envelope with the token the TokenReview double binds to
// the Job's pod, and the kubelet's part -- main terminating with the
// launcher's record -- is a status update on the fake API. Everything the
// ledger says is the real artifact daemon's. A resource command's answer directory is
// read through the web's real artifact wire client, from a transport that
// plays the node's artifact daemon (answerDaemon).

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/concourse/concourse/artifactwire"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/hangar"
	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
)

// eventLog is the order things happened in, across the node, the Run and the
// launcher.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (log *eventLog) add(event string) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.events = append(log.events, event)
}

func (log *eventLog) all() []string {
	log.mu.Lock()
	defer log.mu.Unlock()
	return append([]string(nil), log.events...)
}

// orderedOutputControl is the real client with its two writes logged as
// they return.
type orderedOutputControl struct {
	OutputControl
	log *eventLog

	mu sync.Mutex
	// loseStartAnswers is how many starts the node commits whose answer
	// never reaches the web, as a connection cut after the write does.
	loseStartAnswers int
	// starts is every start the node answered, replays included.
	starts []executioncontrol.Acknowledgement
}

// distinctStarts is how many different starts the node answered with: a
// replay answers with the start it holds, a second start would not.
func (ordered *orderedOutputControl) distinctStarts() int {
	ordered.mu.Lock()
	defer ordered.mu.Unlock()
	seen := map[executioncontrol.LedgerSequence]bool{}
	for _, start := range ordered.starts {
		seen[start.LedgerSequence] = true
	}
	return len(seen)
}

func (ordered *orderedOutputControl) RecordStart(ctx context.Context, id executioncontrol.Identity,
	pod executioncontrol.PodUID, process executioncontrol.ProcessIdentity) (executioncontrol.Acknowledgement, error) {
	ack, err := ordered.OutputControl.RecordStart(ctx, id, pod, process)
	if err == nil {
		ordered.log.add("node-start")
		ordered.mu.Lock()
		defer ordered.mu.Unlock()
		ordered.starts = append(ordered.starts, ack)
		if ordered.loseStartAnswers > 0 {
			ordered.loseStartAnswers--
			return executioncontrol.Acknowledgement{}, errors.New("connection reset by peer")
		}
	}
	return ack, err
}

func (log *eventLog) count(event string) int {
	n := 0
	for _, e := range log.all() {
		if e == event {
			n++
		}
	}
	return n
}

func (ordered *orderedOutputControl) RequestStop(ctx context.Context,
	id executioncontrol.Identity) (executioncontrol.RequestSourcePreservingStopResult, error) {
	result, err := ordered.OutputControl.RequestStop(ctx, id)
	if err == nil {
		ordered.log.add("node-stop")
	}
	return result, err
}

func (ordered *orderedOutputControl) RecordOutcome(ctx context.Context, id executioncontrol.Identity,
	kind executioncontrol.AcknowledgementKind, outcome executioncontrol.ExitOutcome) (executioncontrol.Acknowledgement, error) {
	ack, err := ordered.OutputControl.RecordOutcome(ctx, id, kind, outcome)
	if err == nil {
		ordered.log.add("node-outcome")
	}
	return ack, err
}

// servedRecorder logs the moment the envelope's bytes leave the web.
type servedRecorder struct {
	*httptest.ResponseRecorder
	log    *eventLog
	logged bool
}

func (served *servedRecorder) Write(body []byte) (int, error) {
	if !served.logged && (served.Code == 0 || served.Code == http.StatusOK) {
		served.logged = true
		served.log.add("envelope-served")
	}
	return served.ResponseRecorder.Write(body)
}

var _ = Describe("An exact execution on the job step runtime", func() {
	var (
		// stepKind is the kind of step newWeb's container runs: a task,
		// unless a spec sets the fixture up for a resource command.
		stepKind db.ContainerType
		// answers is the node's artifact daemon holding the step's answer
		// directory; nil for a task, which has none.
		answers *answerDaemon
		// stdout and stderr are the step's own writers for the last run.
		stdout, stderr *lockedBuffer
		harness        *outputDaemonHarness
		clientset      *fake.Clientset
		container      *Container
		handler        *StepEnvelopeHandler
		events         *eventLog
		ordered        *orderedOutputControl
		witnesses      []executioncontrol.Acknowledgement
		witnessMu      sync.Mutex
		// failStartWitnesses is how many start witnesses the Run refuses.
		failStartWitnesses int
		ctx                context.Context
		jobName            string
		mainPod            string
		// podFor is the pod the Job controller gives the nth Job of the
		// step's name.
		podFor func(n int, job *batchv1.Job) *corev1.Pod
		// newWeb is a web: a container for the step with its own envelope
		// store, and the handler serving it. A spec calls it again for a
		// web that restarted.
		newWeb func() *Container
		// webParams are the task params newWeb's container carries.
		webParams []runtime.Param
		// pinnedNode is the node newWeb's execution control pins, as a Run's
		// admission does. Nil is an execution the scheduler placed.
		pinnedNode *runtime.ExecutionNode
		// webStep, when set, changes the step newWeb's container runs and the
		// config it runs under: a sidecar, a selected capture.
		webStep func(*runtime.ContainerSpec, *Config)
		// webBackend, when set, is the storage backend newWeb's container
		// composes its pod with; a capture's step directory needs one.
		webBackend func(Config) StorageBackend
		// sidecarLogs are the step's writers for its sidecars' logs.
		sidecarLogs map[string]io.Writer
		// podWatches is how many watches are open on each pod, by name.
		podWatches map[string]int
		watchesMu  sync.Mutex
	)

	executionID := executioncontrol.ExecutionID(fmt.Sprintf("%08x-bbbb-4bbb-8bbb-bbbbbbbbbbbb", os.Getpid()))
	identity := executioncontrol.Identity{ExecutionID: executionID, Fence: 1}

	recorded := func() []executioncontrol.Acknowledgement {
		witnessMu.Lock()
		defer witnessMu.Unlock()
		return append([]executioncontrol.Acknowledgement(nil), witnesses...)
	}

	// fetch is the launcher asking for its envelope with token.
	fetch := func(token string) int {
		request := httptest.NewRequest(http.MethodPost, StepEnvelopePath, strings.NewReader("{}"))
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := &servedRecorder{ResponseRecorder: httptest.NewRecorder(), log: events}
		handler.ServeHTTP(recorder, request)
		return recorder.Code
	}

	// followed waits for the web to be watching pod name -- Wait following
	// it, or a stop waiting for its command to end -- so that a change the
	// spec makes to the pod reaches it. A watcher reads the pod and then
	// watches from what it read; a real API server replays a change made in
	// between, the fake one does not, and Wait would never see it.
	followed := func(name string) {
		Eventually(func() int {
			watchesMu.Lock()
			defer watchesMu.Unlock()
			return podWatches[name]
		}, 10*time.Second, 10*time.Millisecond).Should(BeNumerically(">", 0), "nothing is watching pod %s", name)
	}

	// endPod is the kubelet reporting main's exit, with the launcher's
	// record as its termination message when message is set.
	endPod := func(name string, exit int32, message string) {
		pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		pod.Status.Phase = corev1.PodSucceeded
		if exit != 0 {
			pod.Status.Phase = corev1.PodFailed
		}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:  mainContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exit, Message: message}},
		}}
		_, err = clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{})
		Expect(err).ToNot(HaveOccurred())
	}
	// terminatePod is main's exit in a pod the step is following.
	terminatePod := func(name string, exit int32, message string) {
		followed(name)
		endPod(name, exit, message)
	}
	terminate := func(exit int32, message string) { terminatePod(mainPod, exit, message) }

	launcherRecord := func(exit int) string {
		body, err := json.Marshal(map[string]any{"exit": exit, "started_at": time.Now(), "finished_at": time.Now(), "stdout_bytes": 0})
		Expect(err).ToNot(HaveOccurred())
		return string(body)
	}

	// neverReceivedRecord is the launcher's record when it exits without its
	// envelope: it gave up, was refused, or was stopped while it asked.
	neverReceivedRecord := func(exit int) string {
		body, err := json.Marshal(map[string]any{"exit": exit, "started_at": time.Now(), "finished_at": time.Now(), "stdout_bytes": 0, "envelope_never_received": true})
		Expect(err).ToNot(HaveOccurred())
		return string(body)
	}

	// stoppedRecord is the launcher's record of a command it forwarded the
	// pod's termination signal to before the command exited.
	stoppedRecord := func(exit int) string {
		body, err := json.Marshal(map[string]any{"exit": exit, "started_at": time.Now(), "finished_at": time.Now(), "stdout_bytes": 0, "stopped_by": 15})
		Expect(err).ToNot(HaveOccurred())
		return string(body)
	}

	classify := func() executioncontrol.ClassifyResult {
		result, err := harness.Client.Classify(ctx, identity)
		Expect(err).ToNot(HaveOccurred())
		return result
	}

	type waited struct {
		result runtime.ProcessResult
		err    error
	}

	// run runs the step, with nothing following it: nothing admits it. A
	// resource command is handed its request on stdin, as its step hands it,
	// and reads its answer back from the node's artifact daemon.
	run := func() *jobProcess {
		stdout, stderr = &lockedBuffer{}, &lockedBuffer{}
		pio := runtime.ProcessIO{Stdout: stdout, Stderr: stderr, SidecarWriters: sidecarLogs}
		if answers != nil {
			pio.Stdin = strings.NewReader(`{"source":{"uri":"https://example.invalid/repo"}}`)
		}
		started, err := container.Run(ctx, runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "exit 3"}}, pio)
		Expect(err).ToNot(HaveOccurred())
		process := started.(*jobProcess)
		if answers != nil {
			process.storageBackend = answers.backend(clientset)
		}
		return process
	}
	// startWith runs the task and has Wait follow it under waitCtx,
	// returning once the node has admitted the execution against the Job's
	// pod.
	startWith := func(waitCtx context.Context) (*jobProcess, <-chan waited) {
		process := run()
		done := make(chan waited, 1)
		go func() {
			defer GinkgoRecover()
			result, err := process.Wait(waitCtx)
			done <- waited{result, err}
		}()
		// Wait admits in the background. The ledger cannot be asked: it
		// classifies an execution it never admitted never_started, as it does
		// one it admitted, so a spec that writes to it straight after would
		// race the admission. The admission's own end is the signal.
		admitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		Expect(process.exact.awaitAdmission(admitCtx)).To(Succeed(), "the execution was never admitted")
		return process, done
	}
	start := func() <-chan waited {
		_, done := startWith(ctx)
		return done
	}
	jobExists := func() bool {
		_, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, jobName, metav1.GetOptions{})
		if err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "reading the Job: %v", err)
			return false
		}
		return true
	}

	// The web that made the Job is gone; this one is new, with nothing in
	// memory of it.
	restartWeb := func() <-chan waited {
		container = newWeb()
		process := run()
		Expect(process.exact.reattached).To(BeTrue(), "the new web made a Job rather than resuming the one there")
		done := make(chan waited, 1)
		go func() {
			defer GinkgoRecover()
			result, err := process.Wait(ctx)
			done <- waited{result, err}
		}()
		return done
	}
	// admitOnly is the first web admitting its pod and dying before it
	// follows anything.
	admitOnly := func() {
		first := run()
		first.exact.admit(ctx, mainPod)
		Expect(first.exact.awaitAdmission(ctx)).To(Succeed())
	}
	jobUID := func() types.UID {
		job, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, jobName, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		return job.UID
	}

	// setUp is the whole fixture for a step of one kind: the node's ledger,
	// the API, the web and the Job controller. A resource command also gets
	// the node's artifact daemon, holding a successful command's answer.
	setUp := func(kind db.ContainerType) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), time.Minute)
		DeferCleanup(cancel)

		stepKind = kind

		started, err := startOutputDaemon()
		Expect(err).ToNot(HaveOccurred())
		harness = started
		DeferCleanup(harness.Stop)

		events = &eventLog{}
		answers = nil
		if kind != db.ContainerTypeTask {
			answers = &answerDaemon{log: events, key: stepAnswerKey("exact-job-handle")}
			answers.hold(resourceAnswer)
		}
		webParams = nil
		pinnedNode = nil
		webStep = nil
		webBackend = nil
		sidecarLogs = nil
		witnesses = nil
		failStartWitnesses = 0

		// A stop the kubelet never acts on is given up quickly.
		previousStopBudget := exactJobStopBudget
		exactJobStopBudget = time.Second
		DeferCleanup(func() { exactJobStopBudget = previousStopBudget })

		clientset = fake.NewSimpleClientset(&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-1", UID: types.UID(harnessNodeUID)},
			Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "127.0.0.1"}}},
		})
		// The fake's own watch, counted while it is open on a pod by name.
		podWatches = map[string]int{}
		clientset.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
			watchAction := action.(k8stesting.WatchActionImpl)
			watcher, err := clientset.Tracker().Watch(action.GetResource(), action.GetNamespace(), watchAction.ListOptions)
			if err != nil {
				return false, nil, err
			}
			name, ok := watchAction.GetWatchRestrictions().Fields.RequiresExactMatch("metadata.name")
			if !ok {
				return true, watcher, nil
			}
			watchesMu.Lock()
			podWatches[name]++
			watchesMu.Unlock()
			return true, &countedWatch{Interface: watcher, stopped: func() {
				watchesMu.Lock()
				podWatches[name]--
				watchesMu.Unlock()
			}}, nil
		})

		ordered = &orderedOutputControl{OutputControl: harness.Client, log: events}
		newWeb = func() *Container {
			config := jobRuntimeConfig()
			metadata := db.ContainerMetadata{Type: stepKind, PipelineName: "p", JobName: "j", BuildName: "1", StepName: "s"}
			spec := runtime.ContainerSpec{
				Type:      stepKind,
				Dir:       "/tmp/build/task",
				ImageSpec: runtime.ImageSpec{ImageURL: "docker:///busybox"},
				Params:    webParams,
				ExecutionControl: &runtime.ExecutionControl{
					Version:    runtime.ExecutionControlVersion,
					Phase:      runtime.ControlPhaseAdmitted,
					Identity:   identity,
					Endpoint:   harness.Endpoint,
					Capability: "base-capability",
					Node:       pinnedNode,
				},
			}
			if webStep != nil {
				webStep(&spec, &config)
			}
			var backend StorageBackend
			if webBackend != nil {
				backend = webBackend(config)
			}
			web := newContainer("exact-job-handle", metadata, spec, nil, clientset, config, "worker", nil, nil,
				backend, stepPodIdentities{}, false, false)
			web.envelopes = NewStepEnvelopes()
			web.outputControls = staticOutputControls{control: ordered}
			web.recordWitness = func(_ context.Context, witness executioncontrol.Acknowledgement) error {
				witnessMu.Lock()
				if witness.Kind == executioncontrol.AcknowledgementStart && failStartWitnesses > 0 {
					failStartWitnesses--
					witnessMu.Unlock()
					return errors.New("the Run's database is unreachable")
				}
				witnesses = append(witnesses, witness)
				witnessMu.Unlock()
				events.add("run-witness-" + string(witness.Kind))
				return nil
			}
			handler = &StepEnvelopeHandler{Logger: lagertest.NewTestLogger("envelope"), Clientset: clientset, Namespace: "test-ns", Envelopes: web.envelopes}
			return web
		}
		container = newWeb()

		jobName = container.podName
		mainPod = jobName + "-abcde"
		// The Job controller gives the Job one running pod on node-1, with
		// the volumes of the Job's template: a resource command's pod is the
		// one with an answer directory. Two more pods name the Job as their
		// owner: one owned by this very Job (a second pod of it, which
		// backoffLimit 0 should never make), and one owned by an earlier Job
		// of the same name that the garbage collector has not taken.
		podFor = func(n int, job *batchv1.Job) *corev1.Pod {
			pod := runningJobPod(nthJobPod(jobName, n), "node-1")
			pod.Spec.Volumes = job.Spec.Template.Spec.Volumes
			return pod
		}
		countingJobController(clientset, func(n int, job *batchv1.Job) *corev1.Pod { return podFor(n, job) })
		for name, owner := range map[string]types.UID{jobName + "-other": types.UID("uid-" + jobName), jobName + "-stale": "uid-an-earlier-job"} {
			pod := stepJobPod(name, jobName)
			pod.Spec.NodeName = "node-1"
			pod.OwnerReferences[0].UID = owner
			_, err = clientset.CoreV1().Pods("test-ns").Create(ctx, pod, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
		}
		tokenReviewDouble(clientset, map[string]string{
			"tok-main": mainPod, "tok-other": jobName + "-other", "tok-stale": jobName + "-stale",
			"tok-2": nthJobPod(jobName, 2), "tok-3": nthJobPod(jobName, 3),
		})
	}

	BeforeEach(func() { setUp(db.ContainerTypeTask) })

	It("records the start at the node and in the Run before the envelope is served", func() {
		done := start()
		Expect(classify().Classification).To(Equal(executioncontrol.ClassificationNeverStarted),
			"the start was recorded before the launcher asked for its envelope")

		Expect(fetch("tok-main")).To(Equal(http.StatusOK))
		Expect(events.all()).To(Equal([]string{"node-start", "run-witness-start", "envelope-served"}))

		starts := recorded()
		Expect(starts).To(HaveLen(1))
		Expect(starts[0].PodUID).To(Equal(executioncontrol.PodUID("uid-"+mainPod)), "the start names the token's pod")
		Expect(starts[0].ProcessIdentity).To(Equal(executioncontrol.ProcessIdentity("job-v1:uid-" + jobName)))
		Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
		// The reaper keeps a pod-less exact Job by this label.
		job, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, jobName, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(job.Labels).To(HaveKeyWithValue(exactExecutionLabelKey, string(executionID)))
		Expect(job.Spec.Template.Labels).To(HaveKeyWithValue(exactExecutionLabelKey, string(executionID)))

		terminate(3, launcherRecord(3))
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(finished.err).ToNot(HaveOccurred())
		Expect(finished.result.ExitStatus).To(Equal(3))
	})

	// ADR-0014's owed end is a pause pod's: a pause container sleeps on after
	// its step. A step Job's pod ended with its command, so nothing is owed
	// and nothing marks it; the reaper's finish, which asks by that mark,
	// never has a step Job's pod to end.
	It("writes the exit status on its pod and never marks the pod's end owed", func() {
		done := start()
		Expect(fetch("tok-main")).To(Equal(http.StatusOK))
		terminate(0, launcherRecord(0))
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(finished.err).ToNot(HaveOccurred())

		pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(pod.Annotations).To(HaveKeyWithValue(exitStatusAnnotationKey, "0"))
		Expect(pod.Annotations).ToNot(HaveKey(pauseFinishOwedAnnotationKey))
		Expect(finishedPausePod(pod)).To(BeFalse())
		Expect(owedAndRunning(pod)).To(BeFalse())
	})

	It("serves a launcher's retry by the same pod again without a second start", func() {
		done := start()
		Expect(fetch("tok-main")).To(Equal(http.StatusOK))
		first := classify()
		Expect(fetch("tok-main")).To(Equal(http.StatusOK))
		second := classify()

		Expect(second.Classification).To(Equal(executioncontrol.ClassificationExecuting))
		Expect(second.Acknowledgement).To(Equal(first.Acknowledgement), "the node's start changed on the retry")
		Expect(ordered.distinctStarts()).To(Equal(1), "the retry recorded a second start")
		Expect(recorded()).To(HaveLen(1))
		Expect(events.count("envelope-served")).To(Equal(2))

		terminate(0, launcherRecord(0))
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(finished.err).ToNot(HaveOccurred())
	})

	It("asks the ledger, not its memory, before serving a retry", func() {
		done := start()
		Expect(fetch("tok-main")).To(Equal(http.StatusOK))
		// The node closes the execution behind this web's back (a Run's
		// cancellation recovered it, say): the start this web remembers is
		// no longer one the node answers for.
		_, err := harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementFinish, executioncontrol.ExitOutcome{ExitCode: 0})
		Expect(err).ToNot(HaveOccurred())
		Expect(fetch("tok-main")).To(Equal(http.StatusConflict), "a retry was served on memory of a start the node has closed")

		terminate(0, launcherRecord(0))
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
	})

	It("serves two concurrent requests by the same pod on one start", func() {
		done := start()
		codes := make(chan int, 2)
		var ready sync.WaitGroup
		ready.Add(2)
		for range 2 {
			go func() {
				defer GinkgoRecover()
				ready.Done()
				ready.Wait()
				codes <- fetch("tok-main")
			}()
		}
		Expect(<-codes).To(Equal(http.StatusOK))
		Expect(<-codes).To(Equal(http.StatusOK))
		Expect(ordered.distinctStarts()).To(Equal(1), "two requests recorded two starts")
		Expect(recorded()).To(HaveLen(1))

		terminate(0, launcherRecord(0))
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(finished.err).ToNot(HaveOccurred())
	})

	It("serves a start whose answer the web lost as the ledger's replay of it", func() {
		done := start()
		ordered.mu.Lock()
		ordered.loseStartAnswers = 1
		ordered.mu.Unlock()
		Expect(fetch("tok-main")).To(Equal(http.StatusServiceUnavailable))
		Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
		Expect(events.all()).To(Equal([]string{"node-start"}), "the envelope was served on a start the web never saw")
		first := classify().Acknowledgement

		Expect(fetch("tok-main")).To(Equal(http.StatusOK))
		Expect(classify().Acknowledgement).To(Equal(first), "the retry was not the ledger's replay")
		Expect(recorded()).To(HaveLen(1))

		terminate(0, launcherRecord(0))
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(finished.err).ToNot(HaveOccurred())
	})

	DescribeTable("refuses another pod and records nothing for it",
		func(token string) {
			done := start()
			Expect(fetch(token)).To(Equal(http.StatusConflict))
			Expect(classify().Classification).To(Equal(executioncontrol.ClassificationNeverStarted))
			Expect(events.all()).To(BeEmpty())
			Expect(recorded()).To(BeEmpty())

			// The refusal did not take the envelope from the admitted pod.
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			Expect(fetch(token)).To(Equal(http.StatusConflict))
			Expect(events.all()).To(Equal([]string{"node-start", "run-witness-start", "envelope-served"}))

			terminate(0, launcherRecord(0))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
		},
		// Owned by this Job, so only the admitted pod's UID tells it apart.
		Entry("a second pod of this Job", "tok-other"),
		Entry("a pod of an earlier Job of the same name", "tok-stale"),
	)

	It("serves nothing while the Run cannot retain the start, and serves it once the Run does", func() {
		done := start()
		witnessMu.Lock()
		failStartWitnesses = 1
		witnessMu.Unlock()
		Expect(fetch("tok-main")).To(Equal(http.StatusServiceUnavailable))
		Expect(events.all()).To(Equal([]string{"node-start"}), "the envelope was served with the Run not holding the start")
		Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))

		// The retry is the ledger's replay of the one start, then its witness.
		Expect(fetch("tok-main")).To(Equal(http.StatusOK))
		Expect(events.all()).To(Equal([]string{"node-start", "node-start", "run-witness-start", "envelope-served"}))
		Expect(ordered.distinctStarts()).To(Equal(1))

		terminate(0, launcherRecord(0))
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(finished.err).ToNot(HaveOccurred())
	})

	It("tells a launcher that asks before admission to retry", func() {
		previous := exactJobAdmissionWait
		exactJobAdmissionWait = 200 * time.Millisecond
		DeferCleanup(func() { exactJobAdmissionWait = previous })
		// Run, and no Wait: nothing admits the execution.
		run()
		Expect(fetch("tok-main")).To(Equal(http.StatusServiceUnavailable))
		Expect(events.all()).To(BeEmpty())
		Expect(recorded()).To(BeEmpty())
	})

	It("closes a task whose command could not be started on the launcher's record", func() {
		done := start()
		Expect(fetch("tok-main")).To(Equal(http.StatusOK))
		terminate(127, launcherRecord(127))
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(finished.err).ToNot(HaveOccurred())
		Expect(finished.result.ExitStatus).To(Equal(127))
		closed := classify()
		Expect(closed.Classification.Authoritative()).To(BeTrue())
		Expect(closed.Acknowledgement.Outcome.ExitCode).To(Equal(127))
	})

	It("leaves a started task unresolved when main's exit and the launcher's record disagree", func() {
		done := start()
		Expect(fetch("tok-main")).To(Equal(http.StatusOK))
		terminate(3, launcherRecord(4))
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
		Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
		Expect(events.all()).ToNot(ContainElement("node-outcome"))
		Expect(jobExists()).To(BeTrue(), "the Job of a started execution with no outcome was deleted")
	})

	It("reports an abort after the start as unresolved and keeps the Job when the command is not shown to stop", func() {
		// No kubelet acts on the stop here: the pod's command never ends.
		waitCtx, abort := context.WithCancel(ctx)
		defer abort()
		_, done := startWith(waitCtx)
		Expect(fetch("tok-main")).To(Equal(http.StatusOK))
		abort()
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
		Expect(finished.err).To(MatchError(context.Canceled), "the step's own cancellation is not reported")
		// The stop budget ran out waiting for the command: that deadline is
		// not the step's timeout, and never reaches its error.
		Expect(finished.err).ToNot(MatchError(context.DeadlineExceeded))
		Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
		Expect(jobExists()).To(BeTrue())
	})

	It("never records a start after an aborted step's Job was deleted", func() {
		waitCtx, abort := context.WithCancel(ctx)
		defer abort()
		process, done := startWith(waitCtx)
		pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())

		abort()
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(finished.err).To(MatchError(context.Canceled))
		Expect(jobExists()).To(BeFalse(), "an aborted step that never started kept its Job")

		// The envelope went with the step, so only the gate itself can be
		// asked: it is shut, and nothing reaches the ledger.
		Expect(process.exact.beforeServe(ctx, pod)).To(MatchError(errExactJobClosed))
		Expect(classify().Classification).To(Equal(executioncontrol.ClassificationNeverStarted))
		Expect(events.all()).To(BeEmpty())
	})

	// The node committed the start and its answer never reached this web,
	// so nothing in memory says the command may be running: the ledger does.
	loseTheStartAnswer := func() {
		ordered.mu.Lock()
		ordered.loseStartAnswers = 1
		ordered.mu.Unlock()
		Expect(fetch("tok-main")).To(Equal(http.StatusServiceUnavailable))
		Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
	}

	It("keeps the Job of an aborted step whose start the node holds and the web never heard", func() {
		waitCtx, abort := context.WithCancel(ctx)
		defer abort()
		_, done := startWith(waitCtx)
		loseTheStartAnswer()

		abort()
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
		Expect(finished.err).To(MatchError(context.Canceled))
		Expect(jobExists()).To(BeTrue(), "the Job of an execution the node holds as executing was deleted")
	})

	It("keeps the Job of a step whose pod failed after a start the web never heard", func() {
		done := start()
		loseTheStartAnswer()
		terminate(1, "")
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
		Expect(jobExists()).To(BeTrue(), "the Job of an execution the node holds as executing was deleted")
	})

	It("does not serve a pod whose command a stop has already ended", func() {
		done := start()
		loseTheStartAnswer()
		// A Run's cancellation found the node's start and stopped the pod.
		Expect(stopStepJobPod(ctx, clientset, "test-ns", mainPod, types.UID("uid-"+mainPod))).To(Succeed())
		Expect(fetch("tok-main")).To(Equal(http.StatusConflict), "the launcher's retry was served after its pod was stopped")
		terminate(143, "")
		Eventually(done, 15*time.Second).Should(Receive())
	})

	It("keeps the Job of a start recorded while the step was being aborted", func() {
		waitCtx, abort := context.WithCancel(ctx)
		defer abort()
		process, done := startWith(waitCtx)
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		process.exact.beforeStart = func() {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		served := make(chan int, 1)
		go func() {
			defer GinkgoRecover()
			served <- fetch("tok-main")
		}()
		Eventually(entered, 10*time.Second).Should(BeClosed())

		// The abort's cleanup runs while the gate is inside: it waits.
		abort()
		Consistently(done, 300*time.Millisecond).ShouldNot(Receive(), "Wait decided on the Job with a start in flight")
		close(release)

		Expect(<-served).To(BeElementOf(http.StatusOK, http.StatusServiceUnavailable))
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
		Expect(jobExists()).To(BeTrue(), "a recorded start's Job was deleted")
		Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
	})

	DescribeTable("never serves an execution the ledger does not classify never_started",
		func(prepare func(podUID executioncontrol.PodUID)) {
			done := start()
			prepare(executioncontrol.PodUID("uid-" + mainPod))
			before := classify()

			Expect(fetch("tok-main")).To(Equal(http.StatusConflict))
			Expect(events.all()).To(BeEmpty())
			Expect(recorded()).To(BeEmpty())
			Expect(classify()).To(Equal(before), "the refused start changed the ledger")

			// The launcher, refused, exits without running the command.
			terminate(125, "")
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).To(MatchError(ContainSubstring("before its exact start was recorded")))
			Expect(classify()).To(Equal(before))
		},
		Entry("executing under another process", func(pod executioncontrol.PodUID) {
			_, err := harness.Client.RecordStart(ctx, identity, pod, "supervisor-v1:/tmp/jb-exact-elsewhere")
			Expect(err).ToNot(HaveOccurred())
		}),
		Entry("finished", func(pod executioncontrol.PodUID) {
			_, err := harness.Client.RecordStart(ctx, identity, pod, "supervisor-v1:/tmp/jb-exact-elsewhere")
			Expect(err).ToNot(HaveOccurred())
			_, err = harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementFinish, executioncontrol.ExitOutcome{ExitCode: 0})
			Expect(err).ToNot(HaveOccurred())
		}),
	)

	It("leaves a started task unresolved when its pod ends without the launcher's record", func() {
		done := start()
		Expect(fetch("tok-main")).To(Equal(http.StatusOK))
		terminate(137, "")
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
		Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
		Expect(events.all()).ToNot(ContainElement("node-outcome"))
		_, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, jobName, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred(), "the Job of a started execution with no outcome was deleted")
	})

	for _, cancellation := range []string{"first alias", "outcome acknowledgement"} {
		It("preserves both aliases when cancellation arrives during exact Job "+cancellation, func() {
			waitCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			backend, transport := cancellingAliasBackend(clientset, cancel)
			volumes, spec := twoOutputVolumes()
			if cancellation == "outcome acknowledgement" {
				witness := container.recordWitness
				container.recordWitness = func(witnessCtx context.Context, ack executioncontrol.Acknowledgement) error {
					err := witness(witnessCtx, ack)
					if ack.Kind == executioncontrol.AcknowledgementFinish {
						cancel()
					}
					return err
				}
			}
			process, done := startWith(waitCtx)
			// Keep the admitted pod fixture; attach the output recorder before
			// the launcher can start or report its terminal status.
			process.storageBackend = backend
			container.volumes = volumes
			container.containerSpec.Outputs = spec.Outputs
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			terminate(3, launcherRecord(3))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).NotTo(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(3))
			Expect(waitCtx.Err()).To(MatchError(context.Canceled))
			Expect(transport.aliases).To(Equal([]string{"report-volume", "result-volume"}))
		})
	}

	It("closes the execution from main's terminated status, with ledger and Run rows shaped as the exec runtime's", func() {
		done := start()
		Expect(fetch("tok-main")).To(Equal(http.StatusOK))
		terminate(3, launcherRecord(3))
		var finished waited
		Eventually(done, 15*time.Second).Should(Receive(&finished))
		Expect(finished.err).ToNot(HaveOccurred())
		Expect(finished.result.ExitStatus).To(Equal(3))
		Expect(events.all()).To(Equal([]string{"node-start", "run-witness-start", "envelope-served", "node-outcome", "run-witness-finish"}))

		closed := classify()
		Expect(closed.Classification.Authoritative()).To(BeTrue())
		Expect(closed.Acknowledgement.Outcome.ExitCode).To(Equal(3))
		properties, _ := container.Properties()
		Expect(properties[exitStatusPropertyName]).To(Equal("3"))

		// The same task on the exec runtime, against a ledger of its own.
		execHarness, err := startOutputDaemon()
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(execHarness.Stop)
		execClientset := fake.NewSimpleClientset(&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-1", UID: types.UID(harnessNodeUID)},
		}, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pause-pod", Namespace: "test-ns", UID: types.UID("uid-" + mainPod)},
			Spec:       corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: mainContainerName}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
				Name: mainContainerName, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}}},
		})
		var execWitnesses []executioncontrol.Acknowledgement
		execConfig := NewConfig("test-ns", "")
		execContainer := &Container{
			handle:   "pause-handle",
			podName:  "pause-pod",
			metadata: db.ContainerMetadata{Type: db.ContainerTypeTask},
			containerSpec: runtime.ContainerSpec{Type: db.ContainerTypeTask, ExecutionControl: &runtime.ExecutionControl{
				Version: runtime.ExecutionControlVersion, Phase: runtime.ControlPhaseAdmitted, Identity: identity,
				Endpoint: execHarness.Endpoint, Capability: "base-capability",
			}},
			clientset:      execClientset,
			config:         execConfig,
			properties:     map[string]string{},
			outputControls: execHarness,
			recordWitness: func(_ context.Context, witness executioncontrol.Acknowledgement) error {
				execWitnesses = append(execWitnesses, witness)
				return nil
			},
		}
		execProcess := newExecProcess("exact-exec-shape", "pause-pod", execClientset, execConfig, execContainer,
			&controlExecutor{run: func(int) error { return &ExecExitError{ExitCode: 3} }},
			runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "exit 3"}},
			runtime.ProcessIO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, nil)
		result, err := execProcess.Wait(ctx)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.ExitStatus).To(Equal(3))

		// Row for row the same, but for the process identity and the time.
		jobWitnesses := recorded()
		Expect(jobWitnesses).To(HaveLen(len(execWitnesses)))
		normalize := func(ack executioncontrol.Acknowledgement) executioncontrol.Acknowledgement {
			ack.ProcessIdentity, ack.ObservedAt = "", executioncontrol.Timestamp{}
			return ack
		}
		for i := range execWitnesses {
			Expect(jsonKeys(jobWitnesses[i])).To(Equal(jsonKeys(execWitnesses[i])))
			Expect(normalize(jobWitnesses[i])).To(Equal(normalize(execWitnesses[i])))
			Expect(jobWitnesses[i].ProcessIdentity).ToNot(Equal(execWitnesses[i].ProcessIdentity))
		}
		execClosed, err := execHarness.Client.Classify(ctx, identity)
		Expect(err).ToNot(HaveOccurred())
		Expect(execClosed.Classification).To(Equal(closed.Classification))
		Expect(normalize(*closed.Acknowledgement)).To(Equal(normalize(*execClosed.Acknowledgement)))
	})

	// The kubelet's part in a stop: once the pod's deadline is cut, it ends
	// the containers and the launcher records the command's exit.
	kubeletEndsOnDeadline := func(name string, exit int32) {
		Eventually(func() *int64 {
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			return pod.Spec.ActiveDeadlineSeconds
		}, 10*time.Second, 20*time.Millisecond).ShouldNot(BeNil(), "the stop never reached the pod")
		terminatePod(name, exit, launcherRecord(int(exit)))
	}
	// kubeletEndsOnDeadlineUnfollowed is the same stop of a pod no step
	// follows: only a Run's recovery reads it.
	kubeletEndsOnDeadlineUnfollowed := func(name string, exit int32) {
		Eventually(func() *int64 {
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			return pod.Spec.ActiveDeadlineSeconds
		}, 10*time.Second, 20*time.Millisecond).ShouldNot(BeNil(), "the stop never reached the pod")
		endPod(name, exit, launcherRecord(int(exit)))
	}

	// outputSource is a Run's view of the node, as a web with no step in
	// hand has it: mTLS to the node's artifact daemon.
	outputSource := func() *OutputSource {
		endpoint, err := url.Parse(harness.Endpoint)
		Expect(err).ToNot(HaveOccurred())
		port, err := strconv.Atoi(endpoint.Port())
		Expect(err).ToNot(HaveOccurred())
		config := NewConfig("test-ns", "")
		config.OutputPlaneEnabled = true
		config.ArtifactDaemonPort = port
		config.ArtifactDaemonTLSEnabled = true
		config.ArtifactDaemonTLSCert = harness.PKI.clientCert
		config.ArtifactDaemonTLSKey = harness.PKI.clientKey
		config.ArtifactDaemonTLSCACert = harness.PKI.caCert
		return NewOutputSource(clientset, config, harness.Signer)
	}

	// A Run caught by a switch from the job step runtime to exec: the web
	// that started the step is gone, and the web that is there runs the exec
	// runtime. Its Run's cancellation is the real one, over a real database;
	// the node plane dispatches on the start's process identity, and a step
	// Job's stop and outcome are API calls, so it closes with no exec
	// transport and whatever the web's runtime.
	DescribeTable("left started by a web that is gone, is closed by aborting its build on a web of the exec step runtime",
		func(kind db.ContainerType) {
			setUp(kind)
			caught := newAbortedRunBuild(ctx, kind, "node-1", harnessNodeUID)
			fixtureIdentity := identity
			identity = caught.admission.Identity
			DeferCleanup(func() { identity = fixtureIdentity })
			container = newWeb()
			container.recordWitness = caught.retain

			// No step follows the pod: the web that made it died after its
			// command started.
			first := run()
			first.exact.admit(ctx, mainPod)
			Expect(first.exact.awaitAdmission(ctx)).To(Succeed())
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))

			source := outputSource()
			source.controls.config.StepRuntime = StepRuntimeExec
			Expect(source.executor).To(BeNil(), "the source has an exec transport; the spec would not show that none is needed")

			caught.abort()
			caught.cancel(ctx, source)
			Expect(caught.executionClosed()).To(BeFalse(), "a stop that was only asked for was recorded as a closure")
			Expect(caught.buildAborted()).To(BeFalse())

			kubeletEndsOnDeadlineUnfollowed(mainPod, 143)
			caught.closes(ctx, source)
			closed := classify()
			Expect(closed.Classification).To(Equal(executioncontrol.ClassificationAuthoritativeFinish))
			Expect(closed.Acknowledgement.Outcome.ExitCode).To(Equal(143))
			Expect(jobExists()).To(BeTrue(), "the cancellation deleted the Job that witnesses the outcome")
		},
		Entry("task", db.ContainerTypeTask),
		Entry("get", db.ContainerTypeGet),
	)

	// A web on the job step runtime needs no exec transport for a step of its
	// own. Every spec in this file has none, and these say so: the step's
	// container and the Run's view of the node both hold a nil executor, so
	// anything that reached for it would be a nil dereference. One step of
	// each kind is run, attached to, interrupted and recovered by a Run's
	// cancellation, attached to again once it is over, and resumed by a web
	// that restarted. The ordinary kinds are in job_runtime_no_exec_test.go.
	DescribeTable("needs no exec transport",
		func(kind db.ContainerType) {
			setUp(kind)
			Expect(container.executor).To(BeNil(), "the fixture has an exec transport; the spec would prove nothing")
			source := outputSource()
			Expect(source.executor).To(BeNil(), "the Run's source has an exec transport; the spec would prove nothing")

			done := start()
			_, err := container.Attach(ctx, "exact-job-handle", runtime.ProcessIO{})
			Expect(err).To(HaveOccurred(), "Attach answered for a step that has not started")
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			start := recorded()[0]
			Expect(start.ProcessIdentity).To(Equal(executioncontrol.ProcessIdentity("job-v1:uid-" + jobName)))

			// The Run's cancellation, from a web with no step in hand.
			_, err = source.RecoverExecutionOutcome(ctx, "node-1", start)
			Expect(err).To(MatchError(output.ErrUnresolved), "a running command was recovered")
			Expect(source.InterruptExecution(ctx, "node-1", start)).To(Succeed())
			kubeletEndsOnDeadline(mainPod, 143)
			recovered, err := source.RecoverExecutionOutcome(ctx, "node-1", start)
			Expect(err).ToNot(HaveOccurred())
			Expect(recovered.Classification.Authoritative()).To(BeTrue())

			// The step's own Wait, an attach to the finished step, and a web
			// that restarted all read the same closed outcome.
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(143))
			if attached, err := container.Attach(ctx, "exact-job-handle", runtime.ProcessIO{}); err == nil {
				result, err := attached.Wait(ctx)
				Expect(err).ToNot(HaveOccurred())
				Expect(result.ExitStatus).To(Equal(143))
			}
			resumed := restartWeb()
			var again waited
			Eventually(resumed, 15*time.Second).Should(Receive(&again))
			Expect(again.err).ToNot(HaveOccurred())
			Expect(again.result.ExitStatus).To(Equal(143))
		},
		Entry("an exact task", db.ContainerTypeTask),
		Entry("an exact check", db.ContainerTypeCheck),
		Entry("an exact get", db.ContainerTypeGet),
		Entry("an exact put", db.ContainerTypePut),
	)

	DescribeTable("needs no exec transport to stop a step that is aborted",
		func(kind db.ContainerType) {
			setUp(kind)
			Expect(container.executor).To(BeNil(), "the fixture has an exec transport; the spec would prove nothing")
			waitCtx, abort := context.WithCancel(ctx)
			defer abort()
			_, done := startWith(waitCtx)
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))

			abort()
			kubeletEndsOnDeadline(mainPod, 143)
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(errors.Is(finished.err, ErrExactOutcomeUnresolved)).To(BeFalse(), "the stop left the outcome unresolved: %v", finished.err)
			closed := classify()
			Expect(closed.Classification.Authoritative()).To(BeTrue())
			Expect(closed.Acknowledgement.Outcome.ExitCode).To(Equal(143))
		},
		Entry("an exact task", db.ContainerTypeTask),
		Entry("an exact check", db.ContainerTypeCheck),
		Entry("an exact get", db.ContainerTypeGet),
		Entry("an exact put", db.ContainerTypePut),
	)

	Describe("stopping", func() {
		It("stops an aborted task through the node and the pod's deadline, and records how it ended", func() {
			clientset.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
				events.add("pod-deadline")
				return false, nil, nil
			})
			waitCtx, abort := context.WithCancel(ctx)
			defer abort()
			_, done := startWith(waitCtx)
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))

			abort()
			kubeletEndsOnDeadline(mainPod, 143)
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(143))

			// The node is asked first, then the pod: a stop the node never
			// accepted must not end a command the node still holds as running.
			Expect(events.all()).To(ContainElements("node-stop", "pod-deadline"))
			Expect(indexOf(events.all(), "node-stop")).To(BeNumerically("<", indexOf(events.all(), "pod-deadline")))
			stopped, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(*stopped.Spec.ActiveDeadlineSeconds).To(BeNumerically("<=", 2), "the deadline is not what the pod had run")

			closed := classify()
			Expect(closed.Classification.Authoritative()).To(BeTrue())
			Expect(closed.Acknowledgement.Outcome.ExitCode).To(Equal(143))
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred(), "the stop deleted the pod that witnesses the outcome")
			Expect(pod.DeletionTimestamp).To(BeNil())
			Expect(jobExists()).To(BeTrue())
		})

		It("interrupts and recovers a started task for a Run's cancellation, from another web", func() {
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			start := recorded()[0]
			source := outputSource()

			_, err := source.RecoverExecutionOutcome(ctx, "node-1", start)
			Expect(err).To(MatchError(output.ErrUnresolved), "a running command was recovered")
			Expect(source.InterruptExecution(ctx, "node-1", start)).To(Succeed())
			kubeletEndsOnDeadline(mainPod, 143)

			recovered, err := source.RecoverExecutionOutcome(ctx, "node-1", start)
			Expect(err).ToNot(HaveOccurred())
			Expect(recovered.Classification.Authoritative()).To(BeTrue())
			Expect(recovered.Acknowledgement.Outcome.ExitCode).To(Equal(143))

			// The step's own Wait reads the same exit and agrees with the node.
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(143))
		})

		// A command that traps the stop's signal and exits 0 looks, by its
		// exit, like one that finished. The launcher's record says it was
		// stopped first, and it is never recorded as a success
		// (stoppedCommandExit): the step's own stop and a Run's recovery
		// record the same exit, so neither is refused by the ledger.
		awaitDeadline := func() {
			GinkgoHelper()
			Eventually(func() *int64 {
				pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				return pod.Spec.ActiveDeadlineSeconds
			}, 10*time.Second, 20*time.Millisecond).ShouldNot(BeNil(), "the stop never reached the pod")
		}

		It("never records a stopped command that exited 0 as a success, for the step that stopped it or a Run's recovery after", func() {
			waitCtx, abort := context.WithCancel(ctx)
			defer abort()
			_, done := startWith(waitCtx)
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			start := recorded()[0]

			abort()
			awaitDeadline()
			terminatePod(mainPod, 0, stoppedRecord(0))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(143))
			closed := classify()
			Expect(closed.Acknowledgement.Outcome.ExitCode).To(Equal(143))
			Expect(closed.Acknowledgement.Outcome.Successful()).To(BeFalse(), "a stopped command is a successful finish to the capture coordinator")

			recovered, err := outputSource().RecoverExecutionOutcome(ctx, "node-1", start)
			Expect(err).ToNot(HaveOccurred(), "a Run's recovery read the stopped command differently")
			Expect(recovered.Acknowledgement.Outcome.ExitCode).To(Equal(143))
		})

		It("never records a stopped command that exited 0 as a success when a Run's recovery records it first", func() {
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			start := recorded()[0]
			source := outputSource()
			Expect(source.InterruptExecution(ctx, "node-1", start)).To(Succeed())
			awaitDeadline()
			endPod(mainPod, 0, stoppedRecord(0))

			recovered, err := source.RecoverExecutionOutcome(ctx, "node-1", start)
			Expect(err).ToNot(HaveOccurred())
			Expect(recovered.Classification).To(Equal(executioncontrol.ClassificationAuthoritativeFinish))
			Expect(recovered.Acknowledgement.Outcome.ExitCode).To(Equal(143))
			Expect(recovered.Acknowledgement.Outcome.Successful()).To(BeFalse())

			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred(), "the step's own Wait read the stopped command differently")
			Expect(finished.result.ExitStatus).To(Equal(143))
		})

		DescribeTable("reads the exit of a command off the launcher's record",
			func(record map[string]any, mainExit int32, want int, unresolved bool) {
				body, err := json.Marshal(record)
				Expect(err).ToNot(HaveOccurred())
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p"}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
					Name:  mainContainerName,
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: mainExit, Message: string(body)}},
				}}}}
				exit, undelivered, err := jobPodExit(pod)
				if unresolved {
					Expect(err).To(MatchError(ErrExactOutcomeUnresolved))
					return
				}
				Expect(err).ToNot(HaveOccurred())
				Expect(undelivered).To(BeFalse())
				Expect(exit).To(Equal(want))
			},
			Entry("a command nothing stopped keeps its 0", map[string]any{"exit": 0}, int32(0), 0, false),
			Entry("a launcher that predates the field says nothing of a stop: its 0 is a 0", map[string]any{"exit": 0, "stdout_bytes": 3}, int32(0), 0, false),
			Entry("a command stopped by SIGTERM that exited 0 is 143", map[string]any{"exit": 0, "stopped_by": 15}, int32(0), 143, false),
			Entry("a command stopped by SIGINT that exited 0 is 130", map[string]any{"exit": 0, "stopped_by": 2}, int32(0), 130, false),
			Entry("a stopped command's own failure is kept", map[string]any{"exit": 3, "stopped_by": 15}, int32(3), 3, false),
			Entry("a stopped command the signal ended is kept", map[string]any{"exit": 143, "stopped_by": 15}, int32(143), 143, false),
			Entry("a record naming no real signal proves nothing", map[string]any{"exit": 0, "stopped_by": 4000}, int32(0), 0, true),
			Entry("a record naming a negative signal proves nothing", map[string]any{"exit": 0, "stopped_by": -1}, int32(0), 0, true),
		)

		It("serves no launcher retry once the node holds a stop, though the pod is not stopped yet", func() {
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			// A Run's cancellation asked the node to stop and has not reached
			// the pod: only the ledger stands between the retry and the envelope.
			_, err := harness.Client.RequestStop(ctx, identity)
			Expect(err).ToNot(HaveOccurred())
			// The web's own pod check has nothing to refuse on: the refusal
			// below is the ledger's (with it removed, this retry is a 200).
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(pod.Spec.ActiveDeadlineSeconds).To(BeNil())
			Expect(pod.Status.Phase).To(Equal(corev1.PodRunning))
			Expect(fetch("tok-main")).To(Equal(http.StatusConflict), "a retry was served after the node accepted a stop")
			Expect(ordered.distinctStarts()).To(Equal(1))

			terminate(143, launcherRecord(143))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(143))
		})

		It("recovers a Run's stopped start from its pod, the ledger refusing to replay it", func() {
			// No step follows the pod: only the Run's recovery reads it.
			first := run()
			first.exact.admit(ctx, mainPod)
			Expect(first.exact.awaitAdmission(ctx)).To(Succeed())
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			start := recorded()[0]
			source := outputSource()

			Expect(source.InterruptExecution(ctx, "node-1", start)).To(Succeed())
			// Nothing follows the pod, so the kubelet ends it directly.
			kubeletEndsOnDeadlineUnfollowed(mainPod, 143)
			recovered, err := source.RecoverExecutionOutcome(ctx, "node-1", start)
			Expect(err).ToNot(HaveOccurred())
			Expect(recovered.Classification.Authoritative()).To(BeTrue())
			Expect(recovered.Acknowledgement.Outcome.ExitCode).To(Equal(143))
		})

		It("follows a command a Run asked to stop after a web restart, and records how it ended", func() {
			first := run()
			first.exact.admit(ctx, mainPod)
			Expect(first.exact.awaitAdmission(ctx)).To(Succeed())
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			_, err := harness.Client.RequestStop(ctx, identity)
			Expect(err).ToNot(HaveOccurred())

			container = newWeb()
			process := run()
			Expect(process.exact.reattached).To(BeTrue())
			done := make(chan waited, 1)
			go func() {
				defer GinkgoRecover()
				result, err := process.Wait(ctx)
				done <- waited{result, err}
			}()
			Consistently(done, 300*time.Millisecond).ShouldNot(Receive(), "a running command was answered without its exit")
			Expect(fetch("tok-main")).To(Equal(http.StatusConflict), "the resumed web served a stopped start")
			terminate(143, launcherRecord(143))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(143))
			Expect(classify().Acknowledgement.Outcome.ExitCode).To(Equal(143))
		})

		It("leaves a stopped task unresolved when its launcher leaves no record", func() {
			waitCtx, abort := context.WithCancel(ctx)
			defer abort()
			_, done := startWith(waitCtx)
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			abort()
			Eventually(func() *int64 {
				pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				return pod.Spec.ActiveDeadlineSeconds
			}, 10*time.Second, 20*time.Millisecond).ShouldNot(BeNil())
			// Killed before it could write anything.
			terminate(137, "")
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
			Expect(finished.err).To(MatchError(context.Canceled))
			Expect(finished.err).To(MatchError(errNoLauncherRecord), "the stop path lost why it is unresolved")
			Expect(finished.err).ToNot(MatchError(context.DeadlineExceeded))
			Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
			Expect(jobExists()).To(BeTrue())
		})

		It("reports the outcome the node already holds when an aborted task had ended", func() {
			waitCtx, abort := context.WithCancel(ctx)
			defer abort()
			_, done := startWith(waitCtx)
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			_, err := harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementFinish, executioncontrol.ExitOutcome{ExitCode: 6})
			Expect(err).ToNot(HaveOccurred())
			abort()
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(6))
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(pod.Spec.ActiveDeadlineSeconds).To(BeNil(), "an ended command's pod was stopped")
			Expect(events.all()).ToNot(ContainElement("node-stop"))
		})

		DescribeTable("leaves a Run's recovery unresolved or refused when the start's pod is not there to read",
			func(lose func(), want error) {
				done := start()
				Expect(fetch("tok-main")).To(Equal(http.StatusOK))
				start := recorded()[0]
				lose()
				_, err := outputSource().RecoverExecutionOutcome(ctx, "node-1", start)
				Expect(err).To(MatchError(want))
				Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
				if _, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{}); err == nil {
					terminate(0, launcherRecord(0))
				}
				Eventually(done, 15*time.Second).Should(Receive())
			},
			Entry("the pod is gone", func() {
				Expect(clientset.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), "test-ns", mainPod)).To(Succeed())
			}, output.ErrUnresolved),
			Entry("the pod is another Job's", func() {
				pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				pod.OwnerReferences[0].UID = "uid-another-job"
				_, err = clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())
			}, output.ErrInvalidIdentity),
		)
	})

	// An undelivered start: the node recorded it and the launcher never got
	// its envelope. The exec runtime closes one as stopped in the Pod's
	// journal (143 for a task, process_outcome_recovery.go); here the
	// launcher's never-received record is the witness, and the same 143 is
	// recorded.
	Describe("an undelivered start", func() {
		// The step's result is the stopped exit the ledger holds, whichever
		// web reports it: the web that closes the start from the launcher's
		// record, and one that resumes the Job after and has only the
		// ledger's exit (undeliveredStartNote). The first says on stderr that
		// the command never ran.
		It("is closed as stopped by the step's own Wait when the launcher gave up, and a web that resumes the Job after reports the same result", func() {
			done := start()
			// The Run could not retain the start, so the envelope was not
			// served; the launcher gave up before its retry.
			witnessMu.Lock()
			failStartWitnesses = 1
			witnessMu.Unlock()
			Expect(fetch("tok-main")).To(Equal(http.StatusServiceUnavailable))
			terminate(125, neverReceivedRecord(125))

			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result).To(Equal(runtime.ProcessResult{ExitStatus: exactTaskStoppedExit}))
			Expect(stderr.String()).To(ContainSubstring("the command never ran"))
			Expect(recorded()).To(HaveLen(2))
			Expect(recorded()[1].Kind).To(Equal(executioncontrol.AcknowledgementFinish), "the Run did not retain the outcome")
			closed := classify()
			Expect(closed.Classification).To(Equal(executioncontrol.ClassificationAuthoritativeFinish))
			Expect(closed.Acknowledgement.Outcome.ExitCode).To(Equal(exactTaskStoppedExit))
			Expect(events.all()).ToNot(ContainElement("envelope-served"))
			Expect(recorded()[0].Kind).To(Equal(executioncontrol.AcknowledgementStart), "the outcome was recorded before the Run retained the start")

			var again waited
			Eventually(restartWeb(), 15*time.Second).Should(Receive(&again))
			Expect(again.err).ToNot(HaveOccurred())
			Expect(again.result).To(Equal(finished.result), "a web that resumed the Job reported the closed start differently")
			Expect(events.all()).ToNot(ContainElement("envelope-served"))
		})

		DescribeTable("is closed as stopped by a Run's recovery after the step gave up on it, and never served after",
			func(launcherExit int, stopFirst bool) {
				waitCtx, abort := context.WithCancel(ctx)
				defer abort()
				first, done := startWith(waitCtx)
				loseTheStartAnswer()
				// The step is aborted between the start and its serving: the
				// gate shuts, and the step leaves the execution unresolved.
				abort()
				var finished waited
				Eventually(done, 15*time.Second).Should(Receive(&finished))
				Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
				// The envelope went with the step, so the launcher's retries
				// are told to wait until it gives up; the gate itself is shut.
				Expect(fetch("tok-main")).To(Equal(http.StatusServiceUnavailable))
				pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(first.exact.beforeServe(ctx, pod)).To(MatchError(errExactJobClosed))

				// The Run's cancellation reads the start the node holds.
				source := outputSource()
				start, err := source.ExecutionStart(ctx, "node-1", harnessNodeUID, identity)
				Expect(err).ToNot(HaveOccurred())
				if stopFirst {
					// It stops the pod while the launcher is still asking.
					Expect(source.InterruptExecution(ctx, "node-1", start)).To(Succeed())
					Eventually(func() *int64 {
						pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
						Expect(err).ToNot(HaveOccurred())
						return pod.Spec.ActiveDeadlineSeconds
					}, 10*time.Second, 20*time.Millisecond).ShouldNot(BeNil())
				}
				// The step gave up: nothing follows the pod.
				endPod(mainPod, int32(launcherExit), neverReceivedRecord(launcherExit))

				recovered, err := source.RecoverExecutionOutcome(ctx, "node-1", start)
				Expect(err).ToNot(HaveOccurred())
				Expect(recovered.Classification).To(Equal(executioncontrol.ClassificationAuthoritativeFinish))
				Expect(recovered.Acknowledgement.Outcome.ExitCode).To(Equal(exactTaskStoppedExit))
				Expect(events.all()).ToNot(ContainElement("envelope-served"))

				// A web resuming the step reports the closed start as the
				// step's own Wait would have, and serves nothing: the ledger
				// refuses its replay.
				container = newWeb()
				process := run()
				Expect(process.exact.reattached).To(BeTrue())
				resumed := make(chan waited, 1)
				go func() {
					defer GinkgoRecover()
					result, err := process.Wait(ctx)
					resumed <- waited{result, err}
				}()
				var again waited
				Eventually(resumed, 15*time.Second).Should(Receive(&again))
				Expect(again.err).ToNot(HaveOccurred())
				Expect(again.result.ExitStatus).To(Equal(exactTaskStoppedExit))
				Expect(fetch("tok-main")).ToNot(Equal(http.StatusOK))
				Expect(process.exact.beforeServe(ctx, runningJobPod(mainPod, "node-1"))).ToNot(Succeed())
				Expect(events.all()).ToNot(ContainElement("envelope-served"))
				Expect(ordered.distinctStarts()).To(Equal(1))
			},
			Entry("the launcher gave up retrying", 125, false),
			Entry("the pod was stopped while the launcher asked", 143, true),
		)

		// The exec runtime leaves a supervisor that died with its command
		// unresolved: its journal has a start and no exit, the outcome read
		// answers unresolved, and nothing is run again. A launcher killed
		// with its command (the cgroup's OOM group kill, the kubelet's SIGKILL
		// past the grace) leaves main terminated and no record, and is left
		// the same way, by the step and by a Run's recovery alike.
		It("leaves a start whose launcher was killed with no record unresolved, for the step and a Run alike", func() {
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			start := recorded()[0]
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			pod.Status.Phase = corev1.PodFailed
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: mainContainerName, State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"},
			}}}
			_, err = clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{})
			Expect(err).ToNot(HaveOccurred())

			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
			Expect(finished.err).To(MatchError(errNoLauncherRecord))

			_, err = outputSource().RecoverExecutionOutcome(ctx, "node-1", start)
			Expect(err).To(MatchError(output.ErrUnresolved))
			Expect(err).To(MatchError(errNoLauncherRecord))
			Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
			Expect(events.all()).ToNot(ContainElement("node-outcome"))
			Expect(jobExists()).To(BeTrue())
		})

		It("stays unresolved for a Run's recovery when main's exit and the never-received record disagree", func() {
			first := run()
			first.exact.admit(ctx, mainPod)
			Expect(first.exact.awaitAdmission(ctx)).To(Succeed())
			loseTheStartAnswer()
			source := outputSource()
			start, err := source.ExecutionStart(ctx, "node-1", harnessNodeUID, identity)
			Expect(err).ToNot(HaveOccurred())
			// No step follows the pod: only the Run's recovery reads it.
			endPod(mainPod, 137, neverReceivedRecord(125))

			_, err = source.RecoverExecutionOutcome(ctx, "node-1", start)
			Expect(err).To(MatchError(output.ErrUnresolved))
			Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
			Expect(events.all()).ToNot(ContainElement("node-outcome"))
		})

		// The record is forgeable from inside the container: a command
		// served its envelope can write a never-received record and have its
		// launcher killed before it writes its own (an OOM group kill), the
		// pod's exit then matching the forged one. The web believes it: the
		// start is closed as stopped, 143, and that is the step's result, as
		// if the command never ran. Pinned as it is; the options are in the report
		// that introduced it (a served-envelope annotation on the pod would
		// let the web refuse it).
		It("believes a never-received record from a pod it served, which the command could have forged", func() {
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			terminate(137, neverReceivedRecord(137))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(exactTaskStoppedExit))
			closed := classify()
			Expect(closed.Classification).To(Equal(executioncontrol.ClassificationAuthoritativeFinish))
			Expect(closed.Acknowledgement.Outcome.ExitCode).To(Equal(exactTaskStoppedExit))
		})

		It("stays unresolved when main's exit and the never-received record disagree", func() {
			done := start()
			witnessMu.Lock()
			failStartWitnesses = 1
			witnessMu.Unlock()
			Expect(fetch("tok-main")).To(Equal(http.StatusServiceUnavailable))
			terminate(137, neverReceivedRecord(125))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
			Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
			Expect(jobExists()).To(BeTrue())
		})
	})

	Describe("attaching", func() {
		It("answers an exact task from the exit the node acknowledged, never from the pod alone", func() {
			first := run()
			first.exact.admit(ctx, mainPod)
			Expect(first.exact.awaitAdmission(ctx)).To(Succeed())
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			// Nothing follows the pod: this web dies with no Wait.
			endPod(mainPod, 7, launcherRecord(7))

			// A new web: the pod has an exit and nothing acknowledged it.
			container = newWeb()
			_, err := container.Attach(ctx, "exact-job-handle", runtime.ProcessIO{})
			Expect(err).To(HaveOccurred(), "an unacknowledged exit was reported")

			// The annotation is written only once the node holds the outcome.
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			pod.Annotations = map[string]string{exitStatusAnnotationKey: "7"}
			_, err = clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{})
			Expect(err).ToNot(HaveOccurred())
			container = newWeb()
			process, err := container.Attach(ctx, "exact-job-handle", runtime.ProcessIO{})
			Expect(err).ToNot(HaveOccurred())
			result, err := process.Wait(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.ExitStatus).To(Equal(7))
		})
	})

	Describe("after a web restart", func() {
		It("serves the start of a Job a web before it made and never started", func() {
			run()
			before := jobUID()
			done := restartWeb()
			Eventually(func() int { return fetch("tok-main") }, 10*time.Second, 50*time.Millisecond).Should(Equal(http.StatusOK))
			terminate(0, launcherRecord(0))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(jobUID()).To(Equal(before), "the Job was replaced rather than resumed")
		})

		// A Job of the step's name is resumed only for the execution it was
		// made for. One made for another execution, or for none (the
		// non-exact job runtime's), is left exactly as it is: resuming it
		// would hand this execution's envelope to a pod built for something
		// else, or take that pod's exit for this execution's outcome.
		DescribeTable("refuses a Job of the step's name that was not made for this execution, and leaves it as it is",
			func(relabel func(labels map[string]string)) {
				job, _, err := container.buildExactStepJob(runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "exit 3"}})
				Expect(err).ToNot(HaveOccurred())
				relabel(job.Labels)
				made, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, job, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				deletes := countDeletes(clientset)

				container = newWeb()
				_, err = container.Run(ctx, runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "exit 3"}}, runtime.ProcessIO{Stdin: strings.NewReader("")})
				Expect(err).To(MatchError(ContainSubstring("was not made for exact execution")))

				left, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, jobName, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred(), "the other execution's Job is gone")
				Expect(left.UID).To(Equal(made.UID), "the other execution's Job was replaced")
				Expect(left.Spec.Suspend).To(Equal(made.Spec.Suspend), "the other execution's Job was unsuspended")
				Expect(deletes.Load()).To(BeZero())
				Expect(fetch("tok-main")).ToNot(Equal(http.StatusOK), "this execution's envelope was served to the other Job's pod")
				Expect(recorded()).To(BeEmpty())
				Expect(classify().Classification).To(Equal(executioncontrol.ClassificationNeverStarted))
			},
			Entry("another execution's", func(labels map[string]string) {
				labels[exactExecutionLabelKey] = "99999999-9999-4999-8999-999999999999"
			}),
			Entry("no exact execution's", func(labels map[string]string) { delete(labels, exactExecutionLabelKey) }),
		)

		// On the job runtime a finished step's pod is terminal: the pod
		// garbage collector, or the loss of its node, takes it. The ledger
		// still holds the outcome, and a web that resumes the Job reports it
		// (ADR-0014). Nothing is reported that the ledger does not hold.
		Describe("when the resumed Job's pod is gone", func() {
			pin := func() {
				pinnedNode = &runtime.ExecutionNode{Name: "node-1", UID: executioncontrol.NodeUID(harnessNodeUID)}
				container = newWeb()
			}
			losePod := func() {
				GinkgoHelper()
				Expect(clientset.CoreV1().Pods("test-ns").Delete(ctx, mainPod, metav1.DeleteOptions{})).To(Succeed())
			}
			// resumeBriefly is a new web's Wait, given up on after a moment:
			// a Job with no pod is waited on for as long as a new one's.
			resumeBriefly := func() waited {
				GinkgoHelper()
				container = newWeb()
				process := run()
				Expect(process.exact.reattached).To(BeTrue())
				waitCtx, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				result, err := process.Wait(waitCtx)
				return waited{result, err}
			}

			It("reports the outcome the ledger holds, without the pod", func() {
				pin()
				done := start()
				Expect(fetch("tok-main")).To(Equal(http.StatusOK))
				terminate(7, launcherRecord(7))
				var finished waited
				Eventually(done, 15*time.Second).Should(Receive(&finished))
				Expect(finished.err).ToNot(HaveOccurred())
				before := jobUID()
				losePod()

				var again waited
				Eventually(restartWeb(), 15*time.Second).Should(Receive(&again))
				Expect(again.err).ToNot(HaveOccurred(), "a step whose outcome is recorded errored for want of its pod")
				Expect(again.result.ExitStatus).To(Equal(7))
				Expect(jobUID()).To(Equal(before), "the Job was replaced")
				Expect(recorded()[len(recorded())-1].Kind).To(Equal(executioncontrol.AcknowledgementFinish), "the Run did not retain the node's outcome")
				Expect(events.count("envelope-served")).To(Equal(1), "the command was served again")
				Expect(events.count("node-outcome")).To(Equal(1))
				Expect(fetch("tok-main")).ToNot(Equal(http.StatusOK))
			})

			DescribeTable("leaves the Job unresolved, and kept, when the ledger's outcome cannot be had",
				func(prepare func(), finishCommand bool) {
					pin()
					done := start()
					Expect(fetch("tok-main")).To(Equal(http.StatusOK))
					if finishCommand {
						terminate(7, launcherRecord(7))
						var finished waited
						Eventually(done, 15*time.Second).Should(Receive(&finished))
						Expect(finished.err).ToNot(HaveOccurred())
					}
					before := jobUID()
					finishes := events.count("run-witness-finish")
					losePod()
					prepare()

					again := resumeBriefly()
					Expect(again.err).To(MatchError(ErrExactOutcomeUnresolved))
					Expect(again.result).To(Equal(runtime.ProcessResult{}))
					Expect(jobUID()).To(Equal(before), "the Job was replaced or deleted")
					Expect(events.count("run-witness-finish")).To(Equal(finishes), "an outcome was reported")
					Expect(events.count("envelope-served")).To(Equal(1))
				},
				Entry("the command had not ended: the ledger holds a start and no outcome", func() {}, false),
				Entry("the execution names no node to ask", func() { pinnedNode = nil }, true),
				Entry("the node has been replaced", func() {
					pinnedNode = &runtime.ExecutionNode{Name: "node-1", UID: "another-node-uid"}
				}, true),
			)
		})

		// Two webs run the same step: the other's Job appears after this one
		// looked and before it creates its own. The job runtime's own creation
		// would replace a Job that looks finished -- this one is suspended,
		// with no pod -- and an exact execution's never does.
		It("errors, and leaves the Job as it is, when a Job of the step's name appears while its own is being made", func() {
			job, _, err := container.buildExactStepJob(runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "exit 3"}})
			Expect(err).ToNot(HaveOccurred())
			made, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, job, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			// The lookup that precedes the creation misses it.
			var looked atomic.Bool
			clientset.PrependReactor("get", "jobs", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
				if looked.CompareAndSwap(false, true) {
					return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "batch", Resource: "jobs"}, jobName)
				}
				return false, nil, nil
			})
			deletes := countDeletes(clientset)

			container = newWeb()
			_, err = container.Run(ctx, runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "exit 3"}}, runtime.ProcessIO{Stdin: strings.NewReader("")})
			Expect(err).To(MatchError(ContainSubstring("appeared while an exact execution's Job was being made")))
			Expect(looked.Load()).To(BeTrue())

			left, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, jobName, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred(), "the Job that appeared is gone")
			Expect(left.UID).To(Equal(made.UID), "the Job that appeared was replaced")
			Expect(left.Spec.Suspend).To(Equal(made.Spec.Suspend), "the Job that appeared was unsuspended")
			Expect(deletes.Load()).To(BeZero())
			Expect(fetch("tok-main")).ToNot(Equal(http.StatusOK))
			Expect(recorded()).To(BeEmpty())
		})

		It("unsuspends a Job a web before it made and died before unsuspending", func() {
			job, _, err := container.buildExactStepJob(runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "exit 3"}})
			Expect(err).ToNot(HaveOccurred())
			_, err = clientset.BatchV1().Jobs("test-ns").Create(ctx, job, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			done := restartWeb()
			Eventually(func() bool {
				resumed, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, jobName, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				return resumed.Spec.Suspend != nil && *resumed.Spec.Suspend
			}, 10*time.Second, 50*time.Millisecond).Should(BeFalse(), "the resumed Job is still suspended")
			Eventually(func() int { return fetch("tok-main") }, 10*time.Second, 50*time.Millisecond).Should(Equal(http.StatusOK))
			terminate(0, launcherRecord(0))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
		})

		It("makes the params Secret of a Job a web before it made and died before unsuspending, owned by that Job", func() {
			webParams = []runtime.Param{{Name: "TOKEN", Value: "s3cr3t-$(X)"}}
			container = newWeb()
			job, _, err := container.buildExactStepJob(runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "exit 3"}})
			Expect(err).ToNot(HaveOccurred())
			made, err := clientset.BatchV1().Jobs("test-ns").Create(ctx, job, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			done := restartWeb()
			Eventually(func() bool {
				resumed, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, jobName, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				return resumed.Spec.Suspend != nil && *resumed.Spec.Suspend
			}, 10*time.Second, 50*time.Millisecond).Should(BeFalse(), "the resumed Job is still suspended")
			secret, err := clientset.CoreV1().Secrets("test-ns").Get(ctx, stepEnvSecretName("exact-job-handle"), metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred(), "the resumed Job was unsuspended without its params Secret")
			Expect(secret.Data).To(Equal(map[string][]byte{"p0": []byte("s3cr3t-$(X)")}))
			Expect(secret.OwnerReferences).To(Equal([]metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: jobName, UID: made.UID}}))
			var createdSecret, unsuspended int
			for i, action := range clientset.Actions() {
				if action.GetVerb() == "create" && action.GetResource().Resource == "secrets" {
					createdSecret = i
				}
				if patch, ok := action.(k8stesting.PatchAction); ok && action.GetResource().Resource == "jobs" && strings.Contains(string(patch.GetPatch()), `"suspend":false`) {
					unsuspended = i
				}
			}
			Expect(createdSecret).To(BeNumerically("<", unsuspended), "the Job was unsuspended before its Secret existed")
			Eventually(func() int { return fetch("tok-main") }, 10*time.Second, 50*time.Millisecond).Should(Equal(http.StatusOK))
			terminate(0, launcherRecord(0))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
		})

		It("follows a command a web before it started, on the ledger's replay of its start", func() {
			admitOnly()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			done := restartWeb()
			Consistently(done, 300*time.Millisecond).ShouldNot(Receive(), "a running command was answered without its exit")
			terminate(5, launcherRecord(5))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(5))
			Expect(classify().Acknowledgement.Outcome.ExitCode).To(Equal(5))
			Expect(ordered.distinctStarts()).To(Equal(1))
		})

		It("reports the outcome the node holds without following anything", func() {
			admitOnly()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			_, err := harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementFinish, executioncontrol.ExitOutcome{ExitCode: 4})
			Expect(err).ToNot(HaveOccurred())
			done := restartWeb()
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(4))
			Expect(recorded()[len(recorded())-1].Kind).To(Equal(executioncontrol.AcknowledgementFinish), "the Run did not retain the node's outcome")
		})

		It("leaves unresolved a Job whose start the ledger holds for another process", func() {
			_, err := harness.Client.Admit(ctx, executioncontrol.Envelope{
				ProtocolVersion: executioncontrol.ProtocolVersion, Identity: identity,
				NodeUID: executioncontrol.NodeUID(harnessNodeUID), Capability: "base-capability",
			})
			Expect(err).ToNot(HaveOccurred())
			run()
			_, err = harness.Client.RecordStart(ctx, identity, executioncontrol.PodUID("uid-"+mainPod), "supervisor-v1:/tmp/jb-exact-elsewhere")
			Expect(err).ToNot(HaveOccurred())
			done := restartWeb()
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
			Expect(fetch("tok-main")).ToNot(Equal(http.StatusOK))
			Expect(jobExists()).To(BeTrue())
		})
	})

	// templatePod is the pod the Job controller makes of a Job's template,
	// as the kubelet has it once main runs: every init container done, every
	// native sidecar and main running.
	templatePod := func(n int, job *batchv1.Job) *corev1.Pod {
		pod := runningJobPod(nthJobPod(jobName, n), "node-1")
		pod.Annotations = job.Spec.Template.Annotations
		pod.Spec = *job.Spec.Template.Spec.DeepCopy()
		pod.Spec.NodeName = "node-1"
		for _, init := range pod.Spec.InitContainers {
			status := corev1.ContainerStatus{Name: init.Name, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}
			if init.RestartPolicy != nil && *init.RestartPolicy == corev1.ContainerRestartPolicyAlways {
				status.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
			}
			pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, status)
		}
		return pod
	}

	Describe("with a sidecar", func() {
		var dbLog *closeRecordingBuffer

		BeforeEach(func() {
			dbLog = &closeRecordingBuffer{}
			sidecarLogs = map[string]io.Writer{"db": dbLog}
			webStep = func(spec *runtime.ContainerSpec, _ *Config) {
				spec.Sidecars = []atc.SidecarConfig{{Name: "db", Image: "postgres:16"}}
			}
			container = newWeb()
			podFor = templatePod
		})

		// endMain is main's exit in a pod whose sidecar the kubelet has not
		// stopped yet: the pod is still Running.
		endMain := func(exit int32, message string) {
			followed(mainPod)
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name:  mainContainerName,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exit, Message: message}},
			}}
			_, err = clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{})
			Expect(err).ToNot(HaveOccurred())
		}

		It("records the outcome when the command exits, without waiting for the sidecar to stop", func() {
			done := start()
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(pod.Spec.Containers).To(HaveLen(1), "the sidecar is a container beside main, so the pod never completes")
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))

			endMain(4, launcherRecord(4))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(4))
			closed := classify()
			Expect(closed.Classification).To(Equal(executioncontrol.ClassificationAuthoritativeFinish))
			Expect(closed.Acknowledgement.Outcome.ExitCode).To(Equal(4))
			Expect(jobExists()).To(BeTrue())
		})

		It("streams the sidecar's log to its writer and closes it once the step is over", func() {
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			terminate(0, launcherRecord(0))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())

			Expect(dbLog.String()).To(Equal("fake logs"))
			Expect(dbLog.Closed()).To(BeTrue(), "the sidecar's writer was left open: its last line is never saved")
			Expect(stdout.String()).To(Equal("fake logs"), "the sidecar's log reached the command's")
		})

		It("does not take the sidecar the kubelet killed for a failed init container, and replaces a pod lost before its start", func() {
			done := start()
			followed(mainPod)
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			pod.Status.Phase, pod.Status.Reason = corev1.PodFailed, "Evicted"
			pod.Status.ContainerStatuses = nil
			for i := range pod.Status.InitContainerStatuses {
				if pod.Status.InitContainerStatuses[i].Name == "db" {
					pod.Status.InitContainerStatuses[i].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}}
				}
			}
			_, err = clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{})
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() int { return fetch("tok-2") }, 10*time.Second, 50*time.Millisecond).Should(Equal(http.StatusOK))
			terminatePod(nthJobPod(jobName, 2), 0, launcherRecord(0))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(dbLog.Closed()).To(BeTrue())
		})
	})

	// A capture-selected exact task on a step Job. Its pod ends by itself
	// when the command does, so the capture's seal -- which waits for every
	// container of the producing pod to have terminated -- needs nothing
	// deleted, and nothing is: the pod stays, with its Job, for a web that
	// resumes the step.
	Describe("selected for capture", func() {
		var deletes *atomic.Int32

		BeforeEach(func() {
			webStep = func(spec *runtime.ContainerSpec, config *Config) {
				spec.Outputs = runtime.OutputPaths{"result": "/tmp/build/result"}
				Expect(spec.ExecutionControl.SelectCapture(runtime.DurableOutputCapture{
					Version: runtime.DurableOutputCaptureVersion, Identity: identity, Output: "result",
					SourceControlGrant: "source-control-grant", CaptureDeadline: time.Now().Add(time.Hour),
					Node: "node-1", NodeUID: executioncontrol.NodeUID(harnessNodeUID),
				})).To(Succeed())
				config.ArtifactDaemonResolveCapabilityKey = capKey()
				config.ArtifactHelperImage = "busybox:latest"
				config.ArtifactDaemonPort = 7780
				config.OutputPlaneEnabled = true
			}
			webBackend = func(config Config) StorageBackend { return NewDaemonSetBackend(config, nil, nil, nil) }
			container = newWeb()
			podFor = templatePod
			deletes = countDeletes(clientset)
		})

		// hold is the capture control init's half: it binds the capture's
		// step directory to the pod it runs in before main may start.
		hold := func(pod string) {
			warrant, err := harness.Client.MintGrant(hangar.PurposeControlCapture, "hold", identity)
			Expect(err).ToNot(HaveOccurred())
			_, err = postHold(harness.Endpoint, string(warrant), output.CaptureHoldRequest{
				ProtocolVersion: output.ProtocolVersion, Execution: identity, Output: "result",
				PodUID: executioncontrol.PodUID("uid-" + pod),
			})
			Expect(err).ToNot(HaveOccurred())
		}
		// everyWriterStopped is the question the node's seal asks of the
		// producing pod (outputplane.PodTerminated), asked of the fake API
		// server: the daemon here runs standalone and is told the answer.
		everyWriterStopped := func(name string) bool {
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true
			}
			Expect(err).ToNot(HaveOccurred())
			return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
		}
		seal := func(pod string) (output.CaptureSealResult, error) {
			return harness.Client.Seal(ctx, output.CaptureSealRequest{
				ProtocolVersion: output.ProtocolVersion, Execution: identity, Output: "result",
				PodUID: executioncontrol.PodUID("uid-" + pod),
			})
		}
		// runToOutcome runs the captured task to its recorded outcome.
		runToOutcome := func() {
			done := start()
			hold(mainPod)
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			Expect(everyWriterStopped(mainPod)).To(BeFalse())
			terminate(0, launcherRecord(0))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(BeZero())
		}

		It("carries the capture control init and the step directory on the Job's pod", func() {
			run()
			job, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, jobName, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			var inits []string
			for _, init := range job.Spec.Template.Spec.InitContainers {
				inits = append(inits, init.Name)
			}
			Expect(inits).To(ContainElement(controlInitName))
			Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue(captureStepAnnotation, container.containerSpec.ExecutionControl.Capture.Directory()))
		})

		It("is sealed once its pod has ended by itself, with nothing deleted", func() {
			runToOutcome()

			Expect(classify().Classification).To(Equal(executioncontrol.ClassificationAuthoritativeFinish))
			Expect(deletes.Load()).To(BeZero(), "the web deleted something of a finished captured step")
			Expect(jobExists()).To(BeTrue())
			Expect(everyWriterStopped(mainPod)).To(BeTrue(), "the pod did not end with its command; the seal would wait for its deadline")
			Expect(os.WriteFile(filepath.Join(harness.TerminationsDir, "uid-"+mainPod), nil, 0o600)).To(Succeed())
			Eventually(func() (output.StepMarkerState, error) {
				sealed, err := seal(mainPod)
				return sealed.Marker.State, err
			}, 30*time.Second, 100*time.Millisecond).Should(Equal(output.StepSealed))

			// A web that restarts resumes the Job and reports the node's
			// outcome; the pod that witnessed it is still there.
			resumed := restartWeb()
			var again waited
			Eventually(resumed, 15*time.Second).Should(Receive(&again))
			Expect(again.err).ToNot(HaveOccurred())
			Expect(again.result.ExitStatus).To(BeZero())
			Expect(deletes.Load()).To(BeZero())
		})

		It("reports the outcome from the capture's node when the pod is gone before a web resumes the Job", func() {
			runToOutcome()
			// The pod garbage collector takes the terminal pod.
			Expect(clientset.Tracker().Delete(schema.GroupVersionResource{Version: "v1", Resource: "pods"}, "test-ns", mainPod)).To(Succeed())

			resumed := restartWeb()
			var again waited
			Eventually(resumed, 15*time.Second).Should(Receive(&again))
			Expect(again.err).ToNot(HaveOccurred())
			Expect(again.result.ExitStatus).To(BeZero())
			Expect(jobExists()).To(BeTrue())
		})

		It("asks the node its pod was on whether the source is held, before replacing a pod lost before its start", func() {
			classifier := &heldClassifier{class: captureClassUnmanaged}
			container.captureClass = classifier
			done := start()
			followed(mainPod)
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			pod.Status.Phase, pod.Status.Reason = corev1.PodFailed, "Evicted"
			pod.Status.ContainerStatuses = nil
			_, err = clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{})
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() int { return fetch("tok-2") }, 10*time.Second, 50*time.Millisecond).Should(Equal(http.StatusOK))
			Expect(classifier.nodes).To(Equal([]string{"node-1"}), "the ledger was asked on no node, which production refuses")
			Expect(classifier.asked).To(Equal([]string{container.containerSpec.ExecutionControl.Capture.Directory()}))
			terminatePod(nthJobPod(jobName, 2), 0, launcherRecord(0))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
		})
	})

	Describe("the node asked whether a step's source is held", func() {
		var classifier *heldClassifier

		BeforeEach(func() {
			classifier = &heldClassifier{class: captureClassUnmanaged}
		})

		ask := func(asker *Container) {
			GinkgoHelper()
			asker.config.OutputPlaneEnabled = true
			asker.captureClass = classifier
			Expect(asker.refuseIfCaptureHeld(ctx, "replacing the pod")).To(Succeed())
		}

		// The Job's pod has a name the web did not choose, and for an
		// execution the scheduler places it is the only thing that names the
		// node.
		It("is the node of the Job's pod for an execution the scheduler placed", func() {
			run()
			Expect(boundExecutionNode(container.containerSpec.ExecutionControl)).To(BeNil(), "the fixture bound the execution to a node")
			ask(container)
			Expect(classifier.nodes).To(Equal([]string{"node-1"}), "the ledger was asked on no node, which production refuses")
		})

		It("is the node the Run bound the execution to once the Job's pod is gone", func() {
			pinnedNode = &runtime.ExecutionNode{Name: "node-9", UID: executioncontrol.NodeUID(harnessNodeUID)}
			container = newWeb()
			run()
			ask(container)
			Expect(classifier.nodes).To(Equal([]string{"node-1"}), "a pod that names its node was not believed")

			Expect(clientset.CoreV1().Pods("test-ns").Delete(ctx, mainPod, metav1.DeleteOptions{})).To(Succeed())
			classifier.nodes = nil
			ask(container)
			Expect(classifier.nodes).To(Equal([]string{"node-9"}), "the ledger was asked on no node, which production refuses")
		})

		// fly intercept reaches a step with a handle and no spec, so the
		// capture's step directory is read off the pod: the Job's pod.
		It("is asked about the capture's step directory by an intercept, read from the Job's pod", func() {
			webStep = func(spec *runtime.ContainerSpec, config *Config) {
				spec.Outputs = runtime.OutputPaths{"result": "/tmp/build/result"}
				Expect(spec.ExecutionControl.SelectCapture(runtime.DurableOutputCapture{
					Version: runtime.DurableOutputCaptureVersion, Identity: identity, Output: "result",
					SourceControlGrant: "source-control-grant", CaptureDeadline: time.Now().Add(time.Hour),
					Node: "node-1", NodeUID: executioncontrol.NodeUID(harnessNodeUID),
				})).To(Succeed())
				config.ArtifactDaemonResolveCapabilityKey = capKey()
				config.ArtifactHelperImage = "busybox:latest"
				config.ArtifactDaemonPort = 7780
				config.OutputPlaneEnabled = true
			}
			webBackend = func(config Config) StorageBackend { return NewDaemonSetBackend(config, nil, nil, nil) }
			container = newWeb()
			podFor = templatePod
			run()

			intercept := &Container{
				handle: container.handle, podName: jobName, metadata: container.metadata,
				clientset: clientset, config: container.config, properties: map[string]string{},
				lookedUp: true,
			}
			ask(intercept)
			Expect(classifier.asked).To(Equal([]string{container.containerSpec.ExecutionControl.Capture.Directory()}),
				"the intercept asked about the handle, a sibling of the directory the hold protects")
			Expect(classifier.nodes).To(Equal([]string{"node-1"}))
		})
	})

	Describe("a pod its node took after the start", func() {
		// shutDown is the kubelet's graceful node shutdown ending the pod:
		// Failed, with the shutdown's reason, and main's exit beside the
		// launcher's record when message is set.
		shutDownPod := func(exit int32, message string) {
			GinkgoHelper()
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			pod.Status.Phase, pod.Status.Reason = corev1.PodFailed, "Terminated"
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name:  mainContainerName,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exit, Message: message}},
			}}
			_, err = clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{})
			Expect(err).ToNot(HaveOccurred())
		}
		shutDown := func(exit int32, message string) {
			GinkgoHelper()
			followed(mainPod)
			shutDownPod(exit, message)
		}
		// nodeLost is what every other step reports for such a pod.
		nodeLost := func(err error) {
			GinkgoHelper()
			interruption, interrupted := runtime.InterruptionOf(err)
			Expect(interrupted).To(BeTrue(), "the step's error is not an interruption: %v", err)
			Expect(interruption.Reason).To(Equal(runtime.InterruptionNodeLost))
			Expect(interruption.Pod).To(Equal(mainPod))
			Expect(interruption.CommandStarted).To(BeTrue())
		}
		noExitStatus := func() {
			GinkgoHelper()
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(pod.Annotations).ToNot(HaveKey(exitStatusAnnotationKey), "an interrupted step left an exit status to be answered from")
		}

		DescribeTable("records the stopped command's exit and reports the interruption, never a failure of the command's own",
			func(mainExit int32, recordedExit int) {
				done := start()
				Expect(fetch("tok-main")).To(Equal(http.StatusOK))
				shutDown(mainExit, stoppedRecord(int(mainExit)))
				var finished waited
				Eventually(done, 15*time.Second).Should(Receive(&finished))
				nodeLost(finished.err)
				Expect(errors.Is(finished.err, ErrExactOutcomeUnresolved)).To(BeFalse(), "a recorded outcome was reported unresolved: %v", finished.err)

				closed := classify()
				Expect(closedOutcome(closed)).To(BeTrue(), "the execution was left open: %s", closed.Classification)
				Expect(closed.Acknowledgement.Outcome.ExitCode).To(Equal(recordedExit))
				Expect(recorded()[len(recorded())-1].Kind).To(Equal(executioncontrol.AcknowledgementFinish), "the Run did not retain the outcome")
				noExitStatus()
				Expect(jobExists()).To(BeTrue())
			},
			Entry("the signal ended the command", int32(143), 143),
			Entry("the command trapped the signal and exited 0", int32(0), 143),
			Entry("the command trapped the signal and failed by itself", int32(3), 3),
		)

		// The launcher's stopped_by is the proof the command was killed. The
		// pod's phase and the command's exit are not: a command that traps
		// the signal and exits 0 leaves its pod Succeeded, and one that exits
		// 3 leaves an exit that is no signal's.
		DescribeTable("reads a pod whose launcher forwarded a signal as killed, whatever its phase and its command's exit",
			func(mainExit int32, phase corev1.PodPhase, take func(*corev1.Pod), reason runtime.InterruptionReason, recordedExit int) {
				done := start()
				Expect(fetch("tok-main")).To(Equal(http.StatusOK))
				followed(mainPod)
				pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				pod.Status.Phase = phase
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
					Name:  mainContainerName,
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: mainExit, Message: stoppedRecord(int(mainExit))}},
				}}
				take(pod)
				_, err = clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{})
				Expect(err).ToNot(HaveOccurred())

				var finished waited
				Eventually(done, 15*time.Second).Should(Receive(&finished))
				interruption, interrupted := runtime.InterruptionOf(finished.err)
				Expect(interrupted).To(BeTrue(), "the step's error is not an interruption: %v", finished.err)
				Expect(interruption.Reason).To(Equal(reason))
				Expect(interruption.CommandStarted).To(BeTrue())
				closed := classify()
				Expect(closedOutcome(closed)).To(BeTrue(), "the execution was left open: %s", closed.Classification)
				Expect(closed.Acknowledgement.Outcome.ExitCode).To(Equal(recordedExit))
				noExitStatus()
			},
			Entry("evicted, the command exited 0, the pod Succeeded", int32(0), corev1.PodSucceeded,
				func(pod *corev1.Pod) { pod.Status.Reason = "Evicted" }, runtime.InterruptionEvicted, 143),
			Entry("evicted, the command exited 0, the pod still Running", int32(0), corev1.PodRunning,
				func(pod *corev1.Pod) {
					pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "EvictionByEvictionAPI"}}
				}, runtime.InterruptionEvicted, 143),
			Entry("deleted, the command exited 0, the pod Succeeded", int32(0), corev1.PodSucceeded,
				func(pod *corev1.Pod) {
					now := metav1.Now()
					pod.DeletionTimestamp, pod.Finalizers = &now, []string{"test/held"}
				}, runtime.InterruptionPodDeleted, 143),
			// Signalled, then exited by its own code: still an interruption.
			// Nothing tells a handler that exits 3 from a failure that
			// followed the signal, and the command was being stopped.
			Entry("evicted, the command exited 3, the pod still Running", int32(3), corev1.PodRunning,
				func(pod *corev1.Pod) {
					pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "EvictionByEvictionAPI"}}
				}, runtime.InterruptionEvicted, 3),
			Entry("preempted by notice, the command exited 0, the pod Succeeded", int32(0), corev1.PodSucceeded,
				func(pod *corev1.Pod) {
					if pod.Annotations == nil {
						pod.Annotations = map[string]string{}
					}
					pod.Annotations[preemptionAnnotation] = "true"
				}, runtime.InterruptionPreempted, 143),
		)

		It("reports the recorded exit of a command stopped with no sign on its pod of what took it", func() {
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			// A Run's cancellation from another web cuts the pod's deadline:
			// that is a stop, not an interruption.
			terminate(143, stoppedRecord(143))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(143))
		})

		It("reports the result of a command that had ended by itself before its pod was taken", func() {
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			// A finish that happened is not thrown away for an interruption
			// nothing can repeat: the launcher forwarded no signal.
			shutDown(0, launcherRecord(0))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(0))
			Expect(classify().Acknowledgement.Outcome.ExitCode).To(Equal(0))
		})

		It("leaves the outcome unresolved, and still reports the interruption, when the launcher left no record", func() {
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			shutDown(137, "")
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
			nodeLost(finished.err)
			Expect(finished.err).ToNot(MatchError(context.DeadlineExceeded))
			Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
			Expect(jobExists()).To(BeTrue(), "the Job of a started execution with no outcome was deleted")
		})

		It("leaves the outcome unresolved, and still reports the interruption, when the pod went with its node", func() {
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			followed(mainPod)
			Expect(clientset.CoreV1().Pods("test-ns").Delete(ctx, mainPod, metav1.DeleteOptions{})).To(Succeed())
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
			interruption, interrupted := runtime.InterruptionOf(finished.err)
			Expect(interrupted).To(BeTrue(), "the step's error is not an interruption: %v", finished.err)
			Expect(interruption.Reason).To(Equal(runtime.InterruptionPodDeleted))
			Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
			Expect(jobExists()).To(BeTrue())
		})

		It("is reported the same by a web that resumes the Job, while its pod is there and once it is gone", func() {
			pinnedNode = &runtime.ExecutionNode{Name: "node-1", UID: executioncontrol.NodeUID(harnessNodeUID)}
			container = newWeb()
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			shutDown(143, stoppedRecord(143))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			nodeLost(finished.err)

			var again waited
			Eventually(restartWeb(), 15*time.Second).Should(Receive(&again))
			nodeLost(again.err)
			noExitStatus()
			Expect(events.count("node-outcome")).To(Equal(1), "the outcome was recorded a second time")

			// The pod is what showed the command was stopped with it, and the
			// pod may go; the Job is kept, and carries what the pod showed.
			Expect(clientset.CoreV1().Pods("test-ns").Delete(ctx, mainPod, metav1.DeleteOptions{})).To(Succeed())
			var last waited
			Eventually(restartWeb(), 15*time.Second).Should(Receive(&last))
			nodeLost(last.err)
			Expect(events.count("node-outcome")).To(Equal(1), "the outcome was recorded a second time")
		})

		It("still records the outcome and reports the interruption when the note on the Job cannot be written, and a later web then has the exit alone", func() {
			pinnedNode = &runtime.ExecutionNode{Name: "node-1", UID: executioncontrol.NodeUID(harnessNodeUID)}
			container = newWeb()
			clientset.PrependReactor("patch", "jobs", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
				if strings.Contains(string(action.(k8stesting.PatchAction).GetPatch()), "interruption") {
					return true, nil, apierrors.NewServiceUnavailable("the API server is away")
				}
				return false, nil, nil
			})
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			shutDown(143, stoppedRecord(143))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			nodeLost(finished.err)
			Expect(closedOutcome(classify())).To(BeTrue())

			Expect(clientset.CoreV1().Pods("test-ns").Delete(ctx, mainPod, metav1.DeleteOptions{})).To(Succeed())
			var last waited
			Eventually(restartWeb(), 15*time.Second).Should(Receive(&last))
			Expect(last.err).ToNot(HaveOccurred())
			Expect(last.result.ExitStatus).To(Equal(143))
		})

		It("notes the interruption only on the Job of the execution it stopped", func() {
			err := noteInterruptionOnJob(ctx, clientset, "test-ns", "no-such-job", "uid", runtime.Interruption{Reason: runtime.InterruptionNodeLost})
			Expect(err).To(HaveOccurred())
			run()
			Expect(noteInterruptionOnJob(ctx, clientset, "test-ns", jobName, "another-uid", runtime.Interruption{Reason: runtime.InterruptionNodeLost})).ToNot(Succeed())
			job, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, jobName, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(job.Annotations).ToNot(HaveKey(interruptionAnnotationKey))
		})

		It("reports its own stop, not an interruption, for a step that was aborted as its node went", func() {
			waitCtx, abort := context.WithCancel(ctx)
			defer abort()
			_, done := startWith(waitCtx)
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			abort()
			Eventually(func() *int64 {
				pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				return pod.Spec.ActiveDeadlineSeconds
			}, 10*time.Second, 20*time.Millisecond).ShouldNot(BeNil())
			shutDown(143, stoppedRecord(143))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			_, interrupted := runtime.InterruptionOf(finished.err)
			Expect(interrupted).To(BeFalse(), "an aborted step reported an interruption: %v", finished.err)
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(143))
		})

		It("hands a get no answer and reports the interruption", func() {
			setUp(db.ContainerTypeGet)
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			shutDown(0, stoppedRecord(0))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			nodeLost(finished.err)
			Expect(stdout.String()).To(BeEmpty(), "an interrupted get was handed an answer")
			Expect(classify().Acknowledgement.Outcome.ExitCode).To(Equal(143))
		})
	})

	Describe("a pod lost before its start", func() {
		evict := func(name string) {
			followed(name)
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, name, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			pod.Status.Phase, pod.Status.Reason = corev1.PodFailed, "Evicted"
			pod.Status.ContainerStatuses = nil
			_, err = clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{})
			Expect(err).ToNot(HaveOccurred())
		}

		It("is replaced once, and the replacement's pod starts the command", func() {
			done := start()
			evict(mainPod)
			Eventually(func() int { return fetch("tok-2") }, 10*time.Second, 50*time.Millisecond).Should(Equal(http.StatusOK))
			Expect(recorded()[0].ProcessIdentity).To(Equal(executioncontrol.ProcessIdentity("job-v1:uid-" + jobName + "-2")))
			terminatePod(nthJobPod(jobName, 2), 0, launcherRecord(0))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
		})

		It("is not replaced a second time", func() {
			done := start()
			evict(mainPod)
			Eventually(func() error {
				_, err := clientset.CoreV1().Pods("test-ns").Get(ctx, nthJobPod(jobName, 2), metav1.GetOptions{})
				return err
			}, 10*time.Second).Should(Succeed())
			evict(nthJobPod(jobName, 2))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).To(HaveOccurred())
			_, err := clientset.CoreV1().Pods("test-ns").Get(ctx, nthJobPod(jobName, 3), metav1.GetOptions{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "a third Job was made")
			Expect(classify().Classification).To(Equal(executioncontrol.ClassificationNeverStarted))
		})

		It("is never replaced once the node holds a start, even one the web never heard", func() {
			done := start()
			// Nothing in this web's memory says the command started; only the
			// node's classification can stop the replacement.
			loseTheStartAnswer()
			evict(mainPod)
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
			_, err := clientset.CoreV1().Pods("test-ns").Get(ctx, nthJobPod(jobName, 2), metav1.GetOptions{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "a started command's pod was replaced")
			Expect(jobExists()).To(BeTrue())
		})

		It("is not replaced while a capture holds its source", func() {
			container.config.OutputPlaneEnabled = true
			container.captureClass = &heldClassifier{class: captureClassHeld}
			done := start()
			evict(mainPod)
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).To(HaveOccurred())
			_, err := clientset.CoreV1().Pods("test-ns").Get(ctx, nthJobPod(jobName, 2), metav1.GetOptions{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "a capture-held step got a new pod")
		})
	})

	Describe("a pod its node cannot take", func() {
		var (
			other     *outputDaemonHarness
			relocated []([]string)
			refuse    error
		)
		const otherNodeUID = "harness-node-2"

		BeforeEach(func() {
			previousGrace := relocationGrace
			relocationGrace = 100 * time.Millisecond
			DeferCleanup(func() { relocationGrace = previousGrace })

			started, err := startOutputDaemonForNode(true, otherNodeUID)
			Expect(err).ToNot(HaveOccurred())
			other = started
			DeferCleanup(other.Stop)
			_, err = clientset.CoreV1().Nodes().Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2", UID: otherNodeUID}}, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			// Pinned to node-1, where the scheduler cannot place it; a move
			// lands it on node-2, which takes it.
			container.containerSpec.ExecutionControl.Node = &runtime.ExecutionNode{Name: "node-1", UID: harnessNodeUID}
			container.outputControls = nodeControls{"node-1": ordered, "node-2": other.Client}
			podFor = func(n int, job *batchv1.Job) *corev1.Pod {
				if n == 1 {
					return unschedulableJobPod(nthJobPod(jobName, 1))
				}
				return runningJobPod(nthJobPod(jobName, n), "node-2")
			}
			relocated, refuse = nil, nil
			container.relocate = func(_ context.Context, exclude []string) (runtime.ContainerSpec, error) {
				relocated = append(relocated, exclude)
				if refuse != nil {
					return runtime.ContainerSpec{}, refuse
				}
				spec := container.containerSpec
				control := *spec.ExecutionControl
				control.Node = &runtime.ExecutionNode{Name: "node-2", UID: otherNodeUID}
				control.Endpoint = other.Endpoint
				spec.ExecutionControl = &control
				return spec, nil
			}
		})

		It("moves the step to another node before anything starts, and starts it there", func() {
			process := run()
			done := make(chan waited, 1)
			go func() {
				defer GinkgoRecover()
				result, err := process.Wait(ctx)
				done <- waited{result, err}
			}()
			Eventually(func() int { return fetch("tok-2") }, 10*time.Second, 50*time.Millisecond).Should(Equal(http.StatusOK))
			Expect(relocated).To(HaveLen(1))
			Expect(classify().Classification).To(Equal(executioncontrol.ClassificationNeverStarted), "the old node holds a start")
			moved, err := other.Client.Classify(ctx, identity)
			Expect(err).ToNot(HaveOccurred())
			Expect(moved.Classification).To(Equal(executioncontrol.ClassificationExecuting))

			terminatePod(nthJobPod(jobName, 2), 0, launcherRecord(0))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
		})

		It("puts a refused move back where it was and spends the relocations", func() {
			refuse = errors.New("no other node fits")
			podFor = func(n int, job *batchv1.Job) *corev1.Pod { return unschedulableJobPod(nthJobPod(jobName, n)) }
			process := run()
			done := make(chan waited, 1)
			go func() {
				defer GinkgoRecover()
				result, err := process.Wait(ctx)
				done <- waited{result, err}
			}()
			Eventually(func() error {
				_, err := clientset.CoreV1().Pods("test-ns").Get(ctx, nthJobPod(jobName, 2), metav1.GetOptions{})
				return err
			}, 10*time.Second).Should(Succeed(), "the refused move did not put the Job back")
			Consistently(func() int { return len(relocated) }, 500*time.Millisecond).Should(Equal(1), "a spent relocation was tried again")

			// The node frees up: the Job put back is scheduled where it was
			// admitted, and starts there.
			back, err := clientset.CoreV1().Pods("test-ns").Get(ctx, nthJobPod(jobName, 2), metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			scheduled := runningJobPod(back.Name, "node-1")
			back.Spec.NodeName, back.Status = scheduled.Spec.NodeName, scheduled.Status
			_, err = clientset.CoreV1().Pods("test-ns").Update(ctx, back, metav1.UpdateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Eventually(func() int { return fetch("tok-2") }, 10*time.Second, 50*time.Millisecond).Should(Equal(http.StatusOK))
			terminatePod(back.Name, 0, launcherRecord(0))
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(classify().Classification.Authoritative()).To(BeTrue())
		})

		It("does not move a pod that was bound and admitted", func() {
			podFor = func(n int, job *batchv1.Job) *corev1.Pod { return runningJobPod(nthJobPod(jobName, n), "node-1") }
			process := run()
			process.exact.admit(ctx, mainPod)
			Expect(process.exact.awaitAdmission(ctx)).To(Succeed())
			before, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, jobName, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())

			Expect(process.relocateExactJob(ctx)).To(Succeed())
			Expect(relocated).To(BeEmpty(), "an admitted pod's execution was moved")
			Expect(process.relocationSpent).To(BeTrue())
			after, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, jobName, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(after.UID).To(Equal(before.UID))
			Expect(fetch("tok-main")).To(Equal(http.StatusOK), "the admitted pod's gate was shut")
		})
	})

	// A check, get or put: the exec runtime's exact resource command
	// (exact_resource_journal_test.go), as a step Job. What the resource
	// session's journal did in the Pod -- the exit, the stdout, the claim of
	// the start -- is here main's terminated status with the launcher's
	// record, the answer directory, and the start gate. Scenarios of that file
	// with nothing to port: the journal locator (the start names
	// job-v1:<Job UID> for every kind), and the closed exec stream reaching
	// the command (there is no exec stream; the launcher's --stdout-file is
	// launcher_test.go's).
	Describe("running a check, get or put", func() {
		finish := func(done <-chan waited) waited {
			GinkgoHelper()
			var finished waited
			Eventually(done, 15*time.Second).Should(Receive(&finished))
			return finished
		}
		exitStatus := func() (string, bool) {
			properties, err := container.Properties()
			Expect(err).ToNot(HaveOccurred())
			status, ok := properties[exitStatusPropertyName]
			return status, ok
		}
		recordOutcome := func(exit int) {
			GinkgoHelper()
			_, err := harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementFinish, executioncontrol.ExitOutcome{ExitCode: exit})
			Expect(err).ToNot(HaveOccurred())
		}

		BeforeEach(func() {
			setUp(db.ContainerTypeGet)
			budget, backoff := exactAnswerReadBudget, exactAnswerReadBackoff
			exactAnswerReadBudget, exactAnswerReadBackoff = 2*time.Second, 10*time.Millisecond
			DeferCleanup(func() { exactAnswerReadBudget, exactAnswerReadBackoff = budget, backoff })
		})

		DescribeTable("runs as a step Job: its log is the step's stderr, and its answer the step's stdout once the outcome is recorded",
			func(kind db.ContainerType) {
				setUp(kind)
				done := start()
				job, err := clientset.BatchV1().Jobs("test-ns").Get(ctx, jobName, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(job.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--stdout-file=/jb/answer/stdout"),
					"the launcher does not send the command's stdout to the answer directory")

				Expect(fetch("tok-main")).To(Equal(http.StatusOK))
				Expect(recorded()).To(HaveLen(1))
				Expect(recorded()[0].ProcessIdentity).To(Equal(executioncontrol.ProcessIdentity("job-v1:uid-"+jobName)),
					"the start does not name the step Job, as a task's does")
				// The answer is not the step's while the command runs.
				Consistently(stdout.String, 200*time.Millisecond).Should(BeEmpty())
				Expect(answers.reads()).To(BeZero())

				terminate(0, launcherRecord(0))
				finished := finish(done)
				Expect(finished.err).ToNot(HaveOccurred())
				Expect(finished.result.ExitStatus).To(BeZero())
				Expect(events.all()).To(Equal([]string{
					"node-start", "run-witness-start", "envelope-served", "node-outcome", "run-witness-finish", "answer-read",
				}), "the answer was read before the outcome was the node's and the Run's")
				Expect(stdout.String()).To(Equal(resourceAnswer))
				Expect(stderr.String()).To(ContainSubstring("fake logs"), "main's log, the command's stderr, is not on the step's stderr")
				Expect(answers.reads()).To(Equal(1))
				status, _ := exitStatus()
				Expect(status).To(Equal("0"))
			},
			Entry("check", db.ContainerTypeCheck),
			Entry("get", db.ContainerTypeGet),
			Entry("put", db.ContainerTypePut),
		)

		It("serves a launcher's retry on the one start and refuses another pod, as it does for a task", func() {
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			Expect(fetch("tok-other")).To(Equal(http.StatusConflict))
			Expect(ordered.distinctStarts()).To(Equal(1))
			Expect(recorded()).To(HaveLen(1))

			terminate(0, launcherRecord(0))
			Expect(finish(done).err).ToNot(HaveOccurred())
		})

		// The outcome is durable and the read idempotent: an artifact daemon
		// that is restarting does not error a step whose command succeeded.
		It("asks again for an answer the artifact daemon failed to serve, and hands it over once", func() {
			answers.failNext(2)
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			terminate(0, launcherRecord(0))
			finished := finish(done)
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(BeZero())
			Expect(stdout.String()).To(Equal(resourceAnswer))
			Expect(events.count("answer-read-failed")).To(Equal(2))
			Expect(answers.reads()).To(Equal(1))
			Expect(events.count("node-outcome")).To(Equal(1), "the outcome was recorded again for a repeated read")
		})

		It("errors the step once the answer has not been served for the whole of its budget", func() {
			exactAnswerReadBudget = 200 * time.Millisecond
			answers.failNext(1 << 20)
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			terminate(0, launcherRecord(0))
			finished := finish(done)
			Expect(finished.err).To(MatchError(errExactAnswerUnread))
			Expect(finished.err).ToNot(MatchError(ErrExactOutcomeUnresolved))
			Expect(events.count("answer-read-failed")).To(BeNumerically(">", 1), "the answer was asked for once")
			Expect(stdout.String()).To(BeEmpty())
			Expect(classify().Acknowledgement.Outcome.ExitCode).To(BeZero())
		})

		// The step's stdout is the resource protocol's one JSON document:
		// half of one is worse than none.
		It("hands the step nothing of an answer that broke off partway", func() {
			exactAnswerReadBudget = 200 * time.Millisecond
			answers.cutAnswers()
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			terminate(0, launcherRecord(0))
			finished := finish(done)
			Expect(finished.err).To(MatchError(errExactAnswerUnread))
			Expect(events.count("answer-read-cut")).To(BeNumerically(">", 1), "a cut answer was not asked for again")
			Expect(stdout.String()).To(BeEmpty(), "part of an answer reached the step's stdout")
		})

		It("hands a step that is not an exact execution nothing of an answer that broke off partway, either", func() {
			answers.cutAnswers()
			out := &lockedBuffer{}
			process := &jobProcess{answer: true, storageBackend: answers.backend(clientset),
				container: &Container{handle: "exact-job-handle"}, processIO: runtime.ProcessIO{Stdout: out}}
			Expect(process.exposeAnswer(ctx, "node-1", 0)).To(HaveOccurred())
			Expect(out.String()).To(BeEmpty(), "part of an answer reached the step's stdout")
			Expect(events.count("answer-read-cut")).To(Equal(1), "the job runtime's own read was repeated")
		})

		It("reads no answer for a command that failed", func() {
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			terminate(3, launcherRecord(3))
			finished := finish(done)
			Expect(finished.err).ToNot(HaveOccurred())
			Expect(finished.result.ExitStatus).To(Equal(3))
			Expect(classify().Acknowledgement.Outcome.ExitCode).To(Equal(3))
			Expect(stdout.String()).To(BeEmpty())
			Expect(answers.reads()).To(BeZero(), "a failed command's answer was read: the resource protocol parses none")
		})

		// The outcome is the node's and the Run's; only the answer is missing.
		// The exec runtime errors the step there, when it cannot read the
		// journaled answer of a recorded outcome (exposeJournaledAnswer), and
		// leaves the outcome as recorded. So does this: neither failed nor
		// unresolved, no exit status left for Attach, nothing run again.
		// Nothing asks again for that step; a web that restarts before its
		// error is saved comes back to the container, and its Run reads the
		// ledger and the answer.
		It("errors the step and keeps its recorded outcome when the answer cannot be read, and a web that resumes the Job after is handed it", func() {
			answers.lose()
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			terminate(0, launcherRecord(0))
			finished := finish(done)
			Expect(finished.err).To(MatchError(errExactAnswerUnread))
			Expect(finished.err).ToNot(MatchError(ErrExactOutcomeUnresolved), "a recorded outcome reported as unresolved")
			Expect(finished.result).To(Equal(runtime.ProcessResult{}))
			Expect(stdout.String()).To(BeEmpty())
			closed := classify()
			Expect(closed.Classification).To(Equal(executioncontrol.ClassificationAuthoritativeFinish))
			Expect(closed.Acknowledgement.Outcome.ExitCode).To(BeZero())
			Expect(recorded()[len(recorded())-1].Kind).To(Equal(executioncontrol.AcknowledgementFinish), "the Run did not retain the outcome")
			_, exited := exitStatus()
			Expect(exited).To(BeFalse(), "an exit status stands for a get whose answer was never delivered")
			Expect(jobExists()).To(BeTrue())
			before := jobUID()

			answers.hold(resourceAnswer)
			again := finish(restartWeb())
			Expect(again.err).ToNot(HaveOccurred())
			Expect(again.result.ExitStatus).To(BeZero())
			Expect(stdout.String()).To(Equal(resourceAnswer))
			Expect(jobUID()).To(Equal(before), "the Job was replaced")
			Expect(ordered.distinctStarts()).To(Equal(1))
			Expect(events.count("envelope-served")).To(Equal(1), "the command was served again")
			Expect(events.count("node-outcome")).To(Equal(1))
		})

		// The pod was evicted as its command succeeded. What the pod recorded is the
		// outcome, and an answer that cannot be read then is the same closed
		// error as on any other path, not an unresolved outcome.
		It("reports a failed pod's recorded outcome as closed, not unresolved, when only its answer cannot be read", func() {
			answers.lose()
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			followed(mainPod)
			pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			pod.Status.Phase, pod.Status.Reason = corev1.PodFailed, "Evicted"
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name:  mainContainerName,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: launcherRecord(0)}},
			}}
			_, err = clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{})
			Expect(err).ToNot(HaveOccurred())

			finished := finish(done)
			Expect(finished.err).To(MatchError(errExactAnswerUnread))
			Expect(finished.err).ToNot(MatchError(ErrExactOutcomeUnresolved), "a recorded outcome reported as unresolved")
			Expect(classify().Acknowledgement.Outcome.ExitCode).To(BeZero())
		})

		Describe("after a web restart", func() {
			It("follows a command a web before it started, and hands over its answer", func() {
				admitOnly()
				Expect(fetch("tok-main")).To(Equal(http.StatusOK))
				done := restartWeb()
				Consistently(done, 300*time.Millisecond).ShouldNot(Receive(), "a running command was answered without its exit")
				Expect(answers.reads()).To(BeZero())
				terminate(0, launcherRecord(0))
				finished := finish(done)
				Expect(finished.err).ToNot(HaveOccurred())
				Expect(finished.result.ExitStatus).To(BeZero())
				Expect(stdout.String()).To(Equal(resourceAnswer), "a resumed get lost its version")
				Expect(answers.reads()).To(Equal(1))
				Expect(ordered.distinctStarts()).To(Equal(1))
			})

			DescribeTable("reports the outcome the node holds without following anything, with the answer of a command that succeeded",
				func(exit int, answer string) {
					admitOnly()
					Expect(fetch("tok-main")).To(Equal(http.StatusOK))
					recordOutcome(exit)
					finished := finish(restartWeb())
					Expect(finished.err).ToNot(HaveOccurred())
					Expect(finished.result.ExitStatus).To(Equal(exit))
					Expect(stdout.String()).To(Equal(answer))
					Expect(recorded()[len(recorded())-1].Kind).To(Equal(executioncontrol.AcknowledgementFinish), "the Run did not retain the node's outcome")
					Expect(events.count("envelope-served")).To(Equal(1), "the command was served again")
				},
				Entry("a get that succeeded", 0, resourceAnswer),
				Entry("a get that failed", 3, ""),
			)

			// The ledger has the outcome and the answer directory is gone (the
			// node's artifact daemon lost it, or the step directory was swept): the
			// step errors, as on the exec runtime, and nothing is rewritten.
			It("errors the step when the node holds the outcome and the answer is gone", func() {
				admitOnly()
				Expect(fetch("tok-main")).To(Equal(http.StatusOK))
				recordOutcome(0)
				before := classify()
				answers.lose()

				finished := finish(restartWeb())
				Expect(finished.err).To(MatchError(errExactAnswerUnread))
				Expect(finished.err).ToNot(MatchError(ErrExactOutcomeUnresolved))
				Expect(finished.result).To(Equal(runtime.ProcessResult{}))
				Expect(stdout.String()).To(BeEmpty())
				Expect(classify()).To(Equal(before), "the ledger changed")
				_, exited := exitStatus()
				Expect(exited).To(BeFalse())
				Expect(jobExists()).To(BeTrue())
				Expect(events.count("envelope-served")).To(Equal(1))
			})

			It("reports a get's outcome and answer from the ledger and the answer directory when its pod is gone", func() {
				pinnedNode = &runtime.ExecutionNode{Name: "node-1", UID: executioncontrol.NodeUID(harnessNodeUID)}
				container = newWeb()
				done := start()
				Expect(fetch("tok-main")).To(Equal(http.StatusOK))
				terminate(0, launcherRecord(0))
				Expect(finish(done).err).ToNot(HaveOccurred())
				before := jobUID()
				Expect(clientset.CoreV1().Pods("test-ns").Delete(ctx, mainPod, metav1.DeleteOptions{})).To(Succeed())

				again := finish(restartWeb())
				Expect(again.err).ToNot(HaveOccurred())
				Expect(again.result.ExitStatus).To(BeZero())
				Expect(stdout.String()).To(Equal(resourceAnswer), "a get whose pod is gone lost its version")
				Expect(jobUID()).To(Equal(before))
				Expect(events.count("envelope-served")).To(Equal(1))
			})

			// A get's or put's step attaches before it runs. An exit status
			// alone would answer it with no version, so Attach never does:
			// Run resumes the Job and the ledger's outcome comes with the
			// answer.
			It("never answers a finished get from its exit status alone: Run resumes its Job and brings the answer", func() {
				done := start()
				Expect(fetch("tok-main")).To(Equal(http.StatusOK))
				terminate(0, launcherRecord(0))
				Expect(finish(done).err).ToNot(HaveOccurred())
				before := jobUID()

				// The same web, its container holding the exit status.
				_, err := container.Attach(ctx, "exact-job-handle", runtime.ProcessIO{})
				Expect(err).To(HaveOccurred(), "a get was answered from the exit status in memory, with no answer")

				// A new web: the exit status is on the pod.
				pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(pod.Annotations).To(HaveKeyWithValue(exitStatusAnnotationKey, "0"))
				container = newWeb()
				_, err = container.Attach(ctx, "exact-job-handle", runtime.ProcessIO{})
				Expect(err).To(HaveOccurred(), "a get was answered from the pod's exit status, with no answer")

				again := finish(restartWeb())
				Expect(again.err).ToNot(HaveOccurred())
				Expect(again.result.ExitStatus).To(BeZero())
				Expect(stdout.String()).To(Equal(resourceAnswer))
				Expect(jobUID()).To(Equal(before))
				Expect(events.count("envelope-served")).To(Equal(1))
			})
		})

		// A check's container is its build's and its plan's alone, and so is
		// its execution: a second Run on that container is the same execution
		// again, not another check. The non-exact job runtime replaces a
		// finished Job for a repeated check (createStepJob); an exact one is
		// never replaced. The ledger answers, with the answer directory's
		// answer, as the exec runtime answers a second Run from the ledger
		// and the journal.
		It("answers a second Run on a check's container from the ledger and the answer directory, its Job neither replaced nor run again", func() {
			setUp(db.ContainerTypeCheck)
			done := start()
			Expect(fetch("tok-main")).To(Equal(http.StatusOK))
			terminate(0, launcherRecord(0))
			Expect(finish(done).err).ToNot(HaveOccurred())
			before := jobUID()

			process := run()
			Expect(process.exact.reattached).To(BeTrue(), "the finished Job was replaced rather than resumed")
			result, err := process.Wait(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.ExitStatus).To(BeZero())
			Expect(stdout.String()).To(Equal(resourceAnswer))
			Expect(jobUID()).To(Equal(before), "the Job was replaced")
			Expect(ordered.distinctStarts()).To(Equal(1))
			Expect(events.count("envelope-served")).To(Equal(1), "the check ran again")
			Expect(events.count("node-outcome")).To(Equal(1))
			Expect(fetch("tok-main")).ToNot(Equal(http.StatusOK))
		})

		Describe("an undelivered start", func() {
			// The exec runtime closes an undelivered resource start as 130 (the
			// cancellation marker's exit), a task's as 143. One definition
			// serves both runtimes (exactStoppedExit); here the pod's answer
			// directory says which kind it ran.
			DescribeTable("is closed with the resource command's stopped exit by the step's own Wait, and a web that resumes the Job after reports the same result",
				func(kind db.ContainerType) {
					setUp(kind)
					done := start()
					witnessMu.Lock()
					failStartWitnesses = 1
					witnessMu.Unlock()
					Expect(fetch("tok-main")).To(Equal(http.StatusServiceUnavailable))
					terminate(125, neverReceivedRecord(125))

					finished := finish(done)
					Expect(finished.err).ToNot(HaveOccurred())
					Expect(finished.result).To(Equal(runtime.ProcessResult{ExitStatus: 130}))
					Expect(stderr.String()).To(ContainSubstring("the command never ran"))
					closed := classify()
					Expect(closed.Classification).To(Equal(executioncontrol.ClassificationAuthoritativeFinish))
					Expect(closed.Acknowledgement.Outcome.ExitCode).To(Equal(130))
					Expect(closed.Acknowledgement.Outcome.ExitCode).To(Equal(exactStoppedExit(true)))

					again := finish(restartWeb())
					Expect(again.err).ToNot(HaveOccurred())
					Expect(again.result).To(Equal(finished.result), "a web that resumed the Job reported the closed start differently")
					Expect(events.all()).ToNot(ContainElement("envelope-served"))
					Expect(answers.reads()).To(BeZero())
				},
				Entry("check", db.ContainerTypeCheck),
				Entry("get", db.ContainerTypeGet),
				Entry("put", db.ContainerTypePut),
			)

			It("is closed with the resource command's stopped exit by a Run's cancellation, and a resumed web reports it and serves nothing", func() {
				waitCtx, abort := context.WithCancel(ctx)
				defer abort()
				_, done := startWith(waitCtx)
				loseTheStartAnswer()
				abort()
				finished := finish(done)
				Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
				Expect(finished.err).To(MatchError(context.Canceled))

				source := outputSource()
				start, err := source.ExecutionStart(ctx, "node-1", harnessNodeUID, identity)
				Expect(err).ToNot(HaveOccurred())
				_, err = source.RecoverExecutionOutcome(ctx, "node-1", start)
				Expect(err).To(MatchError(output.ErrUnresolved), "an undelivered start was closed by a read")
				Expect(source.InterruptExecution(ctx, "node-1", start)).To(Succeed())
				Eventually(func() *int64 {
					pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
					Expect(err).ToNot(HaveOccurred())
					return pod.Spec.ActiveDeadlineSeconds
				}, 10*time.Second, 20*time.Millisecond).ShouldNot(BeNil())
				// The pod's stop ended the launcher while it still asked.
				endPod(mainPod, 143, neverReceivedRecord(143))

				recovered, err := source.RecoverExecutionOutcome(ctx, "node-1", start)
				Expect(err).ToNot(HaveOccurred())
				Expect(recovered.Classification).To(Equal(executioncontrol.ClassificationAuthoritativeFinish))
				Expect(recovered.Acknowledgement.Outcome.ExitCode).To(Equal(130))

				again := finish(restartWeb())
				Expect(again.err).ToNot(HaveOccurred())
				Expect(again.result.ExitStatus).To(Equal(130))
				Expect(fetch("tok-main")).ToNot(Equal(http.StatusOK))
				Expect(events.all()).ToNot(ContainElement("envelope-served"))
				Expect(answers.reads()).To(BeZero())
				Expect(ordered.distinctStarts()).To(Equal(1))
			})
		})

		Describe("stopping", func() {
			// The exec runtime's resource step reports its context's error
			// and no exit once it is cancelled, whatever its command made of
			// the stop; the outcome is recorded all the same.
			It("stops an aborted get through the node and the pod's deadline, records how it ended, and reports the step's cancellation", func() {
				waitCtx, abort := context.WithCancel(ctx)
				defer abort()
				_, done := startWith(waitCtx)
				Expect(fetch("tok-main")).To(Equal(http.StatusOK))

				abort()
				kubeletEndsOnDeadline(mainPod, 143)
				finished := finish(done)
				Expect(finished.err).To(MatchError(context.Canceled))
				Expect(finished.err).ToNot(MatchError(ErrExactOutcomeUnresolved))
				Expect(finished.result).To(Equal(runtime.ProcessResult{}), "a cancelled get reported an exit")

				Expect(events.all()).To(ContainElement("node-stop"))
				closed := classify()
				Expect(closed.Classification.Authoritative()).To(BeTrue())
				Expect(closed.Acknowledgement.Outcome.ExitCode).To(Equal(143))
				pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred(), "the stop deleted the pod that witnesses the outcome")
				Expect(pod.DeletionTimestamp).To(BeNil())
				Expect(jobExists()).To(BeTrue())
				Expect(answers.reads()).To(BeZero())
			})

			It("reports the step's cancellation when an aborted get had already ended, and stops nothing", func() {
				waitCtx, abort := context.WithCancel(ctx)
				defer abort()
				_, done := startWith(waitCtx)
				Expect(fetch("tok-main")).To(Equal(http.StatusOK))
				recordOutcome(0)
				abort()
				finished := finish(done)
				Expect(finished.err).To(MatchError(context.Canceled))
				Expect(finished.err).ToNot(MatchError(ErrExactOutcomeUnresolved))
				Expect(finished.result).To(Equal(runtime.ProcessResult{}))
				pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, mainPod, metav1.GetOptions{})
				Expect(err).ToNot(HaveOccurred())
				Expect(pod.Spec.ActiveDeadlineSeconds).To(BeNil(), "an ended command's pod was stopped")
				Expect(events.all()).ToNot(ContainElement("node-stop"))
				Expect(answers.reads()).To(BeZero(), "a cancelled step, which is handed no answer, had one read for it")
				Expect(stdout.String()).To(BeEmpty())
			})

			It("leaves a stopped get unresolved, with the step's cancellation, when the command is not shown to stop", func() {
				// No kubelet acts on the stop here: the pod's command never ends.
				waitCtx, abort := context.WithCancel(ctx)
				defer abort()
				_, done := startWith(waitCtx)
				Expect(fetch("tok-main")).To(Equal(http.StatusOK))
				abort()
				finished := finish(done)
				Expect(finished.err).To(MatchError(ErrExactOutcomeUnresolved))
				Expect(finished.err).To(MatchError(context.Canceled))
				Expect(finished.err).ToNot(MatchError(context.DeadlineExceeded))
				Expect(classify().Classification).To(Equal(executioncontrol.ClassificationExecuting))
				Expect(jobExists()).To(BeTrue())
			})

			// exact_resource_journal_test.go: "is interrupted and recovered
			// through the output source after the web is gone". The start
			// names job-v1:<Job UID> whatever the kind, and the Run is given
			// the node's classification, as on the exec runtime.
			It("is interrupted and recovered for a Run's cancellation, from another web", func() {
				done := start()
				Expect(fetch("tok-main")).To(Equal(http.StatusOK))
				start := recorded()[0]
				source := outputSource()

				_, err := source.RecoverExecutionOutcome(ctx, "node-1", start)
				Expect(err).To(MatchError(output.ErrUnresolved), "a running command's outcome was recovered before it had one")
				Expect(source.InterruptExecution(ctx, "node-1", start)).To(Succeed())
				kubeletEndsOnDeadline(mainPod, 143)

				recovered, err := source.RecoverExecutionOutcome(ctx, "node-1", start)
				Expect(err).ToNot(HaveOccurred())
				Expect(recovered.Classification).To(Equal(executioncontrol.ClassificationAuthoritativeFinish))
				Expect(recovered.Acknowledgement.Outcome.ExitCode).To(Equal(143))

				// The step's own Wait, not cancelled, reads the same exit.
				finished := finish(done)
				Expect(finished.err).ToNot(HaveOccurred())
				Expect(finished.result.ExitStatus).To(Equal(143))
				Expect(answers.reads()).To(BeZero())
			})
		})
	})
})

func indexOf(values []string, value string) int {
	for i, v := range values {
		if v == value {
			return i
		}
	}
	return -1
}

// countedWatch is a watch that says when it is stopped.
type countedWatch struct {
	watch.Interface
	once    sync.Once
	stopped func()
}

func (counted *countedWatch) Stop() {
	counted.once.Do(counted.stopped)
	counted.Interface.Stop()
}

// nodeControls is one output control per node name.
type nodeControls map[string]OutputControl

func (controls nodeControls) ForNode(_ context.Context, node string) (OutputControl, error) {
	control, ok := controls[node]
	if !ok {
		return nil, fmt.Errorf("no output plane for node %s", node)
	}
	return control, nil
}

func jsonKeys(value any) []string {
	body, err := json.Marshal(value)
	Expect(err).ToNot(HaveOccurred())
	var fields map[string]json.RawMessage
	Expect(json.Unmarshal(body, &fields)).To(Succeed())
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// resourceAnswer is what a successful resource command wrote to its answer
// directory.
const resourceAnswer = `{"version":{"ref":"abc"},"metadata":[]}`

// answerDaemon is a node's artifact daemon as the web reads a step's answer
// directory from it: the directory's tar when it holds an answer, a 404 when
// it does not. Everything else the web sends an artifact daemon is accepted.
type answerDaemon struct {
	log *eventLog
	key string

	mu     sync.Mutex
	answer *string
	served int
	// unreachable is how many of the next reads get no response at all.
	unreachable int
	// cut serves every answer short of the size its tar header declares: a
	// connection that broke mid-answer.
	cut bool
}

// failNext makes the next n reads of the answer fail with no response.
func (daemon *answerDaemon) failNext(n int) {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	daemon.unreachable = n
}

// cutAnswers makes every answer served break off halfway.
func (daemon *answerDaemon) cutAnswers() {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	daemon.cut = true
}

// hold puts answer in the step's answer directory.
func (daemon *answerDaemon) hold(answer string) {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	daemon.answer = &answer
}

// lose is the answer directory gone from the node.
func (daemon *answerDaemon) lose() {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	daemon.answer = nil
}

// reads is how many times the answer was served.
func (daemon *answerDaemon) reads() int {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	return daemon.served
}

func (daemon *answerDaemon) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := request.Context().Err(); err != nil {
		return nil, err
	}
	respond := func(status int, body []byte) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), Request: request}, nil
	}
	if request.Method != http.MethodGet || request.URL.Path != artifactwire.ArtifactsPrefix+daemon.key {
		if request.URL.Path == "/register" {
			return respond(http.StatusCreated, nil)
		}
		return respond(http.StatusAccepted, nil)
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if daemon.unreachable > 0 {
		daemon.unreachable--
		daemon.log.add("answer-read-failed")
		return nil, errors.New("connection refused")
	}
	if daemon.answer == nil {
		return respond(http.StatusNotFound, []byte("no such artifact"))
	}
	var directory bytes.Buffer
	archive := tar.NewWriter(&directory)
	if err := archive.WriteHeader(&tar.Header{Name: "./" + answerFile, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(*daemon.answer))}); err != nil {
		return nil, err
	}
	if _, err := archive.Write([]byte(*daemon.answer)); err != nil {
		return nil, err
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	if daemon.cut {
		daemon.log.add("answer-read-cut")
		half := directory.Bytes()[:512+len(*daemon.answer)/2]
		return respond(http.StatusOK, half)
	}
	daemon.served++
	daemon.log.add("answer-read")
	return respond(http.StatusOK, directory.Bytes())
}

// backend is a storage backend whose every daemon is this one.
func (daemon *answerDaemon) backend(clientset kubernetes.Interface) *DaemonSetBackend {
	GinkgoHelper()
	wire, err := artifactwire.NewClient(7780, artifactwire.TLS{})
	Expect(err).ToNot(HaveOccurred())
	wire.WithTransport(daemon)
	backend := NewDaemonSetBackend(testDaemonConfig(), NewArtifactLocator(), NewNodeIPResolver(clientset),
		&DaemonClient{wire: wire, logger: lagertest.NewTestLogger("answer-daemon")})
	backend.wire = wire
	return backend
}
