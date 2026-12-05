package jetbridge

// The two routes of the Run credential pull (ADR-0017), which a Run's result
// producer calls from inside its step Job's pod:
//
//	POST <RunCredentialPath>        {"run_id":N}
//	    200 {"run_id":N,"delivery":"<hex>","credential":"<base64>"}
//	    204 nothing is offered to this pod here; ask again
//	POST <RunCredentialReadyPath>   {"run_id":N,"delivery":"<hex>"}
//	    200 {"run_id":N,"status":"ready"}
//
// Both authenticate the pod the way the step envelope route does, then
// require an exact execution's step Job pod. The credential is in the 200's
// body and nowhere else: no log line, no error text and no header carries it
// or anything derived from it.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"code.cloudfoundry.org/lager/v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// RunCredentialPath is where a Run's result producer asks the web for its
	// credential under the job step runtime, and RunCredentialReadyPath where
	// it acknowledges having staged it. The web serves them beside
	// StepEnvelopePath; a pod learns the first from RunCredentialURLEnv.
	RunCredentialPath      = "/runtime/v1/run-credential"
	RunCredentialReadyPath = RunCredentialPath + "/ready"

	// RunCredentialURLEnv and StepTokenFileEnv name the variables by which an
	// exact task's main container is told where its command asks for a Run
	// credential, and which file holds the pod's step token. The job step
	// runtime sets them where it builds an exact task's step Job
	// (Container.runCredentialPullEnv).
	RunCredentialURLEnv = "JETBRIDGE_RUN_CREDENTIAL_URL"
	StepTokenFileEnv    = "JETBRIDGE_STEP_TOKEN_FILE"
	// StepCAFileEnv names the variable a Run's worker reads the file of the
	// step channel trust anchor from, to verify the web against. The job
	// step runtime sets it beside the other two.
	StepCAFileEnv = "JETBRIDGE_STEP_CA_FILE"

	// runCredentialRequestLimit caps the body of either request, which is a
	// Run ID and at most a delivery ID.
	runCredentialRequestLimit = 256
	// runCredentialPollHold is how long a poll that finds no offer is held
	// before it is answered 204.
	runCredentialPollHold = 2 * time.Second
	// runCredentialVerdictWait is how long an acknowledgement waits for the
	// delivery's check of the pod before it is answered 503.
	runCredentialVerdictWait = 10 * time.Second
	// runCredentialRequestBudget is how long either request may take from
	// the moment its handler starts: reading its body, the token's review,
	// the hold or the wait, and writing its answer. Past it the connection's
	// reads and writes fail and the request is over, whoever was slow. The
	// step channel's listener bounds a whole request more loosely than
	// this, and a caller here holds a rendezvous wait and, on a poll's 200,
	// a copy of the credential.
	runCredentialRequestBudget = time.Minute
)

// RunCredentialHandler serves the Run credential pull's two routes from one
// web's rendezvous.
type RunCredentialHandler struct {
	Logger      lager.Logger
	Clientset   kubernetes.Interface
	Namespace   string
	Credentials *RunCredentials

	// pollHold, verdictWait and requestBudget replace runCredentialPollHold,
	// runCredentialVerdictWait and runCredentialRequestBudget when set. Only
	// a test sets them.
	pollHold, verdictWait, requestBudget time.Duration
}

// runCredentialRequest is the body of both requests; a poll sends no delivery.
type runCredentialRequest struct {
	RunID    int    `json:"run_id"`
	Delivery string `json:"delivery,omitempty"`
}

// runCredentialReady is the body of an acknowledgement's 200.
type runCredentialReady struct {
	RunID  int    `json:"run_id"`
	Status string `json:"status"`
}

// ServePoll answers a producer asking for its Run's credential.
//
//	200  the credential; the same pod may ask again until it acknowledges
//	204  nothing is offered to this pod here, after holding the request
//	400  the body is not a Run ID
//	401  the step token was refused
//	403  the pod is not an exact execution's step Job pod
//	409  the pod asked for another Run than the offer's; the offer is failed
//	410  the pod's offer here is acknowledged or closed
//	503  the token or the pod could not be read, the web is shutting down, or
//	     the request's connection cannot be held to a deadline
func (h *RunCredentialHandler) ServePoll(w http.ResponseWriter, r *http.Request) {
	pod, request, ok := h.admit(w, r, false)
	if !ok {
		return
	}
	hold := h.pollHold
	if hold == 0 {
		hold = runCredentialPollHold
	}
	taken, err := h.Credentials.take(r.Context(), pod.UID, request.RunID, hold)
	defer clear(taken.credential)
	switch {
	case err == nil:
	case errors.Is(err, errNoCredentialOffer):
		w.WriteHeader(http.StatusNoContent)
		return
	case errors.Is(err, errCredentialRunMismatch):
		h.Logger.Info("run-credential-offer-failed", lager.Data{"pod": pod.Name, "run": request.RunID, "reason": err.Error()})
		http.Error(w, "the credential offered to this pod is for another Run", http.StatusConflict)
		return
	case errors.Is(err, errCredentialOfferClosed):
		h.Logger.Info("run-credential-offer-closed", lager.Data{"pod": pod.Name, "run": request.RunID})
		http.Error(w, "this pod's credential offer is closed", http.StatusGone)
		return
	default:
		h.Logger.Info("run-credential-unavailable", lager.Data{"pod": pod.Name, "reason": err.Error()})
		http.Error(w, "the web cannot answer yet", http.StatusServiceUnavailable)
		return
	}

	// One buffer holds the answer, sized so no append moves it and leaves a
	// copy behind, and it is zeroed once written, as the rendezvous's copy
	// above is. That is every copy this handler makes. It cannot reach the
	// ones made beneath it: net/http's buffered writer for the connection,
	// TLS records when the web terminates TLS, and the kernel's socket
	// buffer hold the response until they are reused or freed. Nor is this
	// the first copy the web made: the owner's upload was read through
	// net/http's buffers into a slice io.ReadAll grew by copying, and only
	// the last of those is the one the Run zeroes. The pod's side decodes
	// this JSON and its base64 through buffers of its own.
	head := fmt.Appendf(nil, `{"run_id":%d,"delivery":%q,"credential":"`, taken.runID, taken.delivery)
	body := make([]byte, 0, len(head)+base64.StdEncoding.EncodedLen(len(taken.credential))+2)
	defer clear(body[:cap(body)])
	body = append(body, head...)
	body = base64.StdEncoding.AppendEncode(body, taken.credential)
	body = append(body, '"', '}')
	clear(taken.credential)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	// The write is bounded by the request's budget: a pod that does not read
	// its answer does not hold these bytes here.
	if _, err := w.Write(body); err != nil {
		// The pod may have all, some or none of it, and may ask again.
		h.Logger.Info("run-credential-answer-not-written", lager.Data{"pod": pod.Name, "run": taken.runID, "reason": err.Error()})
		return
	}
	h.Logger.Info("run-credential-taken", lager.Data{"pod": pod.Name, "run": taken.runID})
}

// ServeReady answers a producer acknowledging that it staged the credential
// of one delivery. The answer is the delivery's verdict on the pod, checked
// after the acknowledgement.
//
//	200  ready: the pod was still the pod afterwards; repeatable
//	400  the body is not a Run ID and a delivery ID
//	401  the step token was refused
//	403  the pod is not an exact execution's step Job pod
//	404  this web holds no such delivery for the pod
//	409  the delivery failed after the acknowledgement
//	410  the delivery had given up before the acknowledgement
//	503  no verdict yet, the token or the pod could not be read, the web is
//	     shutting down, or the request's connection cannot be held to a
//	     deadline; asking again is safe
func (h *RunCredentialHandler) ServeReady(w http.ResponseWriter, r *http.Request) {
	pod, request, ok := h.admit(w, r, true)
	if !ok {
		return
	}
	wait := h.verdictWait
	if wait == 0 {
		wait = runCredentialVerdictWait
	}
	err := h.Credentials.acknowledge(r.Context(), pod.UID, request.RunID, request.Delivery, wait)
	data := lager.Data{"pod": pod.Name, "run": request.RunID}
	switch {
	case err == nil:
		h.Logger.Info("run-credential-ready", data)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(runCredentialReady{RunID: request.RunID, Status: "ready"})
	case errors.Is(err, errNoSuchDelivery):
		h.Logger.Info("run-credential-delivery-unknown", data)
		http.Error(w, "this web holds no such delivery for this pod", http.StatusNotFound)
	case errors.Is(err, errCredentialDeliveryFailed):
		h.Logger.Info("run-credential-delivery-failed", data)
		http.Error(w, "the delivery failed after it was acknowledged", http.StatusConflict)
	case errors.Is(err, errCredentialOfferWithdrawn):
		h.Logger.Info("run-credential-delivery-withdrawn", data)
		http.Error(w, "the delivery was withdrawn before it was acknowledged", http.StatusGone)
	default:
		h.Logger.Info("run-credential-verdict-unavailable", lager.Data{"pod": pod.Name, "run": request.RunID, "reason": err.Error()})
		http.Error(w, "the delivery has no verdict yet", http.StatusServiceUnavailable)
	}
}

// admit is what both routes do first: it marks the response uncacheable and
// its connection one-use, holds the connection to the request's budget,
// authenticates the pod, requires an exact execution's step Job pod, and
// reads the request. It has answered the request when it reports false.
func (h *RunCredentialHandler) admit(w http.ResponseWriter, r *http.Request, acknowledgement bool) (*corev1.Pod, runCredentialRequest, bool) {
	w.Header().Set("Cache-Control", "private, no-store")
	// The next request is balanced afresh across the web's replicas, whatever
	// the client would have done.
	w.Header().Set("Connection", "close")
	// Both deadlines are set before anything is read or decided, and a
	// connection that cannot take them is not served: these routes sit
	// outside the web's own auth, and nothing else bounds a caller that
	// sends its body, or reads its answer, a byte at a time.
	budget := h.requestBudget
	if budget == 0 {
		budget = runCredentialRequestBudget
	}
	deadline := time.Now().Add(budget)
	controller := http.NewResponseController(w)
	if err := errors.Join(controller.SetReadDeadline(deadline), controller.SetWriteDeadline(deadline)); err != nil {
		h.Logger.Error("run-credential-connection-unbounded", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		return nil, runCredentialRequest{}, false
	}
	if refusedWithoutTLS(h.Logger, w, r) {
		return nil, runCredentialRequest{}, false
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return nil, runCredentialRequest{}, false
	}
	token, ok := stepPodToken(r)
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return nil, runCredentialRequest{}, false
	}
	reviewCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	pod, err := stepPodAuthenticator{clientset: h.Clientset, namespace: h.Namespace}.review(reviewCtx, token)
	if errors.Is(err, errTokenReviewUnavailable) {
		h.Logger.Info("run-credential-review-unavailable", lager.Data{"reason": err.Error()})
		http.Error(w, "the token could not be verified yet", http.StatusServiceUnavailable)
		return nil, runCredentialRequest{}, false
	}
	if err != nil {
		h.Logger.Info("run-credential-refused", lager.Data{"reason": err.Error()})
		w.WriteHeader(http.StatusUnauthorized)
		return nil, runCredentialRequest{}, false
	}
	if owningStepJob(pod.ObjectMeta) == "" || pod.Labels[runtimeLabelKey] != StepRuntimeJob || pod.Labels[exactExecutionLabelKey] == "" {
		h.Logger.Info("run-credential-refused", lager.Data{"pod": pod.Name, "reason": "not an exact execution's step job pod"})
		w.WriteHeader(http.StatusForbidden)
		return nil, runCredentialRequest{}, false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, runCredentialRequestLimit))
	var request runCredentialRequest
	if err != nil || json.Unmarshal(raw, &request) != nil || request.RunID < 1 ||
		(acknowledgement && !isDeliveryID(request.Delivery)) {
		h.Logger.Info("run-credential-refused", lager.Data{"pod": pod.Name, "reason": "malformed request"})
		w.WriteHeader(http.StatusBadRequest)
		return nil, runCredentialRequest{}, false
	}
	return pod, request, true
}

// isDeliveryID reports whether id has the shape of a delivery ID: sixteen
// bytes in lowercase hex.
func isDeliveryID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
