package session

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

// The pulled handoff's client takes no proxy from the environment: the step
// token and the credential go to the web and nowhere a variable in the pod
// names. Go exempts loopback from the environment's proxies, so a request to
// a test server cannot show this; the transport itself is read.
func TestThePulledHandoffTakesNoProxyFromTheEnvironment(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.invalid:3128")
	t.Setenv("HTTPS_PROXY", "http://proxy.invalid:3128")
	auth, err := PullCredentialHandoff(context.Background(), PullOptions{
		URL: "http://web.cicd.svc:8080/runtime/v1/run-credential", TokenFile: filepath.Join(t.TempDir(), "token"), RunID: 7, Timeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()
	transport := auth.(*credentialPull).client.Transport.(*http.Transport)
	if transport.Proxy != nil {
		t.Error("the transport has a proxy function")
	}
	if !transport.DisableKeepAlives {
		t.Error("the transport keeps connections alive")
	}
}
