package behavioral_test

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The step channel through the chart (docs/adr/0019): under the job step
// runtime the web serves step pods on a TLS listener of its own, behind a
// ClusterIP Service of its own. The spec that uses these runs in the
// runtime-switch container, which is where this suite deploys the job step
// runtime.

const (
	// stepChannelPort is the chart's concourse.stepChannelPort, the default
	// of the web's --kubernetes-step-channel-bind-port.
	stepChannelPort = "8444"
	// webHTTPPort is the web's own HTTP port.
	webHTTPPort = "8080"

	stepEnvelopePath       = "/runtime/v1/step-envelope"
	runCredentialPath      = "/runtime/v1/run-credential"
	runCredentialReadyPath = "/runtime/v1/run-credential/ready"
)

var stepChannelAnchorPattern = regexp.MustCompile(`"anchor_sha256":"([0-9a-f]{64})"`)

// stepChannelAnchorLogged is the SHA-256 of the trust anchor the web said its
// step channel serves under, in its step-channel-listening line.
func stepChannelAnchorLogged(line string) string {
	GinkgoHelper()
	match := stepChannelAnchorPattern.FindStringSubmatch(line)
	Expect(match).ToNot(BeNil(), "step-channel-listening names no trust anchor: %s", line)
	return match[1]
}

// stepChannelService is the one Service whose name ends -web-step.
func stepChannelService() corev1.Service {
	GinkgoHelper()
	services, err := kubeClient.CoreV1().Services(config.Namespace).List(context.Background(), metav1.ListOptions{})
	Expect(err).ToNot(HaveOccurred())
	var found []corev1.Service
	for _, service := range services.Items {
		if strings.HasSuffix(service.Name, "-web-step") {
			found = append(found, service)
		}
	}
	Expect(found).To(HaveLen(1), "want one step channel Service in %s", config.Namespace)
	return found[0]
}

// webStatus is the status the current web pod answers a request with on one
// of its ports, reached through the API server's proxy to the pod. scheme is
// how the API server speaks to the port: it verifies no certificate, so
// "https" shows that TLS is spoken there and not under which anchor.
func webStatus(scheme, port, method, path string) int {
	GinkgoHelper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pod := currentWebPod()
	var code int
	// The error is the status, for anything but 2xx: it is the code that is
	// read, and a request that never got one leaves it zero.
	_ = kubeClient.CoreV1().RESTClient().Verb(method).
		Namespace(config.Namespace).Resource("pods").Name(scheme + ":" + pod.Name + ":" + port).
		SubResource("proxy").Suffix(path).
		Body([]byte("{}")).Do(ctx).StatusCode(&code)
	Expect(code).ToNot(BeZero(), "%s %s on %s port %s of %s was not answered", method, path, scheme, port, pod.Name)
	return code
}

// expectStepPodRoutes says what each step pod route answers a caller with no
// step token on one of the web's ports: 401 where the route is served, 404
// where it is not.
func expectStepPodRoutes(scheme, port string, status int) {
	GinkgoHelper()
	for _, path := range []string{stepEnvelopePath, runCredentialPath, runCredentialReadyPath} {
		Expect(webStatus(scheme, port, http.MethodPost, path)).To(Equal(status), "POST %s on %s port %s", path, scheme, port)
	}
}
