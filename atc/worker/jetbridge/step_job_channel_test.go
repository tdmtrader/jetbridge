package jetbridge

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/atc/worker/jetbridge/launcher"
	"github.com/concourse/concourse/atc/worker/jetbridge/stepchannel"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// What a step Job carries of the step channel: the trust anchor, stamped by
// the web that builds the Job, and where the launcher and a Run's worker find
// it in the pod.

const stepChannelTestURL = "https://web-step.test-ns.svc:8444/runtime/v1/step-envelope"

var stepChannelTestAnchor = sync.OnceValue(func() string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	authority, err := stepchannel.NewAuthority(key, "web-step.test-ns.svc")
	if err != nil {
		panic(err)
	}
	return string(authority.AnchorPEM())
})

// overStepChannelTLS turns a job runtime container to an https step envelope
// URL with the trust anchor the web would stamp.
func overStepChannelTLS(container *Container) *Container {
	container.config.StepEnvelopeURL = stepChannelTestURL
	container.config.StepChannelCA = stepChannelTestAnchor()
	return container
}

func launcherInitOf(t *testing.T, job *batchv1.Job) corev1.Container {
	t.Helper()
	for _, init := range job.Spec.Template.Spec.InitContainers {
		if init.Name == launcherInitName {
			return init
		}
	}
	t.Fatal("the Job has no launcher init container")
	return corev1.Container{}
}

func envNamed(env []corev1.EnvVar, name string) (corev1.EnvVar, bool) {
	for _, variable := range env {
		if variable.Name == name {
			return variable, true
		}
	}
	return corev1.EnvVar{}, false
}

// runLauncherInit runs the launcher init container's command with the real
// launcher, as the kubelet would: its arguments as composed, its environment
// the container's alone, and the pod's /jb a directory of the test's.
func runLauncherInit(t *testing.T, init corev1.Container) (dir string, code int, stderr string) {
	t.Helper()
	if len(init.Command) < 2 || init.Command[0] != launcherBinary || len(init.Args) != 0 {
		t.Fatalf("the launcher init runs %v %v, want the image's launcher and its arguments", init.Command, init.Args)
	}
	dir = t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, answerSubdir), 0o700); err != nil {
		t.Fatal(err)
	}
	args := make([]string, 0, len(init.Command)-1)
	for _, arg := range init.Command[1:] {
		args = append(args, strings.Replace(arg, "="+launcherMountPath, "="+dir, 1))
	}
	for _, variable := range []string{launcher.TrustAnchorEnv} {
		t.Setenv(variable, "")
		os.Unsetenv(variable)
	}
	for _, variable := range init.Env {
		if variable.ValueFrom != nil {
			t.Fatalf("the launcher init reads %s from %+v", variable.Name, variable.ValueFrom)
		}
		// The kubelet collapses $$ to $ in a literal value.
		t.Setenv(variable.Name, strings.ReplaceAll(variable.Value, "$$", "$"))
	}
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	var out bytes.Buffer
	code = launcher.Run(args, nil, nil, &out)
	return dir, code, out.String()
}

// The launcher init container runs the launcher, with no shell: what the
// runtime composes is run here by the launcher itself, so a flag the two
// disagree on fails this test and not a pod.
func TestTheLauncherInitRunsTheLauncherWithNoShell(t *testing.T) {
	for _, tc := range []struct {
		name      string
		container *Container
		envelope  bool
		anchor    bool
		answer    bool
	}{
		{"a task", jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"}), false, false, false},
		{"a resource command over http", jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeCheck, runtime.ContainerSpec{}), true, false, true},
		{"a resource command over the step channel's TLS", overStepChannelTLS(jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeGet, runtime.ContainerSpec{})), true, true, true},
		{"an exact task over the step channel's TLS", overStepChannelTLS(exactJobRuntimeContainer(t, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})), true, true, false},
		{"a task with no envelope, on a web whose step channel is TLS", overStepChannelTLS(jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})), false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, _, err := tc.container.buildStepJob(runtime.ProcessSpec{Path: "/bin/true"}, tc.envelope)
			if err != nil {
				t.Fatalf("buildStepJob: %v", err)
			}
			init := launcherInitOf(t, job)
			for _, word := range append(append([]string{}, init.Command...), init.Args...) {
				if word == "sh" || word == "cp" || strings.ContainsAny(word, "&|;>") {
					t.Errorf("the launcher init's command has %q in it: %v", word, init.Command)
				}
			}
			dir, code, stderr := runLauncherInit(t, init)
			if code != 0 {
				t.Fatalf("the launcher refused the init's command %v: exit %d: %s", init.Command, code, stderr)
			}

			// The launcher is where main's command names it, for any user.
			main := job.Spec.Template.Spec.Containers[0]
			copied := filepath.Join(dir, strings.TrimPrefix(main.Command[0], launcherMountPath+"/"))
			if info, err := os.Stat(copied); err != nil || info.Mode().Perm() != 0o555 {
				t.Errorf("main runs %s; the init left %v (%v) there", main.Command[0], info, err)
			}

			anchor, err := os.ReadFile(filepath.Join(dir, strings.TrimPrefix(stepTrustAnchorPath, launcherMountPath+"/")))
			switch {
			case tc.anchor && (err != nil || string(anchor) != stepChannelTestAnchor()):
				t.Errorf("the trust anchor file holds %q (%v), want the anchor the web stamped", anchor, err)
			case !tc.anchor && err == nil:
				t.Errorf("a trust anchor file was written for a step that verifies nothing against it")
			}
			if tc.anchor {
				if info, err := os.Stat(filepath.Join(dir, "step-ca.pem")); err == nil && info.Mode().Perm() != 0o444 {
					t.Errorf("the trust anchor file's mode is %o", info.Mode().Perm())
				}
			}
			if _, stamped := envNamed(init.Env, launcher.TrustAnchorEnv); stamped != tc.anchor {
				t.Errorf("the init's env carries the trust anchor: %v, want %v", stamped, tc.anchor)
			}

			info, err := os.Stat(filepath.Join(dir, answerSubdir))
			if err != nil {
				t.Fatal(err)
			}
			if opened := info.Mode()&os.ModeSticky != 0 && info.Mode().Perm() == 0o777; opened != tc.answer {
				t.Errorf("the answer directory's mode is %v; opened to every user: %v, want %v", info.Mode(), opened, tc.answer)
			}

			// Main cannot change what the init left: it mounts the emptyDir
			// read-only, and the init is the only container that does not.
			for _, mount := range main.VolumeMounts {
				if mount.Name == launcherVolumeName && (!mount.ReadOnly || mount.MountPath != launcherMountPath) {
					t.Errorf("main mounts the launcher's directory %+v", mount)
				}
			}
		})
	}
}

// Over an https step envelope URL the launcher verifies the web against the
// trust anchor file, and over any other URL it is given none: a launcher
// handed a CA file with an http URL refuses to ask.
func TestTheLauncherIsGivenTheTrustAnchorFileOnlyOverTLS(t *testing.T) {
	const caFile = "--ca-file=/jb/step-ca.pem"
	build := func(container *Container, envelope bool) string {
		t.Helper()
		job, _, err := container.buildStepJob(runtime.ProcessSpec{Path: "/opt/resource/check"}, envelope)
		if err != nil {
			t.Fatalf("buildStepJob: %v", err)
		}
		return strings.Join(job.Spec.Template.Spec.Containers[0].Args, " ")
	}
	check := func() *Container {
		return jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeCheck, runtime.ContainerSpec{})
	}

	if args := build(overStepChannelTLS(check()), true); !strings.Contains(args, "--envelope-url="+stepChannelTestURL+" ") || !strings.Contains(args, caFile+" ") {
		t.Errorf("over TLS the launcher's arguments are %q", args)
	}
	if args := build(check(), true); strings.Contains(args, "--ca-file") {
		t.Errorf("over http the launcher is given a CA file: %q", args)
	}
	// An anchor the web holds is not stamped for a URL that is not https.
	withAnchor := check()
	withAnchor.config.StepChannelCA = stepChannelTestAnchor()
	if args := build(withAnchor, true); strings.Contains(args, "--ca-file") {
		t.Errorf("over http, with an anchor configured, the launcher is given a CA file: %q", args)
	}
	task := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
	if args := build(overStepChannelTLS(task), false); strings.Contains(args, "--ca-file") || strings.Contains(args, "--envelope-url") {
		t.Errorf("a step with no envelope is given %q", args)
	}
}

// A pod sent to an https URL with nothing to verify the web against would
// fail in the pod, every time. The Job is not built.
func TestAStepJobOverTLSIsNotBuiltWithoutATrustAnchor(t *testing.T) {
	for name, anchor := range map[string]string{
		"none":              "",
		"not a certificate": "the anchor",
		"a key":             "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n",
	} {
		container := overStepChannelTLS(jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeCheck, runtime.ContainerSpec{}))
		container.config.StepChannelCA = anchor
		_, _, err := container.buildStepJob(runtime.ProcessSpec{Path: "/opt/resource/check"}, true)
		if err == nil || !strings.Contains(err.Error(), "no step channel trust anchor") {
			t.Errorf("%s: err = %v, want the Job refused for its missing trust anchor", name, err)
		}
	}
}

// Over TLS a Run's worker is told three things, last in its env and in the
// wire golden's order: the https URL derived from the envelope's, the step
// token file, and the trust anchor file the launcher verified the web
// against. Over http it is told the first two and no CA file, which the
// worker would refuse with an http URL.
func TestAnExactTasksStepJobNamesTheTrustAnchorFileOnlyOverTLS(t *testing.T) {
	var golden struct {
		URLEnv       string `json:"url_env"`
		TokenFileEnv string `json:"token_file_env"`
		TokenFile    string `json:"token_file"`
		CAFileEnv    string `json:"ca_file_env"`
		CAFile       string `json:"ca_file"`
		Poll         struct {
			Path string `json:"path"`
		} `json:"poll"`
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "agent", "session", "testdata", "run-credential-pull.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	if golden.CAFileEnv != StepCAFileEnv || golden.CAFile != stepTrustAnchorPath {
		t.Fatalf("the wire golden names %s=%s; the runtime sets %s=%s", golden.CAFileEnv, golden.CAFile, StepCAFileEnv, stepTrustAnchorPath)
	}

	spec := runtime.ContainerSpec{Dir: "/tmp/build/task", Env: []string{"FROM_CONTAINER=1"}, Params: []runtime.Param{{Name: "TOKEN", Value: "s3cr3t"}}}
	job, _, err := overStepChannelTLS(exactJobRuntimeContainer(t, db.ContainerTypeTask, spec)).
		buildStepJob(runtime.ProcessSpec{Path: "sh", Env: []string{"FROM_PROCESS=1"}}, true)
	if err != nil {
		t.Fatalf("buildStepJob: %v", err)
	}
	env := job.Spec.Template.Spec.Containers[0].Env
	if len(env) < 3 {
		t.Fatalf("main's env is %v", env)
	}
	want := []corev1.EnvVar{
		{Name: golden.URLEnv, Value: "https://web-step.test-ns.svc:8444" + golden.Poll.Path},
		{Name: golden.TokenFileEnv, Value: golden.TokenFile},
		{Name: golden.CAFileEnv, Value: golden.CAFile},
	}
	for i, variable := range env[len(env)-3:] {
		if variable != want[i] {
			t.Errorf("env entry %d from the end is %+v, want %+v", 3-i, variable, want[i])
		}
	}
	for _, name := range []string{golden.URLEnv, golden.TokenFileEnv, golden.CAFileEnv} {
		count := 0
		for _, variable := range env {
			if variable.Name == name {
				count++
			}
		}
		if count != 1 {
			t.Errorf("%s is set %d times", name, count)
		}
	}
	// The file the variable names is the one the launcher is given.
	if args := strings.Join(job.Spec.Template.Spec.Containers[0].Args, " "); !strings.Contains(args, "--ca-file="+golden.CAFile+" ") {
		t.Errorf("the launcher's arguments %q do not name %s", args, golden.CAFile)
	}

	overHTTP, _, err := exactJobRuntimeContainer(t, db.ContainerTypeTask, spec).buildStepJob(runtime.ProcessSpec{Path: "sh"}, true)
	if err != nil {
		t.Fatalf("buildStepJob: %v", err)
	}
	if variable, set := envNamed(overHTTP.Spec.Template.Spec.Containers[0].Env, StepCAFileEnv); set {
		t.Errorf("over http the worker is told %+v, and it refuses a CA file with an http URL", variable)
	}
	if pull, at := runCredentialPullEnvOf(overHTTP); len(pull) != 2 || at[1] != len(overHTTP.Spec.Template.Spec.Containers[0].Env)-1 {
		t.Errorf("over http the pull variables are %v at %v", pull, at)
	}
}
