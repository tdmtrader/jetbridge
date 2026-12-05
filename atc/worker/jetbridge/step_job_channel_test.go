package jetbridge

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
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

// overStepChannel marks a request as one that reached its handler over the
// step channel's TLS, which is the only way the step pod routes are served.
func overStepChannel(request *http.Request) *http.Request {
	request.TLS = &tls.ConnectionState{Version: tls.VersionTLS13, HandshakeComplete: true}
	return request
}

// servedOverStepChannel is handler as the step channel's listener hands it
// requests, for the tests that speak raw HTTP to it on a plain connection to
// show what a slow caller is held to: TLS is not what they are about.
func servedOverStepChannel(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, overStepChannel(r))
	})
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
		{"a task with no envelope", jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"}), false, false, false},
		{"a resource command", jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeGet, runtime.ContainerSpec{}), true, true, true},
		{"an exact task", exactJobRuntimeContainer(t, db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"}), true, true, false},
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

// The launcher of a step with an envelope is sent to the step channel and
// verifies the web against the trust anchor file. A step with no envelope
// calls the web for nothing and is given neither.
func TestTheLauncherIsGivenTheTrustAnchorFileWithItsEnvelopeURL(t *testing.T) {
	const caFile = "--ca-file=/jb/step-ca.pem"
	build := func(container *Container, envelope bool) string {
		t.Helper()
		job, _, err := container.buildStepJob(runtime.ProcessSpec{Path: "/opt/resource/check"}, envelope)
		if err != nil {
			t.Fatalf("buildStepJob: %v", err)
		}
		return strings.Join(job.Spec.Template.Spec.Containers[0].Args, " ")
	}
	check := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeCheck, runtime.ContainerSpec{})
	if args := build(check, true); !strings.Contains(args, "--envelope-url="+stepChannelTestURL+" ") || !strings.Contains(args, caFile+" ") {
		t.Errorf("the launcher's arguments are %q", args)
	}
	task := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
	if args := build(task, false); strings.Contains(args, "--ca-file") || strings.Contains(args, "--envelope-url") {
		t.Errorf("a step with no envelope is given %q", args)
	}
}

// A step pod reaches the web only over its step channel, which is TLS: the
// web serves the step pod routes nowhere else. A step Job that would send its
// pod to a plain-HTTP URL is not built, whatever anchor the web holds. A step
// with no envelope calls the web for nothing and is built all the same.
func TestAStepJobIsNotBuiltForAStepEnvelopeURLThatIsNotHTTPS(t *testing.T) {
	for _, envelopeURL := range []string{
		"http://web.test-ns.svc:8080/runtime/v1/step-envelope",
		"http://web-step.test-ns.svc:8444/runtime/v1/step-envelope",
		"web-step.test-ns.svc:8444/runtime/v1/step-envelope",
	} {
		container := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeCheck, runtime.ContainerSpec{})
		container.config.StepEnvelopeURL = envelopeURL
		if _, _, err := container.buildStepJob(runtime.ProcessSpec{Path: "/opt/resource/check"}, true); err == nil || !strings.Contains(err.Error(), "is not https") {
			t.Errorf("%s: err = %v, want the Job refused for its URL", envelopeURL, err)
		}
		task := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeTask, runtime.ContainerSpec{Dir: "/tmp/build/task"})
		task.config.StepEnvelopeURL = envelopeURL
		if _, _, err := task.buildStepJob(runtime.ProcessSpec{Path: "sh"}, false); err != nil {
			t.Errorf("%s: a step with no envelope was refused: %v", envelopeURL, err)
		}
	}
}

// A pod with nothing to verify the web against would fail in the pod, every
// time. The Job is not built.
func TestAStepJobIsNotBuiltWithoutATrustAnchor(t *testing.T) {
	for name, anchor := range map[string]string{
		"none":              "",
		"not a certificate": "the anchor",
		"a key":             "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n",
	} {
		container := jobRuntimeContainer(t, fake.NewSimpleClientset(), db.ContainerTypeCheck, runtime.ContainerSpec{})
		container.config.StepChannelCA = anchor
		_, _, err := container.buildStepJob(runtime.ProcessSpec{Path: "/opt/resource/check"}, true)
		if err == nil || !strings.Contains(err.Error(), "no step channel trust anchor") {
			t.Errorf("%s: err = %v, want the Job refused for its missing trust anchor", name, err)
		}
	}
}

// The step pod routes are the step channel's alone. Reached on a connection
// without TLS, which only a wiring fault can bring about, each refuses before
// it looks at the token: a pod that would be served is answered 400, the
// cluster is asked nothing, and what was waiting for the pod is still there.
func TestTheStepPodRoutesRefuseARequestThatDidNotArriveOverTLS(t *testing.T) {
	routes := newCredentialRoutes(t)
	offer := mustOffer(t, routes.store, "uid-exact-a", 7)
	defer offer.close()
	envelopes := NewStepEnvelopes()
	envelopes.Register("exact-a-job", StepEnvelope{Stdin: []byte(`{}`)})
	envelope := &StepEnvelopeHandler{Logger: routes.logger, Clientset: routes.clientset, Namespace: "test-ns", Envelopes: envelopes}

	served := map[string]struct {
		serve http.HandlerFunc
		body  string
	}{
		StepEnvelopePath:       {envelope.ServeHTTP, `{}`},
		RunCredentialPath:      {routes.handler.ServePoll, `{"run_id":7}`},
		RunCredentialReadyPath: {routes.handler.ServeReady, `{"run_id":7,"delivery":"` + anyDelivery + `"}`},
	}
	post := func(path string, mark func(*http.Request) *http.Request) *httptest.ResponseRecorder {
		request := mark(httptest.NewRequest(http.MethodPost, path, strings.NewReader(served[path].body)))
		request.Header.Set("Authorization", "Bearer tok-a")
		recorder := newConnRecorder()
		served[path].serve(recorder, request)
		return recorder.ResponseRecorder
	}
	plain := func(request *http.Request) *http.Request { return request }

	for path := range served {
		recorder := post(path, plain)
		if recorder.Code != http.StatusBadRequest || strings.TrimSpace(recorder.Body.String()) != "step channel requires TLS" {
			t.Errorf("POST %s without TLS answered %d %q, want 400 naming the step channel", path, recorder.Code, recorder.Body)
		}
	}
	if actions := routes.clientset.Actions(); len(actions) != 0 {
		t.Errorf("the refusals asked the cluster %d things; a token that crossed a plain connection is not presented anywhere: %v", len(actions), actions)
	}
	if logged := string(routes.logger.Buffer().Contents()); strings.Count(logged, "step-channel-request-without-tls") != len(served) {
		t.Errorf("each refusal is logged once, as the wiring fault it is: %s", logged)
	}

	// Nothing was taken: the same pod is served both over the step channel.
	if got := post(StepEnvelopePath, overStepChannel).Code; got != http.StatusOK {
		t.Errorf("the envelope over the step channel, after the refusals: %d, want 200", got)
	}
	if _, _, credential := routes.taken(post(RunCredentialPath, overStepChannel)); !bytes.Equal(credential, canaryCredential) {
		t.Errorf("the credential over the step channel, after the refusals: %d bytes", len(credential))
	}
}
