package jetbridge

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// exactStepJobPod is the pod of an exact execution's step Job: the only kind
// the Run credential routes serve.
func exactStepJobPod(name string) *corev1.Pod {
	pod := stepJobPod(name, name+"-job")
	pod.Labels[exactExecutionLabelKey] = "execution-" + name
	return pod
}

// connRecorder is a ResponseRecorder that takes deadlines as a connection's
// writer does, and remembers them.
type connRecorder struct {
	*httptest.ResponseRecorder
	readDeadline, writeDeadline time.Time
}

func newConnRecorder() *connRecorder { return &connRecorder{ResponseRecorder: httptest.NewRecorder()} }

func (r *connRecorder) SetReadDeadline(deadline time.Time) error {
	r.readDeadline = deadline
	return nil
}

func (r *connRecorder) SetWriteDeadline(deadline time.Time) error {
	r.writeDeadline = deadline
	return nil
}

// credentialRoutes is the two routes over one rendezvous, with three pods
// whose tokens name them: two exact step Job pods (tok-a, tok-b), a resource
// step's Job pod (tok-resource) and a pod no Job owns (tok-pause).
type credentialRoutes struct {
	t         *testing.T
	clientset *fake.Clientset
	store     *RunCredentials
	logger    *lagertest.TestLogger
	handler   *RunCredentialHandler
	// said is every status line, header and body the routes answered with
	// other than a poll's 200 body: where a credential must never be.
	said bytes.Buffer
}

func newCredentialRoutes(t *testing.T) *credentialRoutes {
	t.Helper()
	// unlabelled is owned by a Job and carries an exact execution's label,
	// but not the job runtime's: nothing the job runtime built.
	unlabelled := exactStepJobPod("unlabelled")
	delete(unlabelled.Labels, runtimeLabelKey)
	terminating := exactStepJobPod("terminating")
	terminating.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	terminating.Finalizers = []string{"test/held"}
	clientset := fake.NewSimpleClientset(exactStepJobPod("exact-a"), exactStepJobPod("exact-b"),
		stepJobPod("resource-a", "resource-job"), unlabelled, terminating,
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pause", Namespace: "test-ns", UID: "uid-pause"}})
	tokenReviewDoubleFor(clientset, map[string]boundPod{
		"tok-a": {"exact-a", "uid-exact-a"}, "tok-b": {"exact-b", "uid-exact-b"}, "tok-resource": {"resource-a", "uid-resource-a"},
		"tok-pause": {"pause", "uid-pause"}, "tok-unlabelled": {"unlabelled", "uid-unlabelled"}, "tok-terminating": {"terminating", "uid-terminating"},
		// Minted for an earlier pod that had the name exact-a has now.
		"tok-earlier": {"exact-a", "uid-of-an-earlier-pod"},
	})
	store := NewRunCredentials()
	t.Cleanup(store.Close)
	logger := lagertest.NewTestLogger("run-credential")
	return &credentialRoutes{t: t, clientset: clientset, store: store, logger: logger, handler: &RunCredentialHandler{
		Logger: logger, Clientset: clientset, Namespace: "test-ns", Credentials: store,
		pollHold: 20 * time.Millisecond, verdictWait: 20 * time.Millisecond,
	}}
}

func (c *credentialRoutes) request(method, path, token, body string) *httptest.ResponseRecorder {
	c.t.Helper()
	request := overStepChannel(httptest.NewRequest(method, path, strings.NewReader(body)))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	conn := newConnRecorder()
	began := time.Now()
	if path == RunCredentialReadyPath {
		c.handler.ServeReady(conn, request)
	} else {
		c.handler.ServePoll(conn, request)
	}
	recorder := conn.ResponseRecorder
	for name, deadline := range map[string]time.Time{"read": conn.readDeadline, "write": conn.writeDeadline} {
		if deadline.Before(began.Add(runCredentialRequestBudget)) || deadline.After(time.Now().Add(runCredentialRequestBudget)) {
			c.t.Errorf("%s %s answered %d with its connection's %s deadline at %v; every request is held to its budget from its start",
				method, path, recorder.Code, name, deadline)
		}
	}
	if got := recorder.Header().Get("Cache-Control"); got != "private, no-store" {
		c.t.Errorf("%s %s answered %d with Cache-Control %q; every answer must be uncacheable", method, path, recorder.Code, got)
	}
	if got := recorder.Header().Get("Connection"); got != "close" {
		c.t.Errorf("%s %s answered %d with Connection %q; every answer closes its connection", method, path, recorder.Code, got)
	}
	fmt.Fprintf(&c.said, "%d %v\n", recorder.Code, recorder.Header())
	if !(path == RunCredentialPath && recorder.Code == http.StatusOK) {
		c.said.Write(recorder.Body.Bytes())
	}
	return recorder
}

func (c *credentialRoutes) poll(token string, runID int) *httptest.ResponseRecorder {
	c.t.Helper()
	return c.request(http.MethodPost, RunCredentialPath, token, fmt.Sprintf(`{"run_id":%d}`, runID))
}

func (c *credentialRoutes) ready(token string, runID int, delivery string) *httptest.ResponseRecorder {
	c.t.Helper()
	return c.request(http.MethodPost, RunCredentialReadyPath, token, fmt.Sprintf(`{"run_id":%d,"delivery":%q}`, runID, delivery))
}

// taken decodes a poll's 200.
func (c *credentialRoutes) taken(recorder *httptest.ResponseRecorder) (runID int, delivery string, credential []byte) {
	c.t.Helper()
	if recorder.Code != http.StatusOK {
		c.t.Fatalf("poll answered %d, want 200", recorder.Code)
	}
	var body struct {
		RunID      int    `json:"run_id"`
		Delivery   string `json:"delivery"`
		Credential []byte `json:"credential"`
	}
	decoder := json.NewDecoder(recorder.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		c.t.Fatalf("poll's 200 body: %v", err)
	}
	return body.RunID, body.Delivery, body.Credential
}

// settleWhenAcknowledged plays the delivery: it waits for the pod's
// acknowledgement and settles the offer with verdict.
func (c *credentialRoutes) settleWhenAcknowledged(offer *runCredentialOffer, verdict error) <-chan error {
	done := make(chan error, 1)
	ctx := bounded(c.t)
	go func() {
		if err := offer.awaitAcknowledgement(ctx); err != nil {
			done <- err
			return
		}
		done <- offer.settle(verdict)
	}()
	return done
}

const anyDelivery = "000102030405060708090a0b0c0d0e0f"

func TestTheRunCredentialRoutesServeOnlyAnExactStepJobPod(t *testing.T) {
	routes := newCredentialRoutes(t)
	for _, path := range []string{RunCredentialPath, RunCredentialReadyPath} {
		body := fmt.Sprintf(`{"run_id":7,"delivery":%q}`, anyDelivery)
		for _, tc := range []struct {
			name, method, token, body string
			want                      int
		}{
			{"a GET", http.MethodGet, "tok-a", body, http.StatusMethodNotAllowed},
			{"no token", http.MethodPost, "", body, http.StatusUnauthorized},
			{"a token the cluster rejects", http.MethodPost, "forged", body, http.StatusUnauthorized},
			{"a pod no Job owns", http.MethodPost, "tok-pause", body, http.StatusForbidden},
			{"a resource step's Job pod", http.MethodPost, "tok-resource", body, http.StatusForbidden},
			{"an exact Job pod the job runtime did not build", http.MethodPost, "tok-unlabelled", body, http.StatusForbidden},
			{"a token bound to an earlier pod of the same name", http.MethodPost, "tok-earlier", body, http.StatusUnauthorized},
			{"a terminating pod", http.MethodPost, "tok-terminating", body, http.StatusUnauthorized},
			{"a body that is not JSON", http.MethodPost, "tok-a", "run 7", http.StatusBadRequest},
			{"no Run ID", http.MethodPost, "tok-a", `{"delivery":"` + anyDelivery + `"}`, http.StatusBadRequest},
			{"a Run ID below one", http.MethodPost, "tok-a", `{"run_id":0,"delivery":"` + anyDelivery + `"}`, http.StatusBadRequest},
			{"a body over the cap", http.MethodPost, "tok-a", `{"run_id":7,"delivery":"` + anyDelivery + `"` + strings.Repeat(" ", runCredentialRequestLimit) + `}`, http.StatusBadRequest},
		} {
			if got := routes.request(tc.method, path, tc.token, tc.body).Code; got != tc.want {
				t.Errorf("%s, %s: %d, want %d", path, tc.name, got, tc.want)
			}
		}
	}
	for name, body := range map[string]string{
		"no delivery":             `{"run_id":7}`,
		"a short delivery":        `{"run_id":7,"delivery":"0001"}`,
		"an uppercase delivery":   `{"run_id":7,"delivery":"000102030405060708090A0B0C0D0E0F"}`,
		"a delivery that is text": `{"run_id":7,"delivery":"../../../../../../../etc/passwd0"}`,
	} {
		if got := routes.request(http.MethodPost, RunCredentialReadyPath, "tok-a", body).Code; got != http.StatusBadRequest {
			t.Errorf("an acknowledgement with %s: %d, want 400", name, got)
		}
	}

	// A pod that terminated since its token was minted is refused like a
	// token the cluster rejects.
	if err := routes.clientset.CoreV1().Pods("test-ns").Delete(bounded(t), "exact-b", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := routes.poll("tok-b", 7).Code; got != http.StatusUnauthorized {
		t.Errorf("a token whose pod is gone: %d, want 401", got)
	}
}

func TestTheRunCredentialRoutesAnswer503WhenTheTokenCannotBeVerified(t *testing.T) {
	routes := newCredentialRoutes(t)
	routes.clientset.PrependReactor("create", "tokenreviews", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, errors.New("the API server is away")
	})
	if got := routes.poll("tok-a", 7).Code; got != http.StatusServiceUnavailable {
		t.Errorf("poll: %d, want 503 so the producer asks again", got)
	}
	if got := routes.ready("tok-a", 7, anyDelivery).Code; got != http.StatusServiceUnavailable {
		t.Errorf("ready: %d, want 503 so the producer asks again", got)
	}
}

func TestAPollIsAnsweredTheCredentialOfferedToItsPod(t *testing.T) {
	routes := newCredentialRoutes(t)

	began := time.Now()
	if recorder := routes.poll("tok-a", 7); recorder.Code != http.StatusNoContent || recorder.Body.Len() != 0 {
		t.Fatalf("no offer: %d %q, want an empty 204", recorder.Code, recorder.Body)
	}
	if held := time.Since(began); held < routes.handler.pollHold {
		t.Errorf("a poll with no offer was answered after %s; it is held %s", held, routes.handler.pollHold)
	}

	offer := mustOffer(t, routes.store, "uid-exact-a", 7)
	if got := routes.poll("tok-b", 7).Code; got != http.StatusNoContent {
		t.Errorf("another pod asking for the same Run: %d, want 204", got)
	}
	first := routes.poll("tok-a", 7)
	if got := first.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type %q", got)
	}
	runID, delivery, credential := routes.taken(first)
	if runID != 7 || !isDeliveryID(delivery) || !bytes.Equal(credential, canaryCredential) {
		t.Fatalf("took Run %d, delivery %q, %d credential bytes", runID, delivery, len(credential))
	}
	_, again, credential := routes.taken(routes.poll("tok-a", 7))
	if again != delivery || !bytes.Equal(credential, canaryCredential) {
		t.Errorf("a repeated poll took delivery %q; a lost answer must be recoverable as %q", again, delivery)
	}

	settled := routes.settleWhenAcknowledged(offer, nil)
	if got := routes.ready("tok-a", 7, delivery).Code; got != http.StatusOK {
		t.Fatalf("ready: %d", got)
	}
	if err := <-settled; err != nil {
		t.Fatal(err)
	}
	if got := routes.poll("tok-a", 7).Code; got != http.StatusGone {
		t.Errorf("a poll after the acknowledgement: %d, want 410", got)
	}
	offer.close()
	if got := routes.poll("tok-a", 7).Code; got != http.StatusGone {
		t.Errorf("a poll after the offer closed: %d, want 410", got)
	}
}

func TestAPollForAnotherRunIsAnswered409AndFailsTheOffer(t *testing.T) {
	routes := newCredentialRoutes(t)
	offer := mustOffer(t, routes.store, "uid-exact-a", 7)
	defer offer.close()
	if got := routes.poll("tok-a", 8).Code; got != http.StatusConflict {
		t.Fatalf("a poll for Run 8 against an offer for Run 7: %d, want 409", got)
	}
	if err := offer.awaitAcknowledgement(bounded(t)); !errors.Is(err, errCredentialRunMismatch) {
		t.Errorf("the delivery was told %v, want the mismatch", err)
	}
	if got := routes.poll("tok-a", 7).Code; got != http.StatusGone {
		t.Errorf("a poll for the right Run afterwards: %d, want 410", got)
	}
}

func TestAPollIsAnswered503ByAWebThatIsShuttingDown(t *testing.T) {
	routes := newCredentialRoutes(t)
	routes.store.Close()
	if got := routes.poll("tok-a", 7).Code; got != http.StatusServiceUnavailable {
		t.Errorf("%d, want 503", got)
	}
}

func TestAnAcknowledgementIsAnsweredWithTheDeliverysVerdict(t *testing.T) {
	t.Run("200 when the pod was still the pod, and again when asked again", func(t *testing.T) {
		routes := newCredentialRoutes(t)
		offer := mustOffer(t, routes.store, "uid-exact-a", 7)
		_, delivery, _ := routes.taken(routes.poll("tok-a", 7))
		settled := routes.settleWhenAcknowledged(offer, nil)
		for attempt := range 2 {
			recorder := routes.ready("tok-a", 7, delivery)
			if recorder.Code != http.StatusOK || recorder.Body.String() != "{\"run_id\":7,\"status\":\"ready\"}\n" {
				t.Fatalf("attempt %d: %d %q", attempt, recorder.Code, recorder.Body)
			}
		}
		if err := <-settled; err != nil {
			t.Fatal(err)
		}
		offer.close()
		if got := routes.ready("tok-a", 7, delivery).Code; got != http.StatusOK {
			t.Errorf("against the closed offer's tombstone: %d, want 200", got)
		}
	})

	t.Run("404 for a delivery this web does not hold", func(t *testing.T) {
		routes := newCredentialRoutes(t)
		if got := routes.ready("tok-a", 7, anyDelivery).Code; got != http.StatusNotFound {
			t.Errorf("no offer at all: %d, want 404", got)
		}
		offer := mustOffer(t, routes.store, "uid-exact-a", 7)
		defer offer.close()
		_, delivery, _ := routes.taken(routes.poll("tok-a", 7))
		if got := routes.ready("tok-a", 7, anyDelivery).Code; got != http.StatusNotFound {
			t.Errorf("another delivery ID: %d, want 404", got)
		}
		if got := routes.ready("tok-b", 7, delivery).Code; got != http.StatusNotFound {
			t.Errorf("another pod naming this pod's delivery: %d, want 404", got)
		}
	})

	t.Run("409 when the pod was no longer the pod", func(t *testing.T) {
		routes := newCredentialRoutes(t)
		offer := mustOffer(t, routes.store, "uid-exact-a", 7)
		_, delivery, _ := routes.taken(routes.poll("tok-a", 7))
		settled := routes.settleWhenAcknowledged(offer, errors.New("the pod was replaced"))
		if got := routes.ready("tok-a", 7, delivery).Code; got != http.StatusConflict {
			t.Errorf("%d, want 409", got)
		}
		if err := <-settled; err == nil {
			t.Error("the delivery was told it succeeded")
		}
		offer.close()
		if got := routes.ready("tok-a", 7, delivery).Code; got != http.StatusConflict {
			t.Errorf("against the tombstone: %d, want 409", got)
		}
	})

	t.Run("409 when it names another Run than the delivery's", func(t *testing.T) {
		routes := newCredentialRoutes(t)
		offer := mustOffer(t, routes.store, "uid-exact-a", 7)
		defer offer.close()
		_, delivery, _ := routes.taken(routes.poll("tok-a", 7))
		if got := routes.ready("tok-a", 8, delivery).Code; got != http.StatusConflict {
			t.Errorf("%d, want 409", got)
		}
		if err := offer.settle(nil); err == nil {
			t.Error("the delivery could still succeed")
		}
	})

	t.Run("410 when the delivery had given up", func(t *testing.T) {
		routes := newCredentialRoutes(t)
		offer := mustOffer(t, routes.store, "uid-exact-a", 7)
		_, delivery, _ := routes.taken(routes.poll("tok-a", 7))
		offer.close()
		if got := routes.ready("tok-a", 7, delivery).Code; got != http.StatusGone {
			t.Errorf("%d, want 410", got)
		}
	})

	t.Run("503 while the delivery has not checked the pod", func(t *testing.T) {
		routes := newCredentialRoutes(t)
		offer := mustOffer(t, routes.store, "uid-exact-a", 7)
		_, delivery, _ := routes.taken(routes.poll("tok-a", 7))
		if got := routes.ready("tok-a", 7, delivery).Code; got != http.StatusServiceUnavailable {
			t.Fatalf("%d, want 503", got)
		}
		// The acknowledgement stood: the delivery's verdict answers the retry.
		if err := offer.awaitAcknowledgement(bounded(t)); err != nil {
			t.Fatal(err)
		}
		if err := offer.settle(nil); err != nil {
			t.Fatal(err)
		}
		if got := routes.ready("tok-a", 7, delivery).Code; got != http.StatusOK {
			t.Errorf("asked again after the verdict: %d, want 200", got)
		}
	})
}

// The credential is in a poll's 200 body and nowhere else the routes write:
// not a log line, a header or the body of any other answer, in the clear or
// in the encoding the 200 uses.
func TestTheRunCredentialRoutesNeverWriteTheCredentialAnywhereButAPollsBody(t *testing.T) {
	routes := newCredentialRoutes(t)
	walk := func(runID int, verdict error) {
		offer := mustOffer(t, routes.store, "uid-exact-a", runID)
		defer offer.close()
		_, delivery, _ := routes.taken(routes.poll("tok-a", runID))
		routes.taken(routes.poll("tok-a", runID))
		routes.ready("tok-a", runID, anyDelivery)
		routes.ready("tok-a", runID, delivery) // 503: nobody has settled
		settled := routes.settleWhenAcknowledged(offer, verdict)
		routes.ready("tok-a", runID, delivery)
		<-settled
		routes.poll("tok-a", runID)
		routes.poll("tok-b", runID)
	}
	walk(7, nil)
	walk(8, errors.New("the pod was replaced"))

	mismatched := mustOffer(t, routes.store, "uid-exact-a", 9)
	routes.poll("tok-a", 10)
	mismatched.close()
	routes.poll("tok-a", 9)
	routes.poll("forged", 9)
	routes.poll("tok-pause", 9)
	routes.request(http.MethodPost, RunCredentialPath, "tok-a", string(canaryCredential))
	routes.request(http.MethodPost, RunCredentialReadyPath, "tok-a", string(canaryCredential))
	routes.store.Close()
	routes.poll("tok-a", 9)

	logged := routes.logger.Buffer().Contents()
	if len(logged) == 0 || routes.said.Len() == 0 {
		t.Fatal("the walk logged or answered nothing, so it proves nothing")
	}
	encoded := base64.StdEncoding.EncodeToString(canaryCredential)
	for where, text := range map[string][]byte{"the log": logged, "an answer": routes.said.Bytes()} {
		for _, form := range []string{string(canaryCredential), "CANARY", encoded, encoded[4:40]} {
			if bytes.Contains(text, []byte(form)) {
				t.Errorf("%s carries the credential (%q)", where, form)
			}
		}
	}
}

// pullWireGolden is the contract the producer's client (agent/session, which
// imports nothing from here) is tested against too.
type pullWireGolden struct {
	URLEnv       string `json:"url_env"`
	TokenFileEnv string `json:"token_file_env"`
	TokenFile    string `json:"token_file"`
	Credential   string `json:"credential"`
	Poll, Ready  struct{ Method, Path, Request, Response string }
}

func TestTheRunCredentialRoutesSpeakTheWireGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "agent", "session", "testdata", "run-credential-pull.json"))
	if err != nil {
		t.Fatal(err)
	}
	var golden pullWireGolden
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	if golden.URLEnv != RunCredentialURLEnv || golden.TokenFileEnv != StepTokenFileEnv {
		t.Errorf("the golden names %s and %s; the runtime sets %s and %s", golden.URLEnv, golden.TokenFileEnv, RunCredentialURLEnv, StepTokenFileEnv)
	}
	if want := filepath.Join(stepTokenMountPath, stepTokenFile); golden.TokenFile != want {
		t.Errorf("the golden's token file is %s; a step Job pod's is %s", golden.TokenFile, want)
	}
	if golden.Poll.Path != RunCredentialPath || golden.Ready.Path != RunCredentialReadyPath ||
		golden.Poll.Method != http.MethodPost || golden.Ready.Method != http.MethodPost {
		t.Errorf("the golden's routes are %s %s and %s %s", golden.Poll.Method, golden.Poll.Path, golden.Ready.Method, golden.Ready.Path)
	}

	routes := newCredentialRoutes(t)
	offer, err := routes.store.offer(types.UID("uid-exact-a"), 7, []byte(golden.Credential))
	if err != nil {
		t.Fatal(err)
	}
	defer offer.close()
	poll := routes.request(golden.Poll.Method, golden.Poll.Path, "tok-a", golden.Poll.Request)
	answer := poll.Body.String()
	_, delivery, _ := routes.taken(poll)
	// The delivery ID is random; everything else is the golden's bytes.
	const goldenDelivery = anyDelivery
	if !strings.Contains(golden.Poll.Response, goldenDelivery) || !strings.Contains(golden.Ready.Request, goldenDelivery) {
		t.Fatalf("the golden's delivery is not %s", goldenDelivery)
	}
	if want := strings.Replace(golden.Poll.Response, goldenDelivery, delivery, 1); answer != want {
		t.Errorf("poll answered\n%s\nthe golden says\n%s", answer, want)
	}
	settled := routes.settleWhenAcknowledged(offer, nil)
	ready := routes.request(golden.Ready.Method, golden.Ready.Path, "tok-a", strings.Replace(golden.Ready.Request, goldenDelivery, delivery, 1))
	if ready.Code != http.StatusOK || ready.Body.String() != golden.Ready.Response {
		t.Errorf("ready answered %d %q; the golden says %q", ready.Code, ready.Body, golden.Ready.Response)
	}
	if err := <-settled; err != nil {
		t.Fatal(err)
	}
}

func TestTheRunCredentialURLIsTheEnvelopeURLWithItsLastSegmentReplaced(t *testing.T) {
	for envelope, want := range map[string]string{
		"http://concourse-web.cicd.svc:8080/runtime/v1/step-envelope":         "http://concourse-web.cicd.svc:8080/runtime/v1/run-credential",
		"https://web.example/prefix/runtime/v1/step-envelope":                 "https://web.example/prefix/runtime/v1/run-credential",
		"http://concourse-web.cicd.svc:8080/runtime/v1/step-envelope/":        "http://concourse-web.cicd.svc:8080/runtime/v1/run-credential",
		"http://concourse-web.cicd.svc:8080/runtime/v1/step-envelope?a=b#top": "http://concourse-web.cicd.svc:8080/runtime/v1/run-credential",
	} {
		got, err := Config{StepEnvelopeURL: envelope}.RunCredentialURL()
		if err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", envelope, got, err, want)
		}
	}
	for _, envelope := range []string{"", "concourse-web:8080/runtime/v1/step-envelope", "ftp://web/runtime/v1/step-envelope",
		"http:///runtime/v1/step-envelope", "http://web", "http://web/", "http://web/runtime/v1/envelope", "http://web/%zz"} {
		if got, err := (Config{StepEnvelopeURL: envelope}).RunCredentialURL(); err == nil {
			t.Errorf("%q derived %q; it names no step envelope route", envelope, got)
		}
	}
}

// These routes sit outside the web's auth and the web's server sets no
// timeout, so each request bounds its own connection, and a connection that
// cannot be bounded is not served at all.
func TestTheRunCredentialRoutesServeNoConnectionTheyCannotBound(t *testing.T) {
	c := newCredentialRoutes(t)
	offer, err := c.store.offer("uid-exact-a", 7, canaryCredential)
	if err != nil {
		t.Fatal(err)
	}
	defer offer.close()
	for path, serve := range map[string]http.HandlerFunc{RunCredentialPath: c.handler.ServePoll, RunCredentialReadyPath: c.handler.ServeReady} {
		request := overStepChannel(httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"run_id":7}`)))
		request.Header.Set("Authorization", "Bearer tok-a")
		// A bare recorder takes no deadline.
		recorder := httptest.NewRecorder()
		serve(recorder, request)
		if recorder.Code != http.StatusServiceUnavailable || recorder.Body.Len() != 0 {
			t.Errorf("POST %s on a connection that takes no deadline answered %d %q, want a bare 503", path, recorder.Code, recorder.Body)
		}
	}
	if logged := string(c.logger.Buffer().Contents()); !strings.Contains(logged, "run-credential-connection-unbounded") {
		t.Errorf("the refusal was not logged: %s", logged)
	}
}

// A caller that sends its body, or reads its answer, slower than the
// request's budget is cut off at the budget: the handler returns, and with
// it the wait it held and its copy of the credential.
func TestARunCredentialRequestIsOverAtItsBudgetHoweverSlowItsCaller(t *testing.T) {
	const budget = 300 * time.Millisecond
	serve := func(t *testing.T, c *credentialRoutes, path string) (address string, returned <-chan time.Duration) {
		done := make(chan time.Duration, 1)
		c.handler.requestBudget = budget
		server := httptest.NewServer(servedOverStepChannel(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			began := time.Now()
			if path == RunCredentialReadyPath {
				c.handler.ServeReady(w, r)
			} else {
				c.handler.ServePoll(w, r)
			}
			done <- time.Since(began)
		})))
		t.Cleanup(server.Close)
		return server.Listener.Addr().String(), done
	}
	over := func(t *testing.T, returned <-chan time.Duration) {
		t.Helper()
		select {
		case took := <-returned:
			if took < budget {
				t.Errorf("the handler returned after %s, before its %s budget: the caller was not slow enough to prove anything", took, budget)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the handler was still serving its caller long after its %s budget", budget)
		}
	}

	for _, path := range []string{RunCredentialPath, RunCredentialReadyPath} {
		t.Run("a body that never arrives, "+path, func(t *testing.T) {
			c := newCredentialRoutes(t)
			address, returned := serve(t, c, path)
			conn, err := net.Dial("tcp", address)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			// The headers promise a body the caller then withholds.
			fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: web\r\nAuthorization: Bearer tok-a\r\nContent-Length: 64\r\n\r\n{", path)
			over(t, returned)
			if logged := string(c.logger.Buffer().Contents()); !strings.Contains(logged, "malformed request") {
				t.Errorf("the withheld body was not refused as malformed: %s", logged)
			}
		})
	}

	t.Run("an answer that is never read", func(t *testing.T) {
		c := newCredentialRoutes(t)
		// Larger than any socket buffer, so the write cannot finish unread.
		offer, err := c.store.offer("uid-exact-a", 7, bytes.Repeat([]byte("k"), 32<<20))
		if err != nil {
			t.Fatal(err)
		}
		defer offer.close()
		address, returned := serve(t, c, RunCredentialPath)
		conn, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		body := `{"run_id":7}`
		fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: web\r\nAuthorization: Bearer tok-a\r\nContent-Length: %d\r\n\r\n%s", RunCredentialPath, len(body), body)
		over(t, returned)
		logged := string(c.logger.Buffer().Contents())
		if !strings.Contains(logged, "run-credential-answer-not-written") || strings.Contains(logged, "run-credential-taken") {
			t.Errorf("an answer that was not written was logged as taken: %s", logged)
		}
	})
}

// unwritable is a connection whose response body cannot be written.
type unwritable struct{ *connRecorder }

func (unwritable) Write([]byte) (int, error) { return 0, errors.New("the connection is gone") }

// "Taken" is what an operator reads to learn a pod was sent a credential, so
// it is said only of an answer that was written.
func TestAPollWhoseAnswerCouldNotBeWrittenIsNotLoggedAsTaken(t *testing.T) {
	c := newCredentialRoutes(t)
	offer, err := c.store.offer("uid-exact-a", 7, canaryCredential)
	if err != nil {
		t.Fatal(err)
	}
	defer offer.close()
	request := overStepChannel(httptest.NewRequest(http.MethodPost, RunCredentialPath, strings.NewReader(`{"run_id":7}`)))
	request.Header.Set("Authorization", "Bearer tok-a")
	c.handler.ServePoll(unwritable{newConnRecorder()}, request)
	logged := string(c.logger.Buffer().Contents())
	if !strings.Contains(logged, "run-credential-answer-not-written") || strings.Contains(logged, "run-credential-taken") {
		t.Errorf("an answer that was not written was logged as taken: %s", logged)
	}
	if strings.Contains(logged, "CANARY") {
		t.Errorf("the log carries the credential: %s", logged)
	}
	// The offer is still the pod's to take.
	if _, _, credential := c.taken(c.poll("tok-a", 7)); !bytes.Equal(credential, canaryCredential) {
		t.Errorf("the pod could not take its credential again: %q", credential)
	}
}

// The producer checks a delivery ID's shape with its own copy of this rule
// (agent/session); the two share no code, so both are held to the golden's
// lists.
func TestADeliveryIDHasTheGoldensShape(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "agent", "session", "testdata", "run-credential-pull.json"))
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		DeliveryID struct {
			Is    []string `json:"is"`
			IsNot []string `json:"is_not"`
		} `json:"delivery_id"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	if len(golden.DeliveryID.Is) == 0 || len(golden.DeliveryID.IsNot) == 0 {
		t.Fatal("the golden lists no delivery IDs")
	}
	for _, id := range golden.DeliveryID.Is {
		if !isDeliveryID(id) {
			t.Errorf("%q is a delivery ID by the golden and not by this side", id)
		}
	}
	for _, id := range golden.DeliveryID.IsNot {
		if isDeliveryID(id) {
			t.Errorf("%q is no delivery ID by the golden and one by this side", id)
		}
	}
}
