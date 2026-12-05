package atccmd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	"github.com/concourse/concourse/atc/runs"
	"github.com/concourse/concourse/atc/worker/jetbridge"
	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
	"github.com/tedsuo/ifrit"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

var (
	stepJobStart  = executioncontrol.Acknowledgement{ProcessIdentity: executioncontrol.JobProcessIdentityPrefix + "uid-job"}
	pausePodStart = executioncontrol.Acknowledgement{ProcessIdentity: "supervisor-v1:/tmp/jb-exact"}
)

// A web delivers a Run's credential by the one transport its step runtime
// has: by exec to a pause pod under exec, by pull to a step Job's pod under
// job. The start the other runtime made is refused by name, under either.
func TestARunCredentialIsPulledOnlyUnderTheJobStepRuntime(t *testing.T) {
	newSource := func() *jetbridge.OutputSource {
		return jetbridge.NewOutputSource(fake.NewSimpleClientset(), jetbridge.NewConfig("ci", ""), nil)
	}
	deliver := func(transport runs.CredentialTransport, start executioncontrol.Acknowledgement) error {
		return transport.DeliverCredential(context.Background(), "node-1", start, 7, time.Minute, nil)
	}

	exec := &RunCommand{}
	exec.Kubernetes.StepRuntime = jetbridge.StepRuntimeExec
	source := newSource()
	source.SetExecutor(jetbridge.NewSPDYExecutor(fake.NewSimpleClientset(), &rest.Config{}))
	transport, err := exec.credentialTransport(lagertest.NewTestLogger("exec"), source)
	if err != nil {
		t.Fatal(err)
	}
	// The exec transport is reached: its bound session judges the start, and
	// this bare one names no protocol version.
	if err := deliver(transport, pausePodStart); !errors.Is(err, executioncontrol.ErrUnsupportedProtocol) {
		t.Errorf("exec runtime, a pause pod's start: %v, want the exec transport's own judgement of the start", err)
	}
	if err := deliver(transport, stepJobStart); err == nil || !strings.Contains(err.Error(), "this web serves no Run credential pull") {
		t.Errorf("exec runtime, a step Job's start: %v, want a refusal naming the missing pull", err)
	}
	if exec.k8sRunCredentials != nil {
		t.Error("a web on the exec step runtime made a Run credential rendezvous")
	}

	job := &RunCommand{}
	job.Kubernetes.StepRuntime = jetbridge.StepRuntimeJob
	source = newSource()
	transport, err = job.credentialTransport(lagertest.NewTestLogger("job"), source)
	if err != nil {
		t.Fatal(err)
	}
	// A pause pod started before the switch to job is a web on exec's to
	// deliver to: this one holds no exec transport.
	if err := deliver(transport, pausePodStart); err == nil || !strings.Contains(err.Error(), "this web holds no exec transport") {
		t.Errorf("job runtime, a pause pod's start: %v, want a refusal naming the missing exec transport", err)
	}
	if err := deliver(transport, stepJobStart); !errors.Is(err, output.ErrIncomplete) {
		t.Errorf("job runtime, a step Job's start: %v, want the pull transport's answer", err)
	}
	if job.k8sRunCredentials == nil {
		t.Fatal("the pull transport was built over no rendezvous of this web")
	}
	// The second pool's transport offers into the same rendezvous.
	first := job.k8sRunCredentials
	if _, err := job.credentialTransport(lagertest.NewTestLogger("job"), source); err != nil || job.k8sRunCredentials != first {
		t.Errorf("a second transport made its own rendezvous (%v)", err)
	}
}

// The routes a step Job's pod pulls from are served exactly when this web
// delivers by pull: under the job step runtime, and only if it admits Run
// credentials at all. They serve the rendezvous the transport offers into.
func TestTheRunCredentialRoutesAreServedOnlyWhereACredentialIsPulled(t *testing.T) {
	logger := lagertest.NewTestLogger("routes")
	admitter := runs.NewAdmitter(nil, nil, nil, nil, nil)
	served := func(cmd *RunCommand) map[string]int {
		// Over a real connection, as the step channel's listener serves
		// them: the routes serve none they cannot bound, and none without TLS.
		server := httptest.NewTLSServer(cmd.stepChannelRoutes())
		defer server.Close()
		codes := map[string]int{}
		for _, path := range []string{jetbridge.RunCredentialPath, jetbridge.RunCredentialReadyPath} {
			response, err := server.Client().Post(server.URL+path, "application/json", strings.NewReader(`{"run_id":7}`))
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			codes[path] = response.StatusCode
		}
		return codes
	}

	for name, configure := range map[string]func(*RunCommand){
		"the exec step runtime": func(cmd *RunCommand) {
			cmd.Kubernetes.StepRuntime, cmd.runAdmitter = jetbridge.StepRuntimeExec, admitter
		},
		"no Run credential admission": func(cmd *RunCommand) { cmd.Kubernetes.StepRuntime = jetbridge.StepRuntimeJob },
		"no Kubernetes runtime": func(cmd *RunCommand) {
			cmd.Kubernetes.StepRuntime, cmd.runAdmitter, cmd.Kubernetes.Namespace = jetbridge.StepRuntimeJob, admitter, ""
		},
	} {
		cmd := jetbridgeCommand(t)
		configure(cmd)
		handler, err := cmd.runCredentialHandler(logger)
		if err != nil || handler != nil {
			t.Errorf("%s: a handler was built (%v)", name, err)
		}
		cmd.runCredentialHTTPHandler = handler
		for path, code := range served(cmd) {
			if code != http.StatusNotFound {
				t.Errorf("%s: POST %s answered %d, want 404", name, path, code)
			}
		}
	}

	cmd := jetbridgeCommand(t)
	cmd.Kubernetes.StepRuntime, cmd.runAdmitter = jetbridge.StepRuntimeJob, admitter
	cmd.Kubernetes.LauncherImage = "registry.example/jetbridge:test"
	handler, err := cmd.runCredentialHandler(logger)
	if err != nil || handler == nil {
		t.Fatalf("the job step runtime built no handler (%v)", err)
	}
	if handler.Credentials == nil || handler.Credentials != cmd.runCredentials() || handler.Namespace != "concourse" || handler.Clientset == nil {
		t.Fatalf("the handler serves %+v, not this web's rendezvous and namespace", handler)
	}
	cmd.runCredentialHTTPHandler = handler
	// No token: the handler itself answers, outside the web's own auth.
	for path, code := range served(cmd) {
		if code != http.StatusUnauthorized {
			t.Errorf("POST %s with no token answered %d, want the handler's 401", path, code)
		}
	}
}

// Told to stop, the web closes its rendezvous so nothing waits in it, and a
// later boot of the same command makes a new one.
func TestStoppingTheWebClosesItsRunCredentialRendezvous(t *testing.T) {
	cmd := &RunCommand{}
	credentials := cmd.runCredentials()

	// An exact step Job pod whose token the cluster vouches for.
	controller := true
	clientset := fake.NewSimpleClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "producer", Namespace: "ci", UID: "uid-producer",
		Labels:          map[string]string{"concourse.ci/runtime": jetbridge.StepRuntimeJob, "concourse.ci/exact-execution": "execution"},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: "producer-job", Controller: &controller}},
	}})
	clientset.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
		review.Status = authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: []string{jetbridge.StepTokenAudience},
			User: authenticationv1.UserInfo{Extra: map[string]authenticationv1.ExtraValue{
				"authentication.kubernetes.io/pod-name": {"producer"}, "authentication.kubernetes.io/pod-uid": {"uid-producer"},
			}}}
		return true, review, nil
	})
	handler := &jetbridge.RunCredentialHandler{Logger: lagertest.NewTestLogger("stop"), Clientset: clientset, Namespace: "ci", Credentials: credentials}
	server := httptest.NewTLSServer(http.HandlerFunc(handler.ServePoll))
	defer server.Close()
	poll := func() (int, time.Duration) {
		began := time.Now()
		request, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader(`{"run_id":7}`))
		if err != nil {
			t.Error(err)
			return 0, 0
		}
		request.Header.Set("Authorization", "Bearer token")
		response, err := server.Client().Do(request)
		if err != nil {
			t.Error(err)
			return 0, 0
		}
		response.Body.Close()
		return response.StatusCode, time.Since(began)
	}

	process := ifrit.Invoke(cmd.runCredentialShutdown())
	// A poll is waiting in the rendezvous when the web is told to stop.
	waiting := make(chan int, 1)
	go func() {
		code, _ := poll()
		waiting <- code
	}()
	time.Sleep(100 * time.Millisecond)
	process.Signal(os.Interrupt)
	select {
	case err := <-process.Wait():
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the shutdown member did not exit")
	}
	if code := <-waiting; code != http.StatusServiceUnavailable {
		t.Errorf("the waiting poll was answered %d, want 503", code)
	}
	if code, took := poll(); code != http.StatusServiceUnavailable || took > time.Second {
		t.Errorf("a poll after the stop answered %d after %s, want 503 at once", code, took)
	}
	if !credentials.Closed() {
		t.Error("the rendezvous was not closed")
	}
	later := cmd.runCredentials()
	if later == credentials || later.Closed() || cmd.runCredentials() != later {
		t.Error("a later boot would be handed the closed rendezvous, or more than one")
	}
}

// The step pod routes are the step channel listener's alone. The web's own
// handler, which serves its HTTP port and its TLS port, answers every path
// under theirs with a 404 that says where they are, whether or not this web
// has the handlers: the web UI answers any path it does not know with its
// page, and a step pod sent to the wrong port must not read that as an
// answer.
func TestTheWebsOwnHandlerServesNoStepPodRoute(t *testing.T) {
	reached := make(chan string, 8)
	stepRoute := func(name string) http.Handler {
		return http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached <- name })
	}
	ui := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached <- "the web UI"
		w.Write([]byte("<html>"))
	})
	elsewhere := http.NotFoundHandler()

	job := jetbridgeCommand(t)
	job.Kubernetes.StepRuntime, job.runAdmitter = jetbridge.StepRuntimeJob, runs.NewAdmitter(nil, nil, nil, nil, nil)
	job.Kubernetes.LauncherImage = "registry.example/jetbridge:test"
	credentials, err := job.runCredentialHandler(lagertest.NewTestLogger("chain"))
	if err != nil || credentials == nil {
		t.Fatalf("the job step runtime built no handler (%v)", err)
	}
	job.runCredentialHTTPHandler = credentials
	job.stepEnvelopeHTTPHandler = stepRoute("the step envelope route")

	for name, cmd := range map[string]*RunCommand{"job": job, "exec": {}} {
		server := httptest.NewServer(cmd.constructHTTPHandler(lagertest.NewTestLogger("chain"), ui, elsewhere, elsewhere, elsewhere, nil))
		for _, path := range []string{
			jetbridge.StepEnvelopePath, jetbridge.RunCredentialPath, jetbridge.RunCredentialReadyPath,
			"/runtime/v1/anything-else", "/runtime/",
		} {
			response, err := http.Post(server.URL+path, "application/json", strings.NewReader(`{"run_id":7}`))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if response.StatusCode != http.StatusNotFound || !strings.Contains(string(body), "--kubernetes-step-channel-bind-port") {
				t.Errorf("%s: POST %s on the web's own handler answered %d %q, want a 404 naming the step channel", name, path, response.StatusCode, body)
			}
		}
		server.Close()
	}
	select {
	case name := <-reached:
		t.Errorf("a request for a step pod route on the web's own handler reached %s", name)
	default:
	}
}
