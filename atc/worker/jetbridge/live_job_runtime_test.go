//go:build live
// +build live

package jetbridge_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/atc/worker/jetbridge"
	"github.com/concourse/concourse/atc/worker/jetbridge/stepchannel"
	"github.com/concourse/concourse/hangar/executioncontrol"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// The job step runtime against the deployed cluster: a step is a suspended
// Job whose pod runs the command from its own spec under the launcher
// copied from the deployed jetbridge image, and nothing is exec'd.

// liveStepChannel is a web's step channel as this process serves one to the
// step pods it creates: where they fetch their step envelope, over TLS, and
// the trust anchor they are stamped with to verify it. The zero value is a
// web that serves none, for steps whose command needs no envelope.
type liveStepChannel struct {
	envelopeURL string
	anchor      string
}

// serveLiveStepChannel serves envelopes to step pods from this process, at
// ip, for as long as the test runs. It serves them as a web does: under the
// step channel authority of a session signing key, here one of this test's
// own, for the host step pods are sent to, here this pod's address.
func serveLiveStepChannel(t *testing.T, clientset kubernetes.Interface, namespace, ip string, envelopes *jetbridge.StepEnvelopes) liveStepChannel {
	t.Helper()
	authority := liveStepChannelAuthority(t, ip)
	listener, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatalf("listening for envelope requests: %v", err)
	}
	server := &http.Server{Handler: &jetbridge.StepEnvelopeHandler{
		Logger: lagertest.NewTestLogger("envelope"), Clientset: clientset, Namespace: namespace, Envelopes: envelopes,
	}}
	go func() { _ = server.Serve(tls.NewListener(listener, authority.ServerTLSConfig())) }()
	t.Cleanup(func() { _ = server.Close() })
	return liveStepChannel{
		envelopeURL: "https://" + listener.Addr().String() + jetbridge.StepEnvelopePath,
		anchor:      string(authority.AnchorPEM()),
	}
}

// liveStepChannelAuthority is the step channel authority of a session
// signing key made for this call, for host.
func liveStepChannelAuthority(t *testing.T, host string) *stepchannel.Authority {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generating a session signing key: %v", err)
	}
	authority, err := stepchannel.NewAuthority(key, host)
	if err != nil {
		t.Fatalf("deriving the step channel authority for %s: %v", host, err)
	}
	return authority
}

// configure sends the step Jobs a runtime builds to this step channel, with
// its trust anchor.
func (c liveStepChannel) configure(cfg *jetbridge.Config) {
	cfg.StepEnvelopeURL = c.envelopeURL
	cfg.StepChannelCA = c.anchor
}

// jobRuntimeWorker is a live worker on the job step runtime. The launcher
// image is the deployed web's own; the step channel is this process's, when
// one is served.
func jobRuntimeWorker(t *testing.T, envelopes *jetbridge.StepEnvelopes, stepChannel liveStepChannel) (*jetbridge.Worker, kubernetes.Interface, *jetbridge.Config) {
	t.Helper()
	clientset, cfg := kubeClient(t)
	worker, _, _, _ := newLiveWorker(t, nil, nil, func(cfg *jetbridge.Config, deps *jetbridge.WorkerDeps) {
		cfg.StepRuntime = jetbridge.StepRuntimeJob
		cfg.LauncherImage = deployed.webContainer.Image
		stepChannel.configure(cfg)
		deps.StepEnvelopes = envelopes
	})
	cfg.StepRuntime = jetbridge.StepRuntimeJob
	cfg.LauncherImage = deployed.webContainer.Image
	stepChannel.configure(cfg)
	return worker, clientset, cfg
}

func cleanupStepJob(t *testing.T, clientset kubernetes.Interface, namespace, name string) {
	t.Helper()
	propagation := metav1.DeletePropagationForeground
	_ = clientset.BatchV1().Jobs(namespace).Delete(context.Background(), name, metav1.DeleteOptions{PropagationPolicy: &propagation})
}

func TestLiveJobRuntimeTask(t *testing.T) {
	handle := "live-job-task-" + time.Now().Format("150405")
	worker, clientset, cfg := jobRuntimeWorker(t, nil, liveStepChannel{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	container, _, err := worker.FindOrCreateContainer(ctx, db.NewFixedHandleContainerOwner(handle),
		db.ContainerMetadata{Type: db.ContainerTypeTask, StepName: "job-task"},
		runtime.ContainerSpec{TeamID: 1, ImageSpec: runtime.ImageSpec{ImageURL: "docker:///busybox"}}, nil)
	if err != nil {
		t.Fatalf("FindOrCreateContainer: %v", err)
	}
	jobName := jetbridge.GeneratePodName(db.ContainerMetadata{Type: db.ContainerTypeTask, StepName: "job-task"}, handle)
	t.Cleanup(func() { cleanupStepJob(t, clientset, cfg.Namespace, jobName) })

	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	process, err := container.Run(ctx, runtime.ProcessSpec{
		Path: "/bin/sh", Args: []string{"-c", "echo hello-from-the-launcher; echo to-stderr >&2; exit 7"},
	}, runtime.ProcessIO{Stdout: stdout, Stderr: stderr})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	result, err := process.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v (stderr: %s)", err, stderr.String())
	}
	if result.ExitStatus != 7 {
		t.Errorf("exit = %d, want 7 from the main container's terminated status", result.ExitStatus)
	}
	if !strings.Contains(stdout.String(), "hello-from-the-launcher") || !strings.Contains(stdout.String(), "to-stderr") {
		t.Errorf("stdout = %q: the pod's log did not reach the step", stdout.String())
	}

	job, err := clientset.BatchV1().Jobs(cfg.Namespace).Get(ctx, jobName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the step's Job %q is not there: %v", jobName, err)
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 {
		t.Error("the Job may retry")
	}
	if job.Spec.Suspend != nil && *job.Spec.Suspend {
		t.Error("the Job is still suspended")
	}
	pods, err := clientset.CoreV1().Pods(cfg.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/job-name=" + jobName})
	if err != nil || len(pods.Items) != 1 {
		t.Fatalf("the Job owns %d pods (%v), want 1", len(pods.Items), err)
	}
	pod := pods.Items[0]
	if pod.Labels["concourse.ci/runtime"] != jetbridge.StepRuntimeJob {
		t.Errorf("pod labels %v lack the job runtime label", pod.Labels)
	}
	if pod.Annotations["concourse.ci/exit-status"] != "7" {
		t.Errorf("pod annotations %v lack the exit status", pod.Annotations)
	}
	// The phase may still read Pending or Running an instant after main
	// terminated; the exit is main's terminated status, not the phase.
	if exit, done := mainExitStatus(pod); !done || exit != 7 {
		t.Errorf("main container terminated status = %d (terminated %v), want exit 7", exit, done)
	}
	main := pod.Spec.Containers[0]
	if len(main.Command) != 1 || main.Command[0] != "/jb/jb-launcher" {
		t.Errorf("main command = %v", main.Command)
	}
	if pod.Spec.InitContainers[0].Image != deployed.webContainer.Image {
		t.Errorf("launcher init image = %q, want the deployed web's %q", pod.Spec.InitContainers[0].Image, deployed.webContainer.Image)
	}
}

// TestLiveJobRuntimeResourceCommand runs a check whose request reaches the
// pod as a step envelope served by this process, and whose answer comes
// back through the artifact daemon.
func TestLiveJobRuntimeResourceCommand(t *testing.T) {
	ip := ownPodIP(t)
	envelopes := jetbridge.NewStepEnvelopes()
	clientset, _ := kubeClient(t)
	stepChannel := serveLiveStepChannel(t, clientset, liveTestNamespace(), ip, envelopes)

	handle := "live-job-check-" + time.Now().Format("150405")
	worker, clientset, cfg := jobRuntimeWorker(t, envelopes, stepChannel)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	metadata := db.ContainerMetadata{Type: db.ContainerTypeCheck, StepName: "job-check"}
	container, _, err := worker.FindOrCreateContainer(ctx, db.NewFixedHandleContainerOwner(handle), metadata,
		runtime.ContainerSpec{TeamID: 1, Type: db.ContainerTypeCheck, ImageSpec: runtime.ImageSpec{ImageURL: "docker:///busybox"}}, nil)
	if err != nil {
		t.Fatalf("FindOrCreateContainer: %v", err)
	}
	jobName := jetbridge.GeneratePodName(metadata, handle)
	t.Cleanup(func() { cleanupStepJob(t, clientset, cfg.Namespace, jobName) })

	// The command answers with what it read: the envelope's stdin, which
	// never appears in the Job's pod spec.
	request := `{"source":{"uri":"https://example.invalid/secret-in-request"}}`
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	process, err := container.Run(ctx, runtime.ProcessSpec{
		Path: "/bin/sh", Args: []string{"-c", `echo checking >&2; printf '[{"request":%s}]' "$(cat)"`},
	}, runtime.ProcessIO{Stdin: strings.NewReader(request), Stdout: stdout, Stderr: stderr})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	result, err := process.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v (stderr: %s)", err, stderr.String())
	}
	if result.ExitStatus != 0 {
		t.Fatalf("exit = %d (stderr: %s)", result.ExitStatus, stderr.String())
	}
	if want := `[{"request":` + request + `}]`; stdout.String() != want {
		t.Errorf("answer = %q, want %q", stdout.String(), want)
	}
	if !strings.Contains(stderr.String(), "checking") {
		// Whether the kubelet holds the line says whose loss it is: the
		// follow's (the log has it) or the pod's (it never reached the log).
		var kept []byte
		pods, logErr := clientset.CoreV1().Pods(cfg.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/job-name=" + jobName})
		if logErr == nil && len(pods.Items) == 1 {
			kept, logErr = clientset.CoreV1().Pods(cfg.Namespace).
				GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{Container: "main"}).DoRaw(ctx)
		}
		t.Errorf("stderr = %q: the command's log did not reach the step's stderr (the kubelet's log of main: %q, %v)",
			stderr.String(), kept, logErr)
	}

	job, err := clientset.BatchV1().Jobs(cfg.Namespace).Get(ctx, jobName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the step's Job is not there: %v", err)
	}
	if spec := jobSpecText(job); strings.Contains(spec, "secret-in-request") {
		t.Error("the request reached the Job's pod spec")
	}
	// The envelope was taken once, by the Job's pod, and forgotten after.
	if _, err := envelopes.Take(jobName, "another-pod"); err == nil {
		t.Error("the envelope outlived the step")
	}

	// A repeated check reuses its container: the finished Job is replaced
	// and the new pod, not the old one the garbage collector may still be
	// taking, answers with the new request.
	second := `{"source":{"uri":"https://example.invalid/second"}}`
	stdout.Reset()
	process, err = container.Run(ctx, runtime.ProcessSpec{
		Path: "/bin/sh", Args: []string{"-c", `printf '[{"request":%s}]' "$(cat)"`},
	}, runtime.ProcessIO{Stdin: strings.NewReader(second), Stdout: stdout, Stderr: stderr})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if result, err := process.Wait(ctx); err != nil || result.ExitStatus != 0 {
		t.Fatalf("second Wait: %v, exit %d (stderr: %s)", err, result.ExitStatus, stderr.String())
	}
	if want := `[{"request":` + second + `}]`; stdout.String() != want {
		t.Errorf("second answer = %q, want %q: the old Job's pod was followed", stdout.String(), want)
	}
}

// A step pod verifies the web against the trust anchor it was created with,
// and nothing else: sent to a web that serves under another session signing
// key's authority, its launcher gives up at once and says why, instead of
// retrying for the ten minutes it would wait out a web that is not there
// yet. The command never runs and the envelope is never handed over.
func TestLiveJobRuntimeStepRefusesAWebUnderAnotherAnchor(t *testing.T) {
	ip := ownPodIP(t)
	envelopes := jetbridge.NewStepEnvelopes()
	clientset, _ := kubeClient(t)
	stepChannel := serveLiveStepChannel(t, clientset, liveTestNamespace(), ip, envelopes)
	// The anchor of another key for the same host: what a step pod holds
	// when the session signing key was rotated under it.
	stepChannel.anchor = string(liveStepChannelAuthority(t, ip).AnchorPEM())

	handle := "live-job-anchor-" + time.Now().Format("150405")
	worker, clientset, cfg := jobRuntimeWorker(t, envelopes, stepChannel)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	metadata := db.ContainerMetadata{Type: db.ContainerTypeCheck, StepName: "job-anchor"}
	container, _, err := worker.FindOrCreateContainer(ctx, db.NewFixedHandleContainerOwner(handle), metadata,
		runtime.ContainerSpec{TeamID: 1, Type: db.ContainerTypeCheck, ImageSpec: runtime.ImageSpec{ImageURL: "docker:///busybox"}}, nil)
	if err != nil {
		t.Fatalf("FindOrCreateContainer: %v", err)
	}
	jobName := jetbridge.GeneratePodName(metadata, handle)
	t.Cleanup(func() { cleanupStepJob(t, clientset, cfg.Namespace, jobName) })

	began := time.Now()
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	process, err := container.Run(ctx, runtime.ProcessSpec{
		Path: "/bin/sh", Args: []string{"-c", `echo the-command-ran; cat`},
	}, runtime.ProcessIO{Stdin: strings.NewReader(`{"secret":"in-request"}`), Stdout: stdout, Stderr: stderr})
	var result runtime.ProcessResult
	if err == nil {
		result, err = process.Wait(ctx)
	}
	took := time.Since(began)
	if err == nil && result.ExitStatus == 0 {
		t.Fatalf("the step succeeded against a web its anchor does not vouch for (stdout: %s)", stdout.String())
	}
	// Scheduling and the image pulls are in this time; the launcher's wait
	// for a web that never answers, ten minutes, is not.
	if took > 3*time.Minute {
		t.Errorf("the step took %s to fail: the launcher waited out a certificate it could never accept", took)
	}
	said := stderr.String() + fmt.Sprint(err)
	var kept []byte
	pods, logErr := clientset.CoreV1().Pods(cfg.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/job-name=" + jobName})
	if logErr == nil && len(pods.Items) == 1 {
		kept, logErr = clientset.CoreV1().Pods(cfg.Namespace).
			GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{Container: "main"}).DoRaw(ctx)
	}
	if !strings.Contains(said+string(kept), "was not accepted by this pod's step channel trust anchor") {
		t.Errorf("the failure does not name the trust anchor: step said %q, the kubelet's log of main: %q (%v)", said, kept, logErr)
	}
	if strings.Contains(stdout.String()+stderr.String()+string(kept), "the-command-ran") {
		t.Error("the command ran")
	}
}

// exactExecutionPreparer admits every container as one exact execution, the way a
// Run's ExecutionStarter does, and keeps the Run witnesses it is handed.
type exactExecutionPreparer struct {
	control   *runtime.ExecutionControl
	mu        sync.Mutex
	witnesses []executioncontrol.Acknowledgement
	// refuseStart, when set and answering true, is a Run whose database
	// cannot retain a start: the node records it and the envelope is never
	// served.
	refuseStart func() bool
}

func (p *exactExecutionPreparer) PrepareInputs(_ context.Context, _ db.ContainerOwner, _ string, _ []string, spec runtime.ContainerSpec) (runtime.ContainerSpec, error) {
	return spec, nil
}

func (p *exactExecutionPreparer) PrepareContainer(_ context.Context, _ db.ContainerOwner, _ db.ContainerMetadata, spec runtime.ContainerSpec) (runtime.ContainerSpec, error) {
	spec.ExecutionControl = p.control
	return spec, p.control.Validate(spec)
}

func (p *exactExecutionPreparer) CheckStart(context.Context, db.ContainerOwner, runtime.ContainerSpec) error {
	return nil
}

func (p *exactExecutionPreparer) CheckIntercept(context.Context, string) error { return nil }

func (p *exactExecutionPreparer) RecordWitness(_ context.Context, _ db.ContainerOwner, witness executioncontrol.Acknowledgement) error {
	if witness.Kind == executioncontrol.AcknowledgementStart && p.refuseStart != nil && p.refuseStart() {
		return errors.New("the Run's database is unreachable")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.witnesses = append(p.witnesses, witness)
	return nil
}

func (p *exactExecutionPreparer) RelocateContainer(context.Context, db.ContainerOwner, runtime.ContainerSpec, []string) (runtime.ContainerSpec, error) {
	return runtime.ContainerSpec{}, errors.New("not relocated in this test")
}

func (p *exactExecutionPreparer) recorded() []executioncontrol.Acknowledgement {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]executioncontrol.Acknowledgement(nil), p.witnesses...)
}

// TestLiveJobRuntimeExactTask runs a Run-owned exact task as a step Job on a
// real kubelet: the start is recorded when the
// launcher fetches its envelope, before the command runs, and main's
// terminated status closes the execution at the node and in the Run. The
// ledgers are this process's own daemons, one per node (the deployed
// daemons' control plane takes only the web's certificate).
func TestLiveJobRuntimeExactTask(t *testing.T) {
	ip := ownPodIP(t)
	envelopes := jetbridge.NewStepEnvelopes()
	clientset, _ := kubeClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	controls, err := jetbridge.StartLiveNodeOutputControls(ctx, clientset)
	if err != nil {
		t.Fatalf("starting the node ledgers: %v", err)
	}
	t.Cleanup(controls.Stop)

	stepChannel := serveLiveStepChannel(t, clientset, liveTestNamespace(), ip, envelopes)

	identity := executioncontrol.Identity{
		ExecutionID: executioncontrol.ExecutionID(fmt.Sprintf("%08x-cccc-4ccc-8ccc-%012x", os.Getpid(), time.Now().UnixNano()&0xffffffffffff)),
		Fence:       1,
	}
	preparer := &exactExecutionPreparer{control: &runtime.ExecutionControl{
		Version:    runtime.ExecutionControlVersion,
		Phase:      runtime.ControlPhaseAdmitted,
		Identity:   identity,
		Endpoint:   controls.Endpoint(),
		Capability: "base-capability",
	}}
	worker, _, _, _ := newLiveWorker(t, nil, nil, func(cfg *jetbridge.Config, deps *jetbridge.WorkerDeps) {
		cfg.StepRuntime = jetbridge.StepRuntimeJob
		cfg.LauncherImage = deployed.webContainer.Image
		stepChannel.configure(cfg)
		deps.StepEnvelopes = envelopes
		deps.OutputControls = controls
		deps.ExecutionPreparer = preparer
	})
	namespace := liveTestNamespace()

	handle := "live-job-exact-" + time.Now().Format("150405")
	metadata := db.ContainerMetadata{Type: db.ContainerTypeTask, StepName: "job-exact"}
	container, _, err := worker.FindOrCreateContainer(ctx, db.NewFixedHandleContainerOwner(handle), metadata,
		runtime.ContainerSpec{TeamID: 1, Type: db.ContainerTypeTask, ImageSpec: runtime.ImageSpec{ImageURL: "docker:///busybox"}}, nil)
	if err != nil {
		t.Fatalf("FindOrCreateContainer: %v", err)
	}
	jobName := jetbridge.GeneratePodName(metadata, handle)
	t.Cleanup(func() { cleanupStepJob(t, clientset, namespace, jobName) })

	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	process, err := container.Run(ctx, runtime.ProcessSpec{
		Path: "/bin/sh", Args: []string{"-c", "echo exact-from-the-launcher; exit 7"},
	}, runtime.ProcessIO{Stdout: stdout, Stderr: stderr})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	result, err := process.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v (stderr: %s)", err, stderr.String())
	}
	if result.ExitStatus != 7 {
		t.Errorf("exit = %d, want 7 from the main container's terminated status", result.ExitStatus)
	}
	if !strings.Contains(stdout.String(), "exact-from-the-launcher") {
		t.Errorf("stdout = %q: the pod's log did not reach the step", stdout.String())
	}

	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/job-name=" + jobName})
	if err != nil || len(pods.Items) != 1 {
		t.Fatalf("the Job owns %d pods (%v), want 1", len(pods.Items), err)
	}
	pod := pods.Items[0]
	job, err := clientset.BatchV1().Jobs(namespace).Get(ctx, jobName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the step's Job is not there: %v", err)
	}

	witnesses := preparer.recorded()
	if len(witnesses) != 2 || witnesses[0].Kind != executioncontrol.AcknowledgementStart || witnesses[1].Kind != executioncontrol.AcknowledgementFinish {
		t.Fatalf("Run witnesses = %+v, want a start and a finish", witnesses)
	}
	start := witnesses[0]
	if start.PodUID != executioncontrol.PodUID(pod.UID) {
		t.Errorf("the start names pod %s, not the Job's pod %s", start.PodUID, pod.UID)
	}
	if want := executioncontrol.ProcessIdentity("job-v1:" + string(job.UID)); start.ProcessIdentity != want {
		t.Errorf("the start's process identity = %q, want %q", start.ProcessIdentity, want)
	}
	if witnesses[1].Outcome == nil || witnesses[1].Outcome.ExitCode != 7 {
		t.Errorf("the finish witness = %+v, want exit 7", witnesses[1])
	}
	ledger, err := controls.ForNode(ctx, pod.Spec.NodeName)
	if err != nil {
		t.Fatal(err)
	}
	closed, err := ledger.Classify(ctx, identity)
	if err != nil {
		t.Fatalf("classifying at the node: %v", err)
	}
	if !closed.Classification.Authoritative() || closed.Acknowledgement == nil || closed.Acknowledgement.Outcome == nil || closed.Acknowledgement.Outcome.ExitCode != 7 {
		t.Errorf("the node classifies the execution %s (%+v), want it closed with exit 7", closed.Classification, closed.Acknowledgement)
	}
	if pod.Annotations["concourse.ci/exit-status"] != "7" {
		t.Errorf("pod annotations %v lack the exit status", pod.Annotations)
	}
}

// TestLiveJobRuntimeExactTaskStop aborts a started exact task on a real
// kubelet: the stop cuts the pod's activeDeadlineSeconds, which only a real
// kubelet acts on -- it must end the containers with their grace, keep the
// pod and keep the launcher's termination record -- and the outcome is read
// from that record. What no unit tier can say: the web's Role may patch the
// pod, the kubelet sends SIGTERM rather than SIGKILL first, and the pod is
// still there to read when the command has ended.
func TestLiveJobRuntimeExactTaskStop(t *testing.T) {
	ip := ownPodIP(t)
	envelopes := jetbridge.NewStepEnvelopes()
	clientset, _ := kubeClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	controls, err := jetbridge.StartLiveNodeOutputControls(ctx, clientset)
	if err != nil {
		t.Fatalf("starting the node ledgers: %v", err)
	}
	t.Cleanup(controls.Stop)
	stepChannel := serveLiveStepChannel(t, clientset, liveTestNamespace(), ip, envelopes)

	identity := executioncontrol.Identity{
		ExecutionID: executioncontrol.ExecutionID(fmt.Sprintf("%08x-dddd-4ddd-8ddd-%012x", os.Getpid(), time.Now().UnixNano()&0xffffffffffff)),
		Fence:       1,
	}
	preparer := &exactExecutionPreparer{control: &runtime.ExecutionControl{
		Version: runtime.ExecutionControlVersion, Phase: runtime.ControlPhaseAdmitted,
		Identity: identity, Endpoint: controls.Endpoint(), Capability: "base-capability",
	}}
	worker, _, _, _ := newLiveWorker(t, nil, nil, func(cfg *jetbridge.Config, deps *jetbridge.WorkerDeps) {
		cfg.StepRuntime = jetbridge.StepRuntimeJob
		cfg.LauncherImage = deployed.webContainer.Image
		stepChannel.configure(cfg)
		deps.StepEnvelopes = envelopes
		deps.OutputControls = controls
		deps.ExecutionPreparer = preparer
	})
	namespace := liveTestNamespace()

	handle := "live-job-exact-stop-" + time.Now().Format("150405")
	metadata := db.ContainerMetadata{Type: db.ContainerTypeTask, StepName: "job-exact-stop"}
	container, _, err := worker.FindOrCreateContainer(ctx, db.NewFixedHandleContainerOwner(handle), metadata,
		runtime.ContainerSpec{TeamID: 1, Type: db.ContainerTypeTask, ImageSpec: runtime.ImageSpec{ImageURL: "docker:///busybox"}}, nil)
	if err != nil {
		t.Fatalf("FindOrCreateContainer: %v", err)
	}
	jobName := jetbridge.GeneratePodName(metadata, handle)
	t.Cleanup(func() { cleanupStepJob(t, clientset, namespace, jobName) })

	stepCtx, abort := context.WithCancel(ctx)
	defer abort()
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	process, err := container.Run(stepCtx, runtime.ProcessSpec{
		Path: "/bin/sh", Args: []string{"-c", "echo running; exec sleep 600"},
	}, runtime.ProcessIO{Stdout: stdout, Stderr: stderr})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	type waited struct {
		result runtime.ProcessResult
		err    error
	}
	done := make(chan waited, 1)
	go func() {
		result, err := process.Wait(stepCtx)
		done <- waited{result, err}
	}()

	// Abort once the start is recorded: the command is running.
	deadline := time.Now().Add(3 * time.Minute)
	for len(preparer.recorded()) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the start was never recorded (stderr: %s)", stderr.String())
		}
		time.Sleep(500 * time.Millisecond)
	}
	abort()
	var finished waited
	select {
	case finished = <-done:
	case <-time.After(2 * time.Minute):
		t.Fatal("Wait did not return after the abort")
	}
	if finished.err != nil {
		t.Fatalf("Wait: %v (stderr: %s)", finished.err, stderr.String())
	}
	if finished.result.ExitStatus != 143 {
		t.Errorf("exit = %d, want 143 from the command SIGTERM ended", finished.result.ExitStatus)
	}
	// The Job controller settles the stopped pod (backoffLimit 0: the Job
	// fails). Only then does "the pod is kept, and no other replaced it"
	// mean anything.
	failedBy := time.Now().Add(2 * time.Minute)
	for {
		job, err := clientset.BatchV1().Jobs(namespace).Get(ctx, jobName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("reading the stopped step's Job: %v", err)
		}
		failed := false
		for _, condition := range job.Status.Conditions {
			if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
				failed = true
			}
		}
		if failed {
			break
		}
		if time.Now().After(failedBy) {
			t.Fatalf("the stopped step's Job never failed: %+v", job.Status)
		}
		time.Sleep(time.Second)
	}
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/job-name=" + jobName})
	if err != nil || len(pods.Items) != 1 {
		t.Fatalf("the Job owns %d pods (%v), want the stopped one kept", len(pods.Items), err)
	}
	if pods.Items[0].DeletionTimestamp != nil {
		t.Error("the stop deleted the pod that witnesses the outcome")
	}
	ledger, err := controls.ForNode(ctx, pods.Items[0].Spec.NodeName)
	if err != nil {
		t.Fatal(err)
	}
	closed, err := ledger.Classify(ctx, identity)
	if err != nil {
		t.Fatalf("classifying at the node: %v", err)
	}
	if !closed.Classification.Authoritative() || closed.Acknowledgement == nil || closed.Acknowledgement.Outcome == nil || closed.Acknowledgement.Outcome.ExitCode != 143 {
		t.Errorf("the node classifies the execution %s (%+v), want it closed with exit 143", closed.Classification, closed.Acknowledgement)
	}
}

// liveExactJobFixture is what an exact execution on the job runtime needs on a
// live cluster: this process's node ledgers, an envelope server a step pod
// can reach, and an execution control admitting one fresh identity.
type liveExactJobFixture struct {
	clientset kubernetes.Interface
	controls  *jetbridge.LiveNodeOutputControls
	ip        string
	identity  executioncontrol.Identity
	namespace string
}

func newLiveExactJobFixture(t *testing.T, ctx context.Context, marker string) *liveExactJobFixture {
	t.Helper()
	ip := ownPodIP(t)
	clientset, _ := kubeClient(t)
	controls, err := jetbridge.StartLiveNodeOutputControls(ctx, clientset)
	if err != nil {
		t.Fatalf("starting the node ledgers: %v", err)
	}
	t.Cleanup(controls.Stop)
	return &liveExactJobFixture{
		clientset: clientset,
		controls:  controls,
		identity: executioncontrol.Identity{
			ExecutionID: executioncontrol.ExecutionID(fmt.Sprintf("%08x-%s-4%s-8%s-%012x", os.Getpid(), marker, marker[:3], marker[:3], time.Now().UnixNano()&0xffffffffffff)),
			Fence:       1,
		},
		namespace: liveTestNamespace(),
		ip:        ip,
	}
}

// web is one web: its own envelope store and envelope server, and a worker
// routing exact executions to the job runtime through preparer. A Job keeps the
// envelope URL of the web that made it; a web that resumes one serves no
// envelope to it, the command having been served already.
func (f *liveExactJobFixture) web(t *testing.T, preparer *exactExecutionPreparer) *jetbridge.Worker {
	t.Helper()
	envelopes := jetbridge.NewStepEnvelopes()
	stepChannel := serveLiveStepChannel(t, f.clientset, f.namespace, f.ip, envelopes)
	worker, _, _, _ := newLiveWorker(t, nil, nil, func(cfg *jetbridge.Config, deps *jetbridge.WorkerDeps) {
		cfg.StepRuntime = jetbridge.StepRuntimeJob
		cfg.LauncherImage = deployed.webContainer.Image
		stepChannel.configure(cfg)
		deps.StepEnvelopes = envelopes
		deps.OutputControls = f.controls
		deps.ExecutionPreparer = preparer
	})
	return worker
}

func (f *liveExactJobFixture) preparer() *exactExecutionPreparer {
	return &exactExecutionPreparer{control: &runtime.ExecutionControl{
		Version: runtime.ExecutionControlVersion, Phase: runtime.ControlPhaseAdmitted,
		Identity: f.identity, Endpoint: f.controls.Endpoint(), Capability: "base-capability",
	}}
}

// classifyOnPodNode classifies the execution at the node the Job's one pod
// ran on, and returns that pod.
func (f *liveExactJobFixture) classifyOnPodNode(t *testing.T, ctx context.Context, jobName string) (executioncontrol.ClassifyResult, corev1.Pod) {
	t.Helper()
	pods, err := f.clientset.CoreV1().Pods(f.namespace).List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/job-name=" + jobName})
	if err != nil || len(pods.Items) != 1 {
		t.Fatalf("the Job owns %d pods (%v), want 1", len(pods.Items), err)
	}
	pod := pods.Items[0]
	if pod.Spec.NodeName == "" {
		return executioncontrol.ClassifyResult{}, pod
	}
	ledger, err := f.controls.ForNode(ctx, pod.Spec.NodeName)
	if err != nil {
		t.Fatal(err)
	}
	classified, err := ledger.Classify(ctx, f.identity)
	if err != nil {
		t.Fatalf("classifying at the node: %v", err)
	}
	return classified, pod
}

// TestLiveJobRuntimeExactTaskUndeliveredStart is an undelivered start on a
// real kubelet: the node records the start, the Run cannot retain it, so the
// envelope is never served, and the step is aborted while its launcher still
// asks. The stop cuts the pod's deadline (or the shut gate refuses the
// launcher's next retry, whichever comes first); either way the launcher
// exits without its envelope and leaves its never-received record, and the
// start is closed as stopped, 143, as the exec runtime closes one. What no
// unit tier can say: the launcher in the deployed image installs its handler
// before the fetch, the kubelet keeps its record as main's termination
// message, and the command never ran.
//
// It needs a deployed image with the launcher's never-received record.
//
//	K8S_TEST_NAMESPACE=<throwaway> go test -tags live \
//	  -run '^TestLiveJobRuntimeExactTaskUndeliveredStart$' -v -count=1 -timeout 10m ./atc/worker/jetbridge/
//
// from a pod in the cluster (the step pod must reach this process).
func TestLiveJobRuntimeExactTaskUndeliveredStart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	f := newLiveExactJobFixture(t, ctx, "eeee")
	handle := "live-job-exact-undelivered-" + time.Now().Format("150405")
	metadata := db.ContainerMetadata{Type: db.ContainerTypeTask, StepName: "job-exact-undelivered"}
	jobName := jetbridge.GeneratePodName(metadata, handle)
	preparer := f.preparer()
	// The Run cannot retain the start until no envelope can be served any
	// more: the pod's deadline is cut (the gate then refuses it) or the
	// launcher has exited. Then the start is retained, as the outcome needs.
	preparer.refuseStart = func() bool {
		pods, err := f.clientset.CoreV1().Pods(f.namespace).List(context.Background(), metav1.ListOptions{LabelSelector: "batch.kubernetes.io/job-name=" + jobName})
		if err != nil || len(pods.Items) != 1 {
			return true
		}
		_, ended := mainExitStatus(pods.Items[0])
		return pods.Items[0].Spec.ActiveDeadlineSeconds == nil && !ended
	}
	worker := f.web(t, preparer)

	container, _, err := worker.FindOrCreateContainer(ctx, db.NewFixedHandleContainerOwner(handle), metadata,
		runtime.ContainerSpec{TeamID: 1, Type: db.ContainerTypeTask, ImageSpec: runtime.ImageSpec{ImageURL: "docker:///busybox"}}, nil)
	if err != nil {
		t.Fatalf("FindOrCreateContainer: %v", err)
	}
	t.Cleanup(func() { cleanupStepJob(t, f.clientset, f.namespace, jobName) })

	stepCtx, abort := context.WithCancel(ctx)
	defer abort()
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	process, err := container.Run(stepCtx, runtime.ProcessSpec{
		Path: "/bin/sh", Args: []string{"-c", "echo the-command-ran; exit 0"},
	}, runtime.ProcessIO{Stdout: stdout, Stderr: stderr})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	type waited struct {
		result runtime.ProcessResult
		err    error
	}
	done := make(chan waited, 1)
	go func() {
		result, err := process.Wait(stepCtx)
		done <- waited{result, err}
	}()

	// The node holds the start; the Run does not. Run returns once the Job
	// is made: its pod is the Job controller's to create, after that.
	deadline := time.Now().Add(3 * time.Minute)
	for {
		pods, err := f.clientset.CoreV1().Pods(f.namespace).List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/job-name=" + jobName})
		if err != nil || len(pods.Items) > 1 {
			t.Fatalf("the Job owns %d pods (%v), want at most 1", len(pods.Items), err)
		}
		if len(pods.Items) == 1 {
			classified, _ := f.classifyOnPodNode(t, ctx, jobName)
			if classified.Classification == executioncontrol.ClassificationExecuting {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the node never recorded the start (stderr: %s)", stderr.String())
		}
		time.Sleep(500 * time.Millisecond)
	}
	if got := preparer.recorded(); len(got) != 0 {
		t.Fatalf("the Run retained %+v, want nothing before the abort", got)
	}
	abort()
	var finished waited
	select {
	case finished = <-done:
	case <-time.After(2 * time.Minute):
		t.Fatal("Wait did not return after the abort")
	}
	if finished.err != nil {
		t.Fatalf("Wait: %v (stderr: %s)", finished.err, stderr.String())
	}
	if finished.result.ExitStatus != 143 {
		t.Errorf("exit = %d, want 143: an undelivered start closed as stopped", finished.result.ExitStatus)
	}
	if strings.Contains(stdout.String(), "the-command-ran") {
		t.Errorf("the command ran without its envelope: %q", stdout.String())
	}

	closed, pod := f.classifyOnPodNode(t, ctx, jobName)
	if closed.Classification != executioncontrol.ClassificationAuthoritativeFinish || closed.Acknowledgement == nil ||
		closed.Acknowledgement.Outcome == nil || closed.Acknowledgement.Outcome.ExitCode != 143 {
		t.Errorf("the node classifies the execution %s (%+v), want it closed with exit 143", closed.Classification, closed.Acknowledgement)
	}
	var message string
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == "main" && status.State.Terminated != nil {
			message = status.State.Terminated.Message
		}
	}
	if !strings.Contains(message, `"envelope_never_received":true`) {
		t.Errorf("main's termination message = %q, want the launcher's never-received record", message)
	}
	witnesses := preparer.recorded()
	if len(witnesses) != 2 || witnesses[0].Kind != executioncontrol.AcknowledgementStart || witnesses[1].Kind != executioncontrol.AcknowledgementFinish {
		t.Errorf("Run witnesses = %+v, want the start retained before the finish", witnesses)
	}
}

// TestLiveJobRuntimeExactTaskReattach is a web restart on a real kubelet: a
// second web, with nothing of the first in memory, finds the running step's
// Job, admits its pod again, checks the node's start names that pod and Job,
// and follows the command to the exit it records, without running it again.
//
// The first web is not killed: in-process, its Wait is left following the
// same Job (a real restart has no such web), and the node takes the same
// outcome from both. What it shows is the second web's reattach against a
// real pod; the unit tier has the restart with nothing left of the first.
//
//	K8S_TEST_NAMESPACE=<throwaway> go test -tags live \
//	  -run '^TestLiveJobRuntimeExactTaskReattach$' -v -count=1 -timeout 10m ./atc/worker/jetbridge/
func TestLiveJobRuntimeExactTaskReattach(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	f := newLiveExactJobFixture(t, ctx, "ffff")
	first := f.preparer()
	handle := "live-job-exact-reattach-" + time.Now().Format("150405")
	metadata := db.ContainerMetadata{Type: db.ContainerTypeTask, StepName: "job-exact-reattach"}
	owner := db.NewFixedHandleContainerOwner(handle)
	spec := runtime.ContainerSpec{TeamID: 1, Type: db.ContainerTypeTask, ImageSpec: runtime.ImageSpec{ImageURL: "docker:///busybox"}}
	command := runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "echo started-once; sleep 30; exit 5"}}

	container, _, err := f.web(t, first).FindOrCreateContainer(ctx, owner, metadata, spec, nil)
	if err != nil {
		t.Fatalf("FindOrCreateContainer: %v", err)
	}
	jobName := jetbridge.GeneratePodName(metadata, handle)
	t.Cleanup(func() { cleanupStepJob(t, f.clientset, f.namespace, jobName) })
	process, err := container.Run(ctx, command, runtime.ProcessIO{Stdout: io.Discard, Stderr: io.Discard})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	go func() { _, _ = process.Wait(ctx) }()
	deadline := time.Now().Add(3 * time.Minute)
	for len(first.recorded()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the first web never recorded the start")
		}
		time.Sleep(500 * time.Millisecond)
	}
	job, err := f.clientset.BatchV1().Jobs(f.namespace).Get(ctx, jobName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the step's Job: %v", err)
	}

	second := f.preparer()
	resumed, _, err := f.web(t, second).FindOrCreateContainer(ctx, owner, metadata, spec, nil)
	if err != nil {
		t.Fatalf("the second web's FindOrCreateContainer: %v", err)
	}
	stdout := &bytes.Buffer{}
	process, err = resumed.Run(ctx, command, runtime.ProcessIO{Stdout: stdout, Stderr: io.Discard})
	if err != nil {
		t.Fatalf("the second web's Run: %v", err)
	}
	result, err := process.Wait(ctx)
	if err != nil {
		t.Fatalf("the second web's Wait: %v", err)
	}
	if result.ExitStatus != 5 {
		t.Errorf("exit = %d, want 5 from the command the first web started", result.ExitStatus)
	}

	again, err := f.clientset.BatchV1().Jobs(f.namespace).Get(ctx, jobName, metav1.GetOptions{})
	if err != nil || again.UID != job.UID {
		t.Fatalf("the step's Job was replaced rather than resumed: %v", err)
	}
	closed, pod := f.classifyOnPodNode(t, ctx, jobName)
	if !closed.Classification.Authoritative() || closed.Acknowledgement == nil || closed.Acknowledgement.Outcome == nil || closed.Acknowledgement.Outcome.ExitCode != 5 {
		t.Errorf("the node classifies the execution %s (%+v), want it closed with exit 5", closed.Classification, closed.Acknowledgement)
	}
	started := first.recorded()[0]
	witnesses := second.recorded()
	if len(witnesses) == 0 || witnesses[0] != started {
		t.Errorf("the second web's Run witnesses = %+v, want the first web's start %+v retained again", witnesses, started)
	}
	if started.PodUID != executioncontrol.PodUID(pod.UID) || started.ProcessIdentity != executioncontrol.ProcessIdentity("job-v1:"+string(job.UID)) {
		t.Errorf("the start names %s/%s, not the Job's pod %s and job-v1:%s", started.PodUID, started.ProcessIdentity, pod.UID, job.UID)
	}
}

// TestLiveJobRuntimeExactGet runs a Run-owned exact get as a step Job on a
// real kubelet. What no unit tier can say: the
// launcher in the deployed image writes the command's stdout to the answer
// directory, the node's deployed artifact daemon serves it to this process
// after the outcome is recorded, and the kubelet's log of main, the command's
// stderr, reaches the step's stderr. A second web then runs the same
// execution on the same container: it is answered from the ledger and the
// answer directory, under the same Job.
//
//	K8S_TEST_NAMESPACE=<throwaway> go test -tags live \
//	  -run '^TestLiveJobRuntimeExactGet$' -v -count=1 -timeout 10m ./atc/worker/jetbridge/
//
// from a pod in the cluster (the step pod must reach this process).
func TestLiveJobRuntimeExactGet(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	f := newLiveExactJobFixture(t, ctx, "aaaa")
	first := f.preparer()
	handle := "live-job-exact-get-" + time.Now().Format("150405")
	metadata := db.ContainerMetadata{Type: db.ContainerTypeGet, StepName: "job-exact-get"}
	owner := db.NewFixedHandleContainerOwner(handle)
	spec := runtime.ContainerSpec{TeamID: 1, Type: db.ContainerTypeGet, ImageSpec: runtime.ImageSpec{ImageURL: "docker:///busybox"}}
	// The command answers with what it read, the envelope's stdin. That it
	// ran once is shown below by the Job: the second web's answer comes under
	// the same Job UID, and a Job runs its command in one pod, once.
	request := `{"source":{"uri":"https://example.invalid/secret-in-request"},"version":{"ref":"abc"}}`
	command := runtime.ProcessSpec{Path: "/bin/sh", Args: []string{"-c",
		`echo fetching >&2; printf '{"version":{"ref":"abc"},"metadata":[],"request":%s}' "$(cat)"`}}
	want := `{"version":{"ref":"abc"},"metadata":[],"request":` + request + `}`

	container, _, err := f.web(t, first).FindOrCreateContainer(ctx, owner, metadata, spec, nil)
	if err != nil {
		t.Fatalf("FindOrCreateContainer: %v", err)
	}
	jobName := jetbridge.GeneratePodName(metadata, handle)
	t.Cleanup(func() { cleanupStepJob(t, f.clientset, f.namespace, jobName) })

	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	process, err := container.Run(ctx, command, runtime.ProcessIO{Stdin: strings.NewReader(request), Stdout: stdout, Stderr: stderr})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	result, err := process.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v (stderr: %s)", err, stderr.String())
	}
	if result.ExitStatus != 0 {
		t.Fatalf("exit = %d (stderr: %s)", result.ExitStatus, stderr.String())
	}
	if stdout.String() != want {
		t.Errorf("answer = %q, want %q", stdout.String(), want)
	}
	if !strings.Contains(stderr.String(), "fetching") {
		t.Errorf("stderr = %q: the command's log did not reach the step's stderr", stderr.String())
	}

	job, err := f.clientset.BatchV1().Jobs(f.namespace).Get(ctx, jobName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the step's Job is not there: %v", err)
	}
	if text := jobSpecText(job); strings.Contains(text, "secret-in-request") {
		t.Error("the request reached the Job's pod spec")
	}
	closed, pod := f.classifyOnPodNode(t, ctx, jobName)
	if !closed.Classification.Authoritative() || closed.Acknowledgement == nil || closed.Acknowledgement.Outcome == nil || closed.Acknowledgement.Outcome.ExitCode != 0 {
		t.Errorf("the node classifies the execution %s (%+v), want it closed with exit 0", closed.Classification, closed.Acknowledgement)
	}
	witnesses := first.recorded()
	if len(witnesses) != 2 || witnesses[0].Kind != executioncontrol.AcknowledgementStart || witnesses[1].Kind != executioncontrol.AcknowledgementFinish {
		t.Fatalf("Run witnesses = %+v, want a start and a finish", witnesses)
	}
	started := witnesses[0]
	if started.PodUID != executioncontrol.PodUID(pod.UID) || started.ProcessIdentity != executioncontrol.ProcessIdentity("job-v1:"+string(job.UID)) {
		t.Errorf("the start names %s/%s, not the Job's pod %s and job-v1:%s", started.PodUID, started.ProcessIdentity, pod.UID, job.UID)
	}

	// Another web, the same execution on the same container: nothing runs
	// again, and the answer comes with the ledger's outcome.
	second := f.preparer()
	resumed, _, err := f.web(t, second).FindOrCreateContainer(ctx, owner, metadata, spec, nil)
	if err != nil {
		t.Fatalf("the second web's FindOrCreateContainer: %v", err)
	}
	if _, err := resumed.Attach(ctx, handle, runtime.ProcessIO{}); err == nil {
		t.Error("the second web's Attach answered a finished get from its exit status, with no answer")
	}
	again := &bytes.Buffer{}
	process, err = resumed.Run(ctx, command, runtime.ProcessIO{Stdin: strings.NewReader(request), Stdout: again, Stderr: io.Discard})
	if err != nil {
		t.Fatalf("the second web's Run: %v", err)
	}
	result, err = process.Wait(ctx)
	if err != nil {
		t.Fatalf("the second web's Wait: %v", err)
	}
	if result.ExitStatus != 0 {
		t.Errorf("the second web's exit = %d, want 0 from the ledger", result.ExitStatus)
	}
	if again.String() != want {
		t.Errorf("the second web's answer = %q, want %q", again.String(), want)
	}
	after, err := f.clientset.BatchV1().Jobs(f.namespace).Get(ctx, jobName, metav1.GetOptions{})
	if err != nil || after.UID != job.UID {
		t.Fatalf("the step's Job was replaced rather than resumed: %v", err)
	}
	if pods, err := f.clientset.CoreV1().Pods(f.namespace).List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/job-name=" + jobName}); err != nil || len(pods.Items) != 1 || pods.Items[0].UID != pod.UID {
		t.Errorf("the Job's pods after the second web: %d (%v), want the one pod %s that ran the command", len(pods.Items), err, pod.UID)
	}
	if retained := second.recorded(); len(retained) == 0 || retained[0] != started {
		t.Errorf("the second web's Run witnesses = %+v, want the first web's start %+v retained again", retained, started)
	}
}

// TestLiveJobRuntimeExactGetStop aborts a started exact get on a real
// kubelet. The stop is the task's (TestLiveJobRuntimeExactTaskStop): the
// pod's deadline is cut, the kubelet SIGTERMs the launcher, and the outcome
// is read from the launcher's record on the kept pod. What a get does
// differently is what its step is told: its own cancellation and no exit, as
// on the exec runtime, while the node holds how the command ended.
//
//	K8S_TEST_NAMESPACE=<throwaway> go test -tags live \
//	  -run '^TestLiveJobRuntimeExactGetStop$' -v -count=1 -timeout 10m ./atc/worker/jetbridge/
//
// from a pod in the cluster (the step pod must reach this process).
func TestLiveJobRuntimeExactGetStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	f := newLiveExactJobFixture(t, ctx, "bbbb")
	preparer := f.preparer()
	handle := "live-job-exact-get-stop-" + time.Now().Format("150405")
	metadata := db.ContainerMetadata{Type: db.ContainerTypeGet, StepName: "job-exact-get-stop"}
	container, _, err := f.web(t, preparer).FindOrCreateContainer(ctx, db.NewFixedHandleContainerOwner(handle), metadata,
		runtime.ContainerSpec{TeamID: 1, Type: db.ContainerTypeGet, ImageSpec: runtime.ImageSpec{ImageURL: "docker:///busybox"}}, nil)
	if err != nil {
		t.Fatalf("FindOrCreateContainer: %v", err)
	}
	jobName := jetbridge.GeneratePodName(metadata, handle)
	t.Cleanup(func() { cleanupStepJob(t, f.clientset, f.namespace, jobName) })

	stepCtx, abort := context.WithCancel(ctx)
	defer abort()
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	process, err := container.Run(stepCtx, runtime.ProcessSpec{
		Path: "/bin/sh", Args: []string{"-c", "echo fetching >&2; exec sleep 600"},
	}, runtime.ProcessIO{Stdin: strings.NewReader(`{"version":{"ref":"abc"}}`), Stdout: stdout, Stderr: stderr})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	type waited struct {
		result runtime.ProcessResult
		err    error
	}
	done := make(chan waited, 1)
	go func() {
		result, err := process.Wait(stepCtx)
		done <- waited{result, err}
	}()

	// Abort once the start is recorded: the command is running.
	deadline := time.Now().Add(3 * time.Minute)
	for len(preparer.recorded()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the start was never recorded")
		}
		time.Sleep(500 * time.Millisecond)
	}
	abort()
	var finished waited
	select {
	case finished = <-done:
	case <-time.After(2 * time.Minute):
		t.Fatal("Wait did not return after the abort")
	}
	if !errors.Is(finished.err, context.Canceled) {
		t.Errorf("Wait: %v, want the step's cancellation", finished.err)
	}
	if errors.Is(finished.err, jetbridge.ErrExactOutcomeUnresolved) {
		t.Errorf("Wait: %v: the stopped get's outcome is unresolved", finished.err)
	}
	if finished.result != (runtime.ProcessResult{}) {
		t.Errorf("result = %+v: a cancelled get reported an exit", finished.result)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q: a stopped get was given an answer", stdout.String())
	}

	closed, pod := f.classifyOnPodNode(t, ctx, jobName)
	if !closed.Classification.Authoritative() || closed.Acknowledgement == nil || closed.Acknowledgement.Outcome == nil || closed.Acknowledgement.Outcome.ExitCode != 143 {
		t.Errorf("the node classifies the execution %s (%+v), want it closed with exit 143 from the command SIGTERM ended",
			closed.Classification, closed.Acknowledgement)
	}
	if pod.DeletionTimestamp != nil {
		t.Error("the stop deleted the pod that witnesses the outcome")
	}
	witnesses := preparer.recorded()
	if last := witnesses[len(witnesses)-1]; last.Outcome == nil || last.Outcome.ExitCode != 143 {
		t.Errorf("the Run's last witness = %+v, want the stop's outcome, exit 143", last)
	}
}

func mainExitStatus(pod corev1.Pod) (int32, bool) {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == "main" && status.State.Terminated != nil {
			return status.State.Terminated.ExitCode, true
		}
	}
	return 0, false
}

func jobSpecText(job *batchv1.Job) string {
	var text strings.Builder
	for _, c := range append(job.Spec.Template.Spec.InitContainers, job.Spec.Template.Spec.Containers...) {
		text.WriteString(strings.Join(c.Command, " "))
		text.WriteString(strings.Join(c.Args, " "))
		for _, env := range c.Env {
			text.WriteString(env.Value)
		}
	}
	return text.String()
}

// ownPodIP is the address a step pod can reach this process on: the live
// tier runs as a pod in the cluster. Off-cluster there is no such address
// and the envelope cannot be served, so the test is skipped.
func ownPodIP(t *testing.T) string {
	t.Helper()
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	if host == "" {
		t.Skip("not running in the cluster: a step pod cannot reach this process to fetch its envelope")
	}
	conn, err := net.Dial("udp", net.JoinHostPort(host, "443"))
	if err != nil {
		t.Skipf("no route to the API server: %v", err)
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String()
}
