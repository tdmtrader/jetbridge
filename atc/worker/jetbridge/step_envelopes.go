package jetbridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"code.cloudfoundry.org/lager/v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
)

// StepEnvelope is what a step pod's launcher fetches before it runs the
// command: the bytes the command reads on stdin. For a check, get or put
// that is the resource request, with its interpolated source and params. It
// lives in the web's memory and in the pod's, never in a Kubernetes object.
type StepEnvelope struct {
	Stdin []byte
}

// StepEnvelopes holds the envelopes of the step Jobs this web has started,
// by Job name. Each is handed out once, to the one pod the Job owns. A web
// restart loses them; a step resumed by a new web registers its envelope
// again when its Run is replayed, and a pod that asks before that is told to
// retry.
type StepEnvelopes struct {
	mu        sync.Mutex
	envelopes map[string]*registeredEnvelope
}

type registeredEnvelope struct {
	envelope StepEnvelope
	takenBy  string
	// startGate, when set, runs before the envelope is served and must
	// succeed first: an exact execution records its start there
	// (exact_job_process.go).
	startGate func(context.Context, *corev1.Pod) error
}

func NewStepEnvelopes() *StepEnvelopes {
	return &StepEnvelopes{envelopes: map[string]*registeredEnvelope{}}
}

// Register records a step Job's envelope, replacing any earlier one.
func (s *StepEnvelopes) Register(jobName string, envelope StepEnvelope) {
	s.RegisterWithStartGate(jobName, envelope, nil)
}

// RegisterWithStartGate is Register with a gate Serve runs before it hands
// the envelope over; a nil gate is Register.
func (s *StepEnvelopes) RegisterWithStartGate(jobName string, envelope StepEnvelope, gate func(context.Context, *corev1.Pod) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.envelopes[jobName] = &registeredEnvelope{envelope: envelope, startGate: gate}
}

// Forget drops a step Job's envelope once the step is over.
func (s *StepEnvelopes) Forget(jobName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.envelopes, jobName)
}

var (
	errEnvelopeUnknown = errors.New("no step envelope registered for this job")
	errEnvelopeTaken   = errors.New("this job's step envelope was already delivered to another pod")
)

// Take hands a Job's envelope to the pod named by UID. The same pod may
// take it again (a launcher that lost the response retries); another pod of
// the same Job may not.
func (s *StepEnvelopes) Take(jobName, podUID string) (StepEnvelope, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	registered, ok := s.envelopes[jobName]
	if !ok {
		return StepEnvelope{}, errEnvelopeUnknown
	}
	if registered.takenBy != "" && registered.takenBy != podUID {
		return StepEnvelope{}, errEnvelopeTaken
	}
	registered.takenBy = podUID
	return registered.envelope, nil
}

// Serve is Take for the pod the launcher's token is bound to, with the
// envelope's start gate run first. A pod another pod's take shuts out is
// refused before the gate; the gate's refusal leaves the envelope untaken.
func (s *StepEnvelopes) Serve(ctx context.Context, jobName string, pod *corev1.Pod) (StepEnvelope, error) {
	s.mu.Lock()
	registered, ok := s.envelopes[jobName]
	var gate func(context.Context, *corev1.Pod) error
	if ok {
		if registered.takenBy != "" && registered.takenBy != string(pod.UID) {
			s.mu.Unlock()
			return StepEnvelope{}, errEnvelopeTaken
		}
		gate = registered.startGate
	}
	s.mu.Unlock()
	if !ok {
		return StepEnvelope{}, errEnvelopeUnknown
	}
	if gate != nil {
		if err := gate(ctx, pod); err != nil {
			return StepEnvelope{}, err
		}
	}
	return s.Take(jobName, string(pod.UID))
}

// StepEnvelopeHandler serves POST <StepEnvelopeURL>. The caller is a step
// pod's launcher presenting the pod-bound projected ServiceAccount token the
// Job's pod template mounts. The token is verified with a TokenReview for
// the StepTokenAudience; the pod it names is read and must be the one pod
// of a step Job this web registered an envelope for.
type StepEnvelopeHandler struct {
	Logger    lager.Logger
	Clientset kubernetes.Interface
	Namespace string
	Envelopes *StepEnvelopes

	// requestBudget replaces stepEnvelopeRequestBudget when set. Only a test
	// sets it.
	requestBudget time.Duration
}

// stepEnvelopeRequestBudget is how long a request for an envelope may take
// from the moment its handler starts. Past it the connection's reads and
// writes fail. The web's server sets no timeout of its own and this route
// sits outside web auth, so nothing else bounds a caller that never reads the
// envelope it is sent, or that promises a body and withholds it: the handler
// reads no body, and the server drains an unread one before it answers.
const stepEnvelopeRequestBudget = time.Minute

// stepEnvelopeResponse is the body the launcher reads.
type stepEnvelopeResponse struct {
	Stdin []byte `json:"stdin,omitempty"`
}

// StepEnvelopePath is the path the web serves step envelopes on. The
// chart's --kubernetes-step-envelope-url names it on the web's Service.
const StepEnvelopePath = "/runtime/v1/step-envelope"

func (h *StepEnvelopeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	budget := h.requestBudget
	if budget == 0 {
		budget = stepEnvelopeRequestBudget
	}
	deadline := time.Now().Add(budget)
	controller := http.NewResponseController(w)
	// A writer that is no connection has none to bound, and says so; any
	// other failure is a connection left unbounded, which is not served.
	// That the web hands this route a connection's writer is atccmd's to
	// keep, and its test's to show.
	if err := errors.Join(controller.SetReadDeadline(deadline), controller.SetWriteDeadline(deadline)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		h.Logger.Error("step-envelope-connection-unbounded", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	token, ok := stepPodToken(r)
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	pod, err := stepPodAuthenticator{clientset: h.Clientset, namespace: h.Namespace}.review(ctx, token)
	if errors.Is(err, errTokenReviewUnavailable) {
		// The API did not answer; nothing was refused. The launcher
		// retries a 5xx and gives up on anything else.
		h.Logger.Info("step-envelope-review-unavailable", lager.Data{"reason": err.Error()})
		http.Error(w, "the token could not be verified yet", http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		h.Logger.Info("step-envelope-refused", lager.Data{"reason": err.Error()})
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	job := owningStepJob(pod.ObjectMeta)
	if job == "" || pod.Labels[runtimeLabelKey] != StepRuntimeJob {
		h.Logger.Info("step-envelope-refused", lager.Data{"pod": pod.Name, "reason": "not a step job's pod"})
		w.WriteHeader(http.StatusForbidden)
		return
	}
	envelope, err := h.Envelopes.Serve(ctx, job, pod)
	switch {
	case errors.Is(err, errEnvelopeUnknown):
		// The web that registered it is gone, or the step has not been
		// resumed yet. The launcher retries until its own deadline.
		h.Logger.Info("step-envelope-not-registered", lager.Data{"job": job, "pod": pod.Name})
		http.Error(w, "step envelope not registered yet", http.StatusServiceUnavailable)
		return
	case errors.Is(err, ErrStepEnvelopeNotReady):
		h.Logger.Info("step-envelope-not-ready", lager.Data{"job": job, "pod": pod.Name, "reason": err.Error()})
		http.Error(w, "step envelope not ready yet", http.StatusServiceUnavailable)
		return
	case err != nil:
		h.Logger.Error("step-envelope-refused", err, lager.Data{"job": job, "pod": pod.Name})
		w.WriteHeader(http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(stepEnvelopeResponse{Stdin: envelope.Stdin})
}
