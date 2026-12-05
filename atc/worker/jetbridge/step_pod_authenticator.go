package jetbridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"code.cloudfoundry.org/lager/v3"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// stepPodAuthenticator is how the web knows which step pod is asking, on
// every route a step pod calls. The pod presents the projected ServiceAccount
// token its step Job's template mounts: bound to that pod, for the
// StepTokenAudience, which the API server itself does not accept. A
// TokenReview verifies it and names the pod, which is then read from the API.
type stepPodAuthenticator struct {
	clientset kubernetes.Interface
	namespace string
}

const (
	podNameExtraKey = "authentication.kubernetes.io/pod-name"
	podUIDExtraKey  = "authentication.kubernetes.io/pod-uid"
)

// refusedWithoutTLS answers, and reports true for, a request that did not
// arrive over TLS. The step pod routes are served on the step channel's
// listener alone, which speaks nothing else, so such a request means the
// routes were wired onto another listener: a step token or a Run's
// credential must not cross it, whatever the caller presents.
func refusedWithoutTLS(logger lager.Logger, w http.ResponseWriter, r *http.Request) bool {
	if r.TLS != nil {
		return false
	}
	logger.Error("step-channel-request-without-tls", errors.New("a step pod route was reached on a listener that is not the step channel's"),
		lager.Data{"path": r.URL.Path})
	http.Error(w, "step channel requires TLS", http.StatusBadRequest)
	return true
}

// stepPodToken is the bearer token a request presents, if it presents one.
func stepPodToken(r *http.Request) (string, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	token = strings.TrimSpace(token)
	return token, ok && token != ""
}

// errTokenReviewUnavailable is a token that could not be verified because the
// API failed, not because it was refused.
var errTokenReviewUnavailable = errors.New("the step token could not be verified")

// review verifies a step pod's token and returns the pod it is bound to, read
// from the API so its labels and owner are the cluster's word. An error that
// is errTokenReviewUnavailable refused nothing: the API did not answer. Any
// other is a refusal.
func (a stepPodAuthenticator) review(ctx context.Context, token string) (*corev1.Pod, error) {
	review, err := a.clientset.AuthenticationV1().TokenReviews().Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{StepTokenAudience}},
	}, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("%w: token review: %v", errTokenReviewUnavailable, err)
	}
	if !review.Status.Authenticated {
		return nil, fmt.Errorf("token not authenticated: %s", review.Status.Error)
	}
	audienceOK := false
	for _, audience := range review.Status.Audiences {
		if audience == StepTokenAudience {
			audienceOK = true
		}
	}
	if !audienceOK {
		return nil, errors.New("token audience is not the step audience")
	}
	podName := firstExtra(review.Status.User.Extra, podNameExtraKey)
	podUID := firstExtra(review.Status.User.Extra, podUIDExtraKey)
	if podName == "" || podUID == "" {
		return nil, errors.New("token is not bound to a pod")
	}
	pod, err := a.clientset.CoreV1().Pods(a.namespace).Get(ctx, podName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("the token's pod is gone: %w", err)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: reading the token's pod: %v", errTokenReviewUnavailable, err)
	}
	if string(pod.UID) != podUID {
		return nil, errors.New("the token's pod UID does not match the pod")
	}
	if pod.DeletionTimestamp != nil {
		return nil, errors.New("the token's pod is terminating")
	}
	return pod, nil
}

func firstExtra(extra map[string]authenticationv1.ExtraValue, key string) string {
	values := extra[key]
	if len(values) == 0 {
		return ""
	}
	return values[0]
}
