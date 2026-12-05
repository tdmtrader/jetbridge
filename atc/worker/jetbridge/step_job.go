package jetbridge

// The job step runtime (Config.StepRuntime == StepRuntimeJob).
//
// A step is one suspended batch/v1 Job whose pod template carries the step's
// command in its own spec, so admission control sees exactly what runs. The
// main container's entrypoint is the launcher, a static binary its own init
// container copies from the jetbridge image into an emptyDir; the launcher
// runs the command, forwards signals to its process group and exits with its
// code. Nothing is ever exec'd into the pod.
//
// Unsuspending the Job starts the step. The exit code is the main container's
// terminated status. Logs are read with pods/log. A resource command's answer
// (its stdout) is written by the launcher into the step's answer directory on
// the node's artifact host path and read back through the artifact daemon.
// Its request JSON, which carries interpolated source and params, never
// appears in a Kubernetes object: the launcher fetches it as the step
// envelope, presenting a projected ServiceAccount token bound to its pod.
// With an https step envelope URL the pod verifies the web against the step
// channel trust anchor, which the web stamps into the Job (docs/adr/0019).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/metric"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/atc/worker/jetbridge/launcher"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

const (
	// launcherVolumeName and launcherMountPath are the emptyDir the launcher
	// init container copies jb-launcher into, mounted read-only in main.
	launcherVolumeName = "jb-launcher"
	launcherMountPath  = "/jb"
	launcherBinary     = "/usr/local/concourse/bin/jb-launcher"
	launcherInitName   = "jb-launcher"

	// stepTrustAnchorPath is where the launcher init writes the step channel
	// trust anchor, in the same emptyDir: one file, which the launcher
	// verifies the web against for the step envelope and a Run's worker for
	// the Run credential pull.
	stepTrustAnchorPath = launcherMountPath + "/step-ca.pem"

	// stepTokenVolumeName mounts the projected ServiceAccount token the
	// launcher presents when fetching the step envelope. Its audience is
	// nothing the API server accepts, so the token grants no Kubernetes
	// access: the default step pod identity stays permissionless.
	stepTokenVolumeName   = "jb-step-token"
	stepTokenMountPath    = "/var/run/jetbridge"
	stepTokenFile         = "token"
	StepTokenAudience     = "jetbridge-step"
	stepTokenExpirySecond = 600

	// answerVolumeName is the host-path directory a resource command's
	// stdout is written to: <artifact host path>/steps/<handle>/answer,
	// which the artifact daemon serves under the key steps/<handle>/answer.
	answerVolumeName = "jb-answer"
	answerMountPath  = "/jb/answer"
	answerSubdir     = "answer"
	answerFile       = "stdout"

	// runtimeLabelKey marks a pod built by the job runtime. A web that finds
	// a step pod without it was built by the exec runtime.
	runtimeLabelKey = "concourse.ci/runtime"

	// exactExecutionLabelKey names the exact execution a step Job (and its
	// pod) runs. The reaper keeps such a Job while its build runs, as an
	// exec runtime pause pod is kept, even once it has lost its pod.
	exactExecutionLabelKey = "concourse.ci/exact-execution"

	// jobNameLabelKey and jobUIDLabelKey are the labels the Job controller
	// stamps on the pods it creates. The web finds a step Job's pod by the
	// UID: a Job of the same name that went before may still have a pod the
	// garbage collector has not taken, and that pod is not this step's.
	jobNameLabelKey = "batch.kubernetes.io/job-name"
	jobUIDLabelKey  = "batch.kubernetes.io/controller-uid"

	// stepJobTerminationGrace is how long the launcher's process group has to
	// finish after SIGTERM before the kubelet kills it. It covers the
	// launcher's own kill grace.
	stepJobTerminationGrace int64 = 30

	// stepJobPodAppearTimeout bounds how long the web waits for the Job
	// controller to create the pod after the Job is unsuspended.
	stepJobPodAppearTimeout = 2 * time.Minute
)

// exactExecution reports whether this container's step is a Run-owned exact
// execution: admitted under an execution control envelope on a worker whose
// output plane is reachable. It runs on whichever step runtime the web is
// configured with (jobRuntime); what differs under the job runtime is in
// exact_job_wait.go.
func (c *Container) exactExecution() bool {
	return c.containerSpec.ExecutionControl != nil && c.outputControls != nil
}

// jobRuntime reports whether this container runs its step as a Job: every
// step the web starts under the job step runtime does, an ordinary step and a
// Run-owned exact execution of any kind alike. A looked-up container is the
// exception: it is a pod someone else started, which this web runs nothing in
// and under job refuses to intercept (Container.InterceptRefusal).
func (c *Container) jobRuntime() bool {
	return c.config.StepRuntime == StepRuntimeJob && !c.lookedUp
}

// answerComesWithOutcome reports whether this container's step is an exact
// resource command on the job runtime. Its exit status alone is never its
// result: the answer is read with the outcome the ledger holds, which only
// Run's resume of its step Job does (exact_job_wait.go: reportLedgerOutcome).
// So Attach never answers for one from a recorded exit status.
func (c *Container) answerComesWithOutcome() bool {
	return c.jobRuntime() && c.exactExecution() && c.resourceStep()
}

// stepJobPodAnswers reports whether a step Job's pod runs a resource command:
// buildStepJob gives the answer directory to exactly those. The kind is read
// off the pod because a Run's recovery of an outcome has only the pod, no
// container (exact_job_recovery.go), and it and the step's own Wait must
// record the same exit for a start never delivered: the ledger refuses a
// second outcome that differs from the first.
func stepJobPodAnswers(pod *corev1.Pod) bool {
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == answerVolumeName {
			return true
		}
	}
	return false
}

// stepAnswerKey is the artifact key the daemon serves a step's answer
// directory under, given the name of its step directory.
func stepAnswerKey(stepDirectory string) string {
	return "steps/" + stepDirectory + "/" + answerSubdir
}

// buildStepJob composes the suspended Job for one step. The pod template is
// composePod's pod with the launcher in front of the command, the launcher init
// and its emptyDir, the projected token (when the step has an envelope), the
// answer directory (for a resource command) and the declared sidecars as
// native sidecars, which end when main does. The finished template passes the
// step pod admission once, under the allowance composePod resolved: it is the
// job runtime's only admission at creation. The allowance is handed back, with
// a refusal too, for the re-admission of a step Job the step comes back to
// (step_pod_readmission.go), so the build is looked up once.
func (c *Container) buildStepJob(spec runtime.ProcessSpec, hasEnvelope bool) (*batchv1.Job, privilegeAllowance, error) {
	if c.config.LauncherImage == "" {
		return nil, privilegeAllowance{}, errors.New("job step runtime: no launcher image configured")
	}
	launcherArgs := []string{}
	// anchored says the step reaches the web over the step channel's TLS, and
	// so is given the trust anchor to verify the web against.
	anchored := false
	if hasEnvelope {
		if c.config.StepEnvelopeURL == "" {
			return nil, privilegeAllowance{}, errors.New("job step runtime: no step envelope URL configured")
		}
		launcherArgs = append(launcherArgs,
			"--envelope-url="+c.config.StepEnvelopeURL,
			"--token-file="+filepath.Join(stepTokenMountPath, stepTokenFile))
		var err error
		if anchored, err = c.config.stepChannelAnchored(); err != nil {
			return nil, privilegeAllowance{}, fmt.Errorf("job step runtime: %w", err)
		}
		if anchored {
			launcherArgs = append(launcherArgs, "--ca-file="+stepTrustAnchorPath)
		}
	}
	resource := c.resourceStep()
	if resource {
		launcherArgs = append(launcherArgs, "--stdout-file="+filepath.Join(answerMountPath, answerFile))
	}
	launcherArgs = append(launcherArgs, "--")
	launcherArgs = append(launcherArgs, spec.Path)
	launcherArgs = append(launcherArgs, spec.Args...)

	pod, allowance, err := c.composePod(spec, []string{filepath.Join(launcherMountPath, "jb-launcher")}, launcherArgs)
	if err != nil {
		return nil, allowance, err
	}
	pod.Labels[runtimeLabelKey] = StepRuntimeJob

	allowEscalation := false
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
		Name:         launcherVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	})
	// The launcher init runs the launcher itself, from the jetbridge image:
	// it copies its own binary into the emptyDir, writes the trust anchor it
	// is handed in its environment beside it, and opens the answer directory.
	// No shell and no tool of the image's is involved (launcher/install.go).
	installArgs := []string{launcher.InstallMode, "--to=" + filepath.Join(launcherMountPath, "jb-launcher")}
	launcherInit := corev1.Container{
		Name:            launcherInitName,
		Image:           c.config.LauncherImage,
		ImagePullPolicy: corev1.PullIfNotPresent,
		VolumeMounts:    []corev1.VolumeMount{{Name: launcherVolumeName, MountPath: launcherMountPath}},
		SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: &allowEscalation},
	}
	if anchored {
		// The anchor is a public certificate, so it is a literal of the pod
		// spec: fixed when the pod is created, and nothing in the cluster can
		// change it under the pod afterwards. Main mounts the emptyDir
		// read-only, so the step cannot change the file either.
		installArgs = append(installArgs, "--trust-anchor-file="+stepTrustAnchorPath)
		launcherInit.Env = []corev1.EnvVar{{Name: launcher.TrustAnchorEnv, Value: escapeKubernetesExpansion(c.config.StepChannelCA)}}
	}
	if resource {
		// The kubelet creates the answer directory root-owned; the launcher
		// init, which runs as the jetbridge image's root, opens it so a
		// resource image running as another user can write its answer.
		installArgs = append(installArgs, "--open-dir="+answerMountPath)
		launcherInit.VolumeMounts = append(launcherInit.VolumeMounts, corev1.VolumeMount{Name: answerVolumeName, MountPath: answerMountPath})
	}
	launcherInit.Command = append([]string{launcherBinary}, installArgs...)
	// The launcher init goes after every other init: the cleanup init
	// recreates the step directory, so the answer directory it opens must
	// be opened after that.
	pod.Spec.InitContainers = append(pod.Spec.InitContainers, launcherInit)

	main := &pod.Spec.Containers[0]
	// The step's command and env now reach the kubelet in the pod spec rather
	// than through exec, and the kubelet expands $(VAR) and collapses $$ in
	// both. Doubling every $ makes it hand the launcher the text as written.
	// A task's params are not escaped: they are read from the step's Secret
	// (step_env_secret.go), and the kubelet expands nothing it reads from one.
	for i := range main.Args {
		main.Args[i] = escapeKubernetesExpansion(main.Args[i])
	}
	for i := range main.Env {
		if main.Env[i].ValueFrom != nil {
			continue
		}
		main.Env[i].Value = escapeKubernetesExpansion(main.Env[i].Value)
	}
	main.VolumeMounts = append(main.VolumeMounts, corev1.VolumeMount{Name: launcherVolumeName, MountPath: launcherMountPath, ReadOnly: true})
	if hasEnvelope {
		expiry := int64(stepTokenExpirySecond)
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: stepTokenVolumeName,
			VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
					Audience:          StepTokenAudience,
					ExpirationSeconds: &expiry,
					Path:              stepTokenFile,
				}}},
			}},
		})
		main.VolumeMounts = append(main.VolumeMounts, corev1.VolumeMount{Name: stepTokenVolumeName, MountPath: stepTokenMountPath, ReadOnly: true})
	}
	if c.pullsRunCredential() {
		pull, err := c.runCredentialPullEnv(hasEnvelope, anchored)
		if err != nil {
			return nil, allowance, err
		}
		// Last, so nothing before them in the list overrides them.
		main.Env = append(main.Env, pull...)
	}
	if resource {
		if c.config.ArtifactDaemonHostPath == "" {
			return nil, allowance, errors.New("job step runtime: a resource command's answer needs the artifact daemon host path")
		}
		dirType := corev1.HostPathDirectoryOrCreate
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: answerVolumeName,
			VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
				Path: filepath.Join(stepHostPath(c.config.ArtifactDaemonHostPath, c.stepDirectory()), answerSubdir),
				Type: &dirType,
			}},
		})
		main.VolumeMounts = append(main.VolumeMounts, corev1.VolumeMount{Name: answerVolumeName, MountPath: answerMountPath})
	}
	// A task's command ran on a TTY under the exec runtime; keeping one
	// keeps its output the same (colour, width) without any exec session.
	if spec.TTY != nil {
		main.TTY = true
	}

	// Declared sidecars become native sidecars: init containers with
	// restartPolicy Always, placed after every ordinary init so they start
	// once the inputs are staged, and stopped by the kubelet once main
	// exits. A Job's pod would otherwise never complete.
	if len(pod.Spec.Containers) > 1 {
		always := corev1.ContainerRestartPolicyAlways
		for _, sidecar := range pod.Spec.Containers[1:] {
			sidecar.RestartPolicy = &always
			pod.Spec.InitContainers = append(pod.Spec.InitContainers, sidecar)
		}
		pod.Spec.Containers = pod.Spec.Containers[:1]
	}
	pod.Spec.TerminationGracePeriodSeconds = new(int64)
	*pod.Spec.TerminationGracePeriodSeconds = stepJobTerminationGrace
	if err := validatePodVolumeMounts(pod); err != nil {
		return nil, allowance, err
	}
	// The finished template is the job runtime's one admission at creation:
	// the answer directory's host path and the privilege gate, under the
	// allowance composePod resolved with the identity, so the build is looked
	// up once.
	if err := c.refuseLiteralParams(pod); err != nil {
		return nil, allowance, err
	}
	if err := admitStepPod(pod, c.stepPodRoots(), allowance); err != nil {
		return nil, allowance, err
	}

	suspend := true
	one := int32(1)
	zero := int32(0)
	// A disrupted pod (eviction, preemption, node drain) fails the Job
	// outright rather than being replaced: a replacement would run the
	// command a second time.
	failurePolicy := &batchv1.PodFailurePolicy{Rules: []batchv1.PodFailurePolicyRule{{
		Action:          batchv1.PodFailurePolicyActionFailJob,
		OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue}},
	}}}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        c.podName,
			Namespace:   c.config.Namespace,
			Labels:      pod.Labels,
			Annotations: pod.Annotations,
		},
		Spec: batchv1.JobSpec{
			Suspend:          &suspend,
			Parallelism:      &one,
			Completions:      &one,
			BackoffLimit:     &zero,
			PodFailurePolicy: failurePolicy,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: pod.Labels, Annotations: pod.Annotations},
				Spec:       pod.Spec,
			},
		},
	}
	return job, allowance, nil
}

// pullsRunCredential reports whether this step's command may be a Run's
// result producer, which under the job step runtime asks the web for its
// Run's credential (run_credential_handler.go): an exact task. A resource
// command is never one, and an ordinary build's task has no Run.
func (c *Container) pullsRunCredential() bool {
	return c.exactExecution() && c.metadata.Type == db.ContainerTypeTask
}

// reservedRunParam refuses an exact task whose params name a variable by
// which the runtime tells a Run's worker how to get its credential. The
// worker pulls when it finds the URL in its environment, so a template's
// param of that name would turn a pinned worker from its socket to a URL the
// template chose, on the exec step runtime, and on job would contend with
// what the runtime sets. It is one rule for both step runtimes, asked before
// either starts anything (Container.Run).
func (c *Container) reservedRunParam() error {
	if !c.pullsRunCredential() {
		return nil
	}
	for _, param := range c.containerSpec.Params {
		switch param.Name {
		case RunCredentialURLEnv, StepTokenFileEnv, StepCAFileEnv:
			return fmt.Errorf("the task param %q has the name of a variable the runtime sets on a Run's task; rename the param", param.Name)
		}
	}
	return nil
}

// runCredentialPullEnv is how an exact task's command learns where to ask
// for its Run's credential, which file holds the pod's step token, and, over
// the step channel's TLS, which file holds the trust anchor to verify the web
// against: variables on its main container. None is a secret -- a URL of the
// web's and paths in the pod -- so they are literals in the pod spec, not
// entries of the step's params Secret. The token they point at is the
// projected one the launcher fetched its envelope with, so the step must have
// an envelope; the anchor is the file the launcher verified the web against.
//
// The trust anchor's variable is set only with an https URL: the worker
// refuses a CA file given with any other.
//
// The names are the runtime's: a task param of any of them is refused before
// the step runs, on either step runtime (reservedRunParam).
func (c *Container) runCredentialPullEnv(hasEnvelope, anchored bool) ([]corev1.EnvVar, error) {
	if !hasEnvelope {
		return nil, errors.New("job step runtime: an exact task has no step token to ask for its Run's credential with")
	}
	if err := c.reservedRunParam(); err != nil {
		return nil, err
	}
	credentialURL, err := c.config.RunCredentialURL()
	if err != nil {
		return nil, fmt.Errorf("job step runtime: %w", err)
	}
	pull := []corev1.EnvVar{
		{Name: RunCredentialURLEnv, Value: escapeKubernetesExpansion(credentialURL)},
		{Name: StepTokenFileEnv, Value: filepath.Join(stepTokenMountPath, stepTokenFile)},
	}
	if anchored {
		pull = append(pull, corev1.EnvVar{Name: StepCAFileEnv, Value: stepTrustAnchorPath})
	}
	return pull, nil
}

// createStepJob creates the suspended Job, then unsuspends it, and reports
// whether it created one.
//
// A Job of this name may exist already. If its pod is running, it is this
// step's, started by a web that died before it could follow it: it is left
// alone and followed. If its pod has finished, or it never got a pod (a web
// that died between creating and unsuspending it), it is a previous
// invocation on this handle (a repeated check reuses its container) or a
// start that never happened: the Job is deleted and a new one created, as the
// exec runtime replaces a terminal pause pod.
//
// A running Job is followed only once it passes the step pod admission again,
// under the allowance this step's own composition resolved (readmitStepJob):
// one the privilege gate now refuses is deleted, and the step fails.
//
// publish, when set, makes the step envelope available. A step envelope is
// the launcher's leave to start the command, so it is published only for a
// Job this step may run: a new one once it exists and before it is
// unsuspended, so its pod, which only the unsuspend lets the Job controller
// make, never asks for nothing; a running one only once it has passed
// re-admission, as its pod may be waiting for the envelope now, and a command
// that has begun cannot be stopped by a refusal after it.
func (c *Container) createStepJob(ctx context.Context, job *batchv1.Job, allowance privilegeAllowance, publish func()) (bool, error) {
	logger := lagerctx.FromContext(ctx).Session("create-step-job", lagerData(c))
	for attempt := 0; ; attempt++ {
		created, err := c.clientset.BatchV1().Jobs(c.config.Namespace).Create(ctx, job, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			if attempt > 0 {
				return false, fmt.Errorf("step job %q still exists after its deletion", job.Name)
			}
			existing, finished, err := c.stepJobFinished(ctx)
			if err != nil {
				return false, err
			}
			if !finished {
				// The Job may be a repeat's, made by a web before this one:
				// its step directory is the step's.
				c.followStepDirectory(existing.Annotations)
				if err := c.readmitStepJob(ctx, existing, allowance); err != nil {
					return false, err
				}
				if publish != nil {
					publish()
				}
				logger.Info("following-existing-step-job")
				return false, nil
			}
			logger.Info("replacing-finished-step-job")
			if err := c.replaceFinishedStepJob(ctx, existing.UID); err != nil {
				return false, err
			}
			continue
		}
		if err != nil {
			return false, fmt.Errorf("create step job: %w", err)
		}
		if err := c.launchCreatedStepJob(ctx, created, publish); err != nil {
			return false, err
		}
		return true, nil
	}
}

// launchCreatedStepJob takes a step Job this web has just created, suspended,
// to the point where it may have a pod: the container remembers it, its
// params Secret exists, its envelope is published, and it is unsuspended.
func (c *Container) launchCreatedStepJob(ctx context.Context, created *batchv1.Job, publish func()) error {
	logger := lagerctx.FromContext(ctx).Session("create-step-job", lagerData(c))
	if created.Spec.Suspend == nil || !*created.Spec.Suspend {
		return errors.New("step job was not created suspended")
	}
	// The Job is suspended: nothing of it runs yet. A pod of an earlier
	// run of the step may be there with no Job of this name (an
	// interrupted Wait deletes its Job on the way out, and the pod is
	// still terminating). This Job is then never started: it is deleted
	// again, and the step ends with that pod's interruption
	// (earlier_run.go). An exact execution is never repeated in place and
	// is asked nothing here (repeatedInPlace).
	if lost := c.earlierRunLeft(ctx, created.UID); lost != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if delErr := deleteStepJob(cleanupCtx, c.clientset, c.config.Namespace, created.Name, created.UID); delErr != nil {
			logger.Error("failed-to-delete-step-job-not-started-beside-an-earlier-run", delErr)
		}
		cancel()
		return lost
	}
	c.madeRun.Store(true)
	c.mu.Lock()
	c.jobUID = created.UID
	c.jobPodName = ""
	c.mu.Unlock()
	// The task's params Secret, owned by the Job, before the Job can have
	// a pod that reads it. A Job whose Secret cannot be made never ran,
	// and is deleted.
	if err := c.ensureStepJobEnvSecret(ctx, created.Name, created.UID); err != nil {
		if delErr := deleteStepJob(ctx, c.clientset, c.config.Namespace, created.Name, created.UID); delErr != nil {
			logger.Error("failed-to-delete-step-job-without-its-secret", delErr)
		}
		c.mu.Lock()
		c.jobUID = ""
		c.mu.Unlock()
		return err
	}
	if publish != nil {
		publish()
	}
	// The Job that is started is the one made and looked beside above:
	// the patch names its UID, and the API server refuses it for a Job
	// of this name that is another.
	patch := []byte(fmt.Sprintf(`{"metadata":{"uid":%q},"spec":{"suspend":false}}`, string(created.UID)))
	if _, err := c.clientset.BatchV1().Jobs(c.config.Namespace).Patch(ctx, created.Name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("unsuspend step job: %w", err)
	}
	return nil
}

// stepJobFinished reads the existing Job of this step's name and reports
// whether it has run its course, or never started (stepJobDone).
func (c *Container) stepJobFinished(ctx context.Context) (*batchv1.Job, bool, error) {
	existing, err := c.stepJob(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("reading the existing step job: %w", err)
	}
	finished, err := c.stepJobDone(ctx, existing)
	return existing, finished, err
}

// stepJobDone reports whether a step Job has run its course, or never started:
// its pod is terminal, the Job itself is complete or failed, or it is still
// suspended with no pod, which no web is about to unsuspend.
func (c *Container) stepJobDone(ctx context.Context, existing *batchv1.Job) (bool, error) {
	pod, err := findPodOfJob(ctx, c.clientset, c.config.Namespace, c.podName, existing.UID)
	if err == nil {
		_, done := podExitCode(pod)
		return done, nil
	}
	if !errors.Is(err, errJobPodNotFound) {
		return false, err
	}
	for _, condition := range existing.Status.Conditions {
		if (condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed) && condition.Status == corev1.ConditionTrue {
			return true, nil
		}
	}
	return existing.Spec.Suspend != nil && *existing.Spec.Suspend, nil
}

// replaceFinishedStepJob deletes the finished Job and waits for it and its
// pod to be gone, so the pod that follows is a new one and the name is free.
// uid is the Job that was judged finished, and only that Job is deleted: one
// made under the name since was judged by nobody.
func (c *Container) replaceFinishedStepJob(ctx context.Context, uid types.UID) error {
	if err := deleteStepJob(ctx, c.clientset, c.config.Namespace, c.podName, uid); err != nil {
		return err
	}
	c.mu.Lock()
	c.jobPodName, c.jobUID = "", ""
	c.mu.Unlock()
	deadline := time.Now().Add(time.Minute)
	for {
		job, err := c.clientset.BatchV1().Jobs(c.config.Namespace).Get(ctx, c.podName, metav1.GetOptions{})
		jobGone := apierrors.IsNotFound(err) || (err == nil && job.UID != uid)
		if err != nil && !jobGone {
			return fmt.Errorf("waiting for the finished step job to go: %w", err)
		}
		_, err = findPodOfJob(ctx, c.clientset, c.config.Namespace, c.podName, uid)
		podGone := errors.Is(err, errJobPodNotFound)
		if jobGone && podGone {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the finished step job %q (job gone: %v, pod gone: %v) is still present a minute after its deletion", c.podName, jobGone, podGone)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// deleteStepJob deletes a step's Job and, through it, its pod. A step pod
// is never deleted on its own: the Job controller would create another, and
// that would run the command a second time. Background propagation: the
// call returns at once and the pod receives its termination grace.
//
// With a uid, only the Job of that UID is deleted. A Job recreated under the
// same name is another step's: the API server refuses the delete with a
// Conflict, which is taken as the Job being gone already -- as it is, and a
// pod it owned goes with it through the garbage collector.
func deleteStepJob(ctx context.Context, clientset kubernetes.Interface, namespace, name string, uid types.UID) error {
	propagation := metav1.DeletePropagationBackground
	opts := metav1.DeleteOptions{PropagationPolicy: &propagation}
	if uid != "" {
		opts.Preconditions = metav1.NewUIDPreconditions(string(uid))
	}
	err := clientset.BatchV1().Jobs(namespace).Delete(ctx, name, opts)
	if apierrors.IsNotFound(err) || (uid != "" && apierrors.IsConflict(err)) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete step job %s: %w", name, err)
	}
	return nil
}

// owningStepJob is the name of the step Job that owns a pod, or "" for a pod
// no Job owns (an exec-runtime pause pod).
func owningStepJob(pod metav1.ObjectMeta) string {
	name, _ := owningStepJobRef(pod)
	return name
}

// owningStepJobRef is the name and UID of the step Job that owns a pod.
func owningStepJobRef(pod metav1.ObjectMeta) (string, types.UID) {
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == "Job" && owner.APIVersion == "batch/v1" {
			return owner.Name, owner.UID
		}
	}
	return "", ""
}

// deleteStepPod deletes a step pod the right way for its runtime: through
// its Job when one owns it, directly otherwise. The Job is deleted only if
// it is still the one the pod's owner reference names.
func deleteStepPod(ctx context.Context, clientset kubernetes.Interface, namespace string, pod metav1.ObjectMeta, opts metav1.DeleteOptions) error {
	if job, uid := owningStepJobRef(pod); job != "" {
		return deleteStepJob(ctx, clientset, namespace, job, uid)
	}
	return clientset.CoreV1().Pods(namespace).Delete(ctx, pod.Name, opts)
}

// errJobPodNotFound is the error findJobPod returns while the Job controller has
// not created the pod yet.
var errJobPodNotFound = errors.New("step job has no pod yet")

// stepJob reads the step's Job, remembering its UID.
func (c *Container) stepJob(ctx context.Context) (*batchv1.Job, error) {
	job, err := c.clientset.BatchV1().Jobs(c.config.Namespace).Get(ctx, c.podName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.jobUID = job.UID
	c.mu.Unlock()
	return job, nil
}

// findJobPod returns the pod the step's Job owns: the pod labelled with the
// Job's UID, not merely its name. A Job with backoffLimit 0 and one
// completion owns at most one pod; a second one is reported rather than
// chosen between, because two pods means the command may have run twice.
func (c *Container) findJobPod(ctx context.Context) (*corev1.Pod, error) {
	c.mu.RLock()
	uid := c.jobUID
	c.mu.RUnlock()
	if uid == "" {
		job, err := c.stepJob(ctx)
		if apierrors.IsNotFound(err) {
			return nil, errJobPodNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("reading the step job: %w", err)
		}
		uid = job.UID
	}
	return findPodOfJob(ctx, c.clientset, c.config.Namespace, c.podName, uid)
}

func findPodOfJob(ctx context.Context, clientset kubernetes.Interface, namespace, name string, uid types.UID) (*corev1.Pod, error) {
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: jobUIDLabelKey + "=" + string(uid),
	})
	if err != nil {
		return nil, fmt.Errorf("list step job pods: %w", err)
	}
	switch len(pods.Items) {
	case 0:
		return nil, errJobPodNotFound
	case 1:
		return &pods.Items[0], nil
	default:
		names := make([]string, 0, len(pods.Items))
		for _, pod := range pods.Items {
			names = append(names, pod.Name)
		}
		return nil, fmt.Errorf("step job %q owns %d pods %v: the command may have run more than once", name, len(pods.Items), names)
	}
}

// awaitJobPod waits for the Job controller to create the step's pod.
func (c *Container) awaitJobPod(ctx context.Context) (*corev1.Pod, error) {
	deadline := time.Now().Add(stepJobPodAppearTimeout)
	wait := 200 * time.Millisecond
	for {
		pod, err := c.findJobPod(ctx)
		if err == nil {
			c.mu.Lock()
			c.jobPodName = pod.Name
			c.mu.Unlock()
			c.followStepDirectory(pod.Annotations)
			c.noteRunFound(pod.Labels)
			return pod, nil
		}
		if !errors.Is(err, errJobPodNotFound) {
			return nil, err
		}
		if time.Now().After(deadline) {
			job, getErr := c.clientset.BatchV1().Jobs(c.config.Namespace).Get(ctx, c.podName, metav1.GetOptions{})
			if getErr != nil {
				return nil, fmt.Errorf("step job %q has no pod after %s and cannot be read: %w", c.podName, stepJobPodAppearTimeout, getErr)
			}
			return nil, fmt.Errorf("step job %q has no pod after %s (active %d, suspended %v)", c.podName, stepJobPodAppearTimeout, job.Status.Active, job.Spec.Suspend != nil && *job.Spec.Suspend)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		if wait < 2*time.Second {
			wait *= 2
		}
	}
}

// resolvePodName is the name of the pod this container's step runs in. Under
// the exec runtime that is the pod the container named; under the job
// runtime it is the Job's pod, found once and remembered.
func (c *Container) resolvePodName(ctx context.Context) (string, error) {
	c.mu.RLock()
	name := c.jobPodName
	c.mu.RUnlock()
	if name != "" {
		return name, nil
	}
	if !c.jobRuntime() {
		return c.podName, nil
	}
	pod, err := c.findJobPod(ctx)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.jobPodName = pod.Name
	c.mu.Unlock()
	return pod.Name, nil
}

// forgetEnvelope drops the step's envelope once its command is over.
func (c *Container) forgetEnvelope() {
	if c.envelopes != nil {
		c.envelopes.Forget(c.podName)
	}
}

func lagerData(c *Container) map[string]any {
	return map[string]any{"handle": c.handle, "job": c.podName}
}

// runAsJob starts the step as a Job. The envelope (the command's stdin) is
// published by createStepJob: for a new Job before it is unsuspended, so its
// pod never asks for something that is not there; for a Job already running
// only once it has passed re-admission, so a pod still waiting for its
// envelope starts nothing the privilege gate refuses.
func (c *Container) runAsJob(ctx context.Context, spec runtime.ProcessSpec, pio runtime.ProcessIO) (runtime.Process, error) {
	processID := c.handle
	if spec.ID != "" {
		processID = spec.ID
	}
	// A pause pod of this step's name was made by a web on the exec step
	// runtime, and is not this web's to run beside (runtime_switch.go).
	if finished, err := c.execRuntimeStep(ctx, processID, pio); finished != nil || err != nil {
		return finished, err
	}
	var stdin []byte
	if pio.Stdin != nil {
		read, err := io.ReadAll(pio.Stdin)
		if err != nil {
			return nil, fmt.Errorf("reading the step's stdin: %w", err)
		}
		stdin = read
	}
	// An exact execution has a life of its own here: its envelope fetch is
	// its start gate, and a Job of its name already there is resumed, never
	// replaced (exact_job_wait.go).
	if c.exactExecution() {
		return c.runExactAsJob(ctx, processID, spec, pio, stdin)
	}
	hasEnvelope := pio.Stdin != nil
	if hasEnvelope && c.envelopes == nil {
		return nil, errors.New("job step runtime: no step envelope store; this worker cannot run a command that reads stdin")
	}
	// Until createStepJob decides which Job this step runs, no envelope of
	// its name is served: one an earlier invocation left would start a Job
	// re-admission has not judged yet.
	if c.envelopes != nil {
		c.envelopes.Forget(c.podName)
	}
	// A run that may not be the step's first writes a step directory of its
	// own; one that finds a Job to follow takes that Job's (earlier_run.go).
	c.nameLaterRunDirectory()
	job, allowance, err := c.buildStepJob(spec, hasEnvelope)
	if err != nil {
		// A step whose own composition is refused may come back to a Job made
		// before the web enforced the privilege gate; that Job is not left
		// running what the step itself could not be admitted to run.
		if retireErr := c.retireUnadmittedStepJob(ctx, allowance); retireErr != nil {
			return nil, retireErr
		}
		return nil, err
	}
	// The envelope is published by createStepJob: before a new Job is
	// unsuspended, and for a running Job only once re-admission admits it,
	// which is what that Job's pod, if it has not fetched yet, needs. A pod
	// that took the envelope from a web before this one runs that command,
	// and this invocation's answer is that command's.
	var publish func()
	if hasEnvelope {
		publish = func() { c.envelopes.Register(c.podName, StepEnvelope{Stdin: stdin}) }
	}
	_, err = c.createStepJob(ctx, job, allowance, publish)
	if err != nil {
		if hasEnvelope {
			c.envelopes.Forget(c.podName)
		}
		// An earlier run's pod in the way is no failure to make a container.
		if _, interrupted := runtime.InterruptionOf(err); !interrupted {
			metric.Metrics.FailedContainers.Inc()
		}
		return nil, wrapIfTransient(err)
	}
	metric.Metrics.ContainersCreated.Inc()
	// The deferred volumes' exec destination is vestigial here: nothing
	// streams through exec under the job runtime.
	c.bindVolumesToPod(c.podName)
	return newJobProcess(processID, c, pio), nil
}

// attachJob resumes a step Job after a web restart. A finished step is
// answered from its pod: the exit-status annotation, or failing that main's
// terminated status, which the kubelet keeps for as long as the pod exists.
// A step still running, or one whose Job the Job controller has not given a
// pod yet, is answered with an error so the engine falls through to Run,
// which finds the existing Job and follows it.
func (c *Container) attachJob(ctx context.Context, processID string) (runtime.Process, error) {
	// An exact resource command's exit status is not all of its result, so
	// nothing about its pod can answer for it here: Run resumes the Job, and
	// reports the ledger's outcome with the answer.
	if c.answerComesWithOutcome() {
		return nil, fmt.Errorf("attach: exact step job %q runs a resource command, whose answer is read with its outcome", c.podName)
	}
	pod, err := c.findJobPod(ctx)
	if err != nil {
		if errors.Is(err, errJobPodNotFound) && !c.exactExecution() {
			if lost := c.stepJobLostItsPod(ctx); lost != nil {
				c.forgetEnvelope()
				return &interruptedProcess{id: processID, err: lost, container: c}, nil
			}
		}
		return nil, fmt.Errorf("attach: %w", err)
	}
	c.mu.Lock()
	c.jobPodName = pod.Name
	c.mu.Unlock()
	c.followStepDirectory(pod.Annotations)
	c.noteRunFound(pod.Labels)
	// A pod lost with its node says so, and the exit the loss left on it is
	// not the command's. An attach error here would send the step to Run,
	// which replaces a finished Job and runs the command again.
	if _, annotated := pod.Annotations[exitStatusAnnotationKey]; !annotated && !c.exactExecution() {
		if lost := interruptionErrorForPod(pod, false, commandMayHaveStarted(pod), nil); lost != nil {
			c.forgetEnvelope()
			return &interruptedProcess{id: processID, err: lost, container: c}, nil
		}
	}
	if statusStr, ok := pod.Annotations[exitStatusAnnotationKey]; ok {
		if status, err := strconv.Atoi(statusStr); err == nil {
			c.forgetEnvelope()
			return &exitedProcess{id: processID, result: runtime.ProcessResult{ExitStatus: status}}, nil
		}
	}
	// An exact execution's exit is its result only once the ledger holds it,
	// and the annotation above is written only then. Anything else falls
	// through to Run, which resumes the Job and asks the ledger
	// (exact_job_wait.go).
	if c.exactExecution() {
		return nil, fmt.Errorf("attach: exact step job %q has no acknowledged outcome to report", c.podName)
	}
	if exit, done := podExitCode(pod); done {
		c.SetProperty(exitStatusPropertyName, strconv.Itoa(exit))
		c.forgetEnvelope()
		return &exitedProcess{id: processID, result: runtime.ProcessResult{ExitStatus: exit}}, nil
	}
	return nil, fmt.Errorf("attach: step job %q is still running in pod %q", c.podName, pod.Name)
}

// stepJobLostItsPod is the interruption of a step Job that its pod failure
// policy failed and whose pod is gone, or nil. The policy's one rule is a
// pod with the DisruptionTarget condition (buildStepJob), so the Job says the
// pod was disrupted; which disruption, and on which node, went with the pod.
// A node that is deleted leaves exactly this: the pod garbage collector marks
// the pod disrupted and deletes it.
func (c *Container) stepJobLostItsPod(ctx context.Context) runtime.InterruptionError {
	job, err := c.stepJob(ctx)
	if err != nil {
		return nil
	}
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue &&
			condition.Reason == batchv1.JobReasonPodFailurePolicy {
			c.noteRunFound(job.Labels)
			return runtime.NewInterruptionError(
				// The command is counted as started: nothing is left to say it was not.
				runtime.Interruption{Reason: runtime.InterruptionEvicted, CommandStarted: true},
				fmt.Errorf("step job %q was failed by its pod failure policy and its pod is gone", c.podName))
		}
	}
	return nil
}

// WebImage is the image the web runs: the container of its own pod that
// runs the `web` command. Under the job step runtime the launcher is copied
// out of it, so the launcher is always the web's own build.
func WebImage(ctx context.Context, clientset kubernetes.Interface, namespace, podName string) (string, error) {
	if podName == "" {
		return "", errors.New("no web pod name")
	}
	pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("reading pod %s/%s: %w", namespace, podName, err)
	}
	for _, container := range pod.Spec.Containers {
		if len(container.Args) > 0 && container.Args[0] == "web" {
			return container.Image, nil
		}
	}
	if len(pod.Spec.Containers) == 1 {
		return pod.Spec.Containers[0].Image, nil
	}
	return "", fmt.Errorf("pod %s/%s has no container running the web command", namespace, podName)
}

// escapeKubernetesExpansion returns s with every $ doubled, so the kubelet's
// $(VAR) expansion of container args and env values yields s unchanged.
func escapeKubernetesExpansion(s string) string {
	return strings.ReplaceAll(s, "$", "$$")
}
