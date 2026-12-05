package jetbridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bytes"
	"code.cloudfoundry.org/lager/v3/lagertest"
	"errors"
	"io"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"net"
	"os"
	"time"
)

// tokenReviewDouble answers TokenReviews the way the API server does for a
// projected token: the token string names the pod it is bound to, whose UID
// is "uid-<name>" as stepJobPod and runningJobPod make it.
func tokenReviewDouble(clientset *fake.Clientset, pods map[string]string) {
	bound := map[string]boundPod{}
	for token, name := range pods {
		bound[token] = boundPod{name: name, uid: "uid-" + name}
	}
	tokenReviewDoubleFor(clientset, bound)
}

// boundPod is the pod a projected token says it is bound to.
type boundPod struct{ name, uid string }

// tokenReviewDoubleFor is tokenReviewDouble with each token's pod UID said
// outright, for a token minted for an earlier pod of the same name.
func tokenReviewDoubleFor(clientset *fake.Clientset, pods map[string]boundPod) {
	clientset.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, k8sruntime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
		pod, ok := pods[review.Spec.Token]
		if !ok || len(review.Spec.Audiences) != 1 || review.Spec.Audiences[0] != StepTokenAudience {
			review.Status = authenticationv1.TokenReviewStatus{Authenticated: false, Error: "invalid"}
			return true, review, nil
		}
		review.Status = authenticationv1.TokenReviewStatus{
			Authenticated: true,
			Audiences:     []string{StepTokenAudience},
			User: authenticationv1.UserInfo{
				Username: "system:serviceaccount:test-ns:default",
				Extra: map[string]authenticationv1.ExtraValue{
					podNameExtraKey: {pod.name},
					podUIDExtraKey:  {pod.uid},
				},
			},
		}
		return true, review, nil
	})
}

func stepJobPod(name, job string) *corev1.Pod {
	controller := true
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: "test-ns", UID: types.UID("uid-" + name),
		Labels:          map[string]string{jobNameLabelKey: job, runtimeLabelKey: StepRuntimeJob},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job, Controller: &controller}},
	}}
}

func TestStepEnvelopeHandler(t *testing.T) {
	clientset := fake.NewSimpleClientset(stepJobPod("job-a-xyz", "job-a"), stepJobPod("job-a-second", "job-a"),
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pause", Namespace: "test-ns", UID: "uid-pause"}})
	tokenReviewDoubleFor(clientset, map[string]boundPod{
		"tok-a": {"job-a-xyz", "uid-job-a-xyz"}, "tok-second": {"job-a-second", "uid-job-a-second"}, "tok-pause": {"pause", "uid-pause"},
		// Minted for an earlier pod that had the name job-a-xyz has now.
		"tok-earlier": {"job-a-xyz", "uid-of-an-earlier-pod"},
	})
	envelopes := NewStepEnvelopes()
	handler := &StepEnvelopeHandler{Logger: lagertest.NewTestLogger("envelope"), Clientset: clientset, Namespace: "test-ns", Envelopes: envelopes}

	post := func(token string) *httptest.ResponseRecorder {
		request := overStepChannel(httptest.NewRequest(http.MethodPost, StepEnvelopePath, strings.NewReader("{}")))
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		recorder := newConnRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.ResponseRecorder
	}

	// A writer that takes no deadline is a connection nothing bounds: the
	// envelope is not served through it, whatever the token.
	envelopes.Register("job-unbounded", StepEnvelope{})
	unbounded := httptest.NewRecorder()
	request := overStepChannel(httptest.NewRequest(http.MethodPost, StepEnvelopePath, strings.NewReader("{}")))
	request.Header.Set("Authorization", "Bearer tok-a")
	handler.ServeHTTP(unbounded, request)
	if unbounded.Code != http.StatusServiceUnavailable || unbounded.Body.Len() != 0 {
		t.Errorf("a writer with no deadlines: %d %q, want 503 and no body", unbounded.Code, unbounded.Body.String())
	}

	if got := post("").Code; got != http.StatusUnauthorized {
		t.Errorf("no token: %d", got)
	}
	if got := post("forged").Code; got != http.StatusUnauthorized {
		t.Errorf("a token the cluster rejects: %d", got)
	}
	if got := post("tok-pause").Code; got != http.StatusForbidden {
		t.Errorf("a pod no Job owns: %d", got)
	}
	if got := post("tok-a").Code; got != http.StatusServiceUnavailable {
		t.Errorf("before the envelope is registered: %d, want 503 so the launcher retries", got)
	}

	envelopes.Register("job-a", StepEnvelope{Stdin: []byte(`{"source":{"uri":"x"}}`)})
	recorder := post("tok-a")
	if recorder.Code != http.StatusOK {
		t.Fatalf("registered: %d %s", recorder.Code, recorder.Body.String())
	}
	var response stepEnvelopeResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if string(response.Stdin) != `{"source":{"uri":"x"}}` {
		t.Errorf("stdin = %q", response.Stdin)
	}
	if got := post("tok-a").Code; got != http.StatusOK {
		t.Errorf("the same pod asking again: %d", got)
	}
	if got := post("tok-second").Code; got != http.StatusConflict {
		t.Errorf("a second pod of the same Job: %d, want 409", got)
	}
	// A token is its pod's, by UID: a later pod of the same name is another
	// pod, and the envelope the name's Job has is not handed to the token.
	if got := post("tok-earlier").Code; got != http.StatusUnauthorized {
		t.Errorf("a token bound to an earlier pod of the same name: %d, want 401", got)
	}

	deleted, _ := clientset.CoreV1().Pods("test-ns").Get(context.Background(), "job-a-xyz", metav1.GetOptions{})
	now := metav1.Now()
	deleted.DeletionTimestamp = &now
	_, _ = clientset.CoreV1().Pods("test-ns").Update(context.Background(), deleted, metav1.UpdateOptions{})
	if got := post("tok-a").Code; got != http.StatusUnauthorized {
		t.Errorf("a terminating pod: %d", got)
	}
}

// heldOpen reports how long the web kept a connection open after request
// was sent on it and nothing more was; it fails the test if the web was still
// holding it long after.
func heldOpen(t *testing.T, address, request string) time.Duration {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	began := time.Now()
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(began.Add(10 * time.Second))
	if _, err := io.Copy(io.Discard, conn); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the web was still holding the connection %s after the request", time.Since(began))
	}
	return time.Since(began)
}

// The envelope route sits outside the web's auth, on a server with no
// timeouts. A caller that promises a body and withholds it (the server waits
// for an unread body before it answers, even a 401), or that does not read
// the envelope it is sent, is cut off at the request's budget.
func TestAStepEnvelopeRequestIsOverAtItsBudgetHoweverSlowItsCaller(t *testing.T) {
	const budget = 300 * time.Millisecond
	clientset := fake.NewSimpleClientset(stepJobPod("job-a-xyz", "job-a"))
	tokenReviewDouble(clientset, map[string]string{"tok-a": "job-a-xyz"})
	envelopes := NewStepEnvelopes()
	// Larger than any socket buffer, so the write cannot finish unread.
	envelopes.Register("job-a", StepEnvelope{Stdin: bytes.Repeat([]byte("e"), 32<<20)})
	handler := &StepEnvelopeHandler{Logger: lagertest.NewTestLogger("envelope"), Clientset: clientset, Namespace: "test-ns",
		Envelopes: envelopes, requestBudget: budget}
	returned := make(chan time.Duration, 1)
	server := httptest.NewServer(servedOverStepChannel(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		began := time.Now()
		handler.ServeHTTP(w, r)
		returned <- time.Since(began)
	})))
	defer server.Close()
	address := server.Listener.Addr().String()

	t.Run("no token, and a body that never arrives", func(t *testing.T) {
		request := "POST " + StepEnvelopePath + " HTTP/1.1\r\nHost: web\r\nContent-Length: 64\r\n\r\n{"
		if held := heldOpen(t, address, request); held < budget {
			t.Errorf("the connection closed after %s, before the %s budget: the caller was not slow enough to prove anything", held, budget)
		}
		<-returned
	})

	t.Run("an envelope that is never read", func(t *testing.T) {
		conn, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "POST "+StepEnvelopePath+" HTTP/1.1\r\nHost: web\r\nAuthorization: Bearer tok-a\r\nContent-Length: 2\r\n\r\n{}"); err != nil {
			t.Fatal(err)
		}
		select {
		case took := <-returned:
			if took < budget {
				t.Errorf("the handler returned after %s, before its %s budget: the caller was not slow enough to prove anything", took, budget)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the handler was still writing an envelope nobody read long after its %s budget", budget)
		}
	})
}

// The Run credential routes are bounded the same way, before they look for a
// token: a caller with none that withholds its body is cut off too.
func TestARunCredentialRequestWithNoTokenIsOverAtItsBudget(t *testing.T) {
	const budget = 300 * time.Millisecond
	c := newCredentialRoutes(t)
	c.handler.requestBudget = budget
	for path, serve := range map[string]http.HandlerFunc{RunCredentialPath: c.handler.ServePoll, RunCredentialReadyPath: c.handler.ServeReady} {
		server := httptest.NewServer(servedOverStepChannel(serve))
		defer server.Close()
		request := "POST " + path + " HTTP/1.1\r\nHost: web\r\nContent-Length: 64\r\n\r\n{"
		if held := heldOpen(t, server.Listener.Addr().String(), request); held < budget {
			t.Errorf("%s: the connection closed after %s, before the %s budget", path, held, budget)
		}
	}
}
