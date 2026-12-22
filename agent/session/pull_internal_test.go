package session

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// pulledFrom is a handoff pulled from a web, reached at route, that offers
// credential at once and answers every acknowledgement ready. The second
// result is the path of each request the web has seen.
func pulledFrom(t *testing.T, credential string, route string) (*credentialPull, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/ready") {
			io.WriteString(w, "{\"run_id\":7,\"status\":\"ready\"}\n")
			return
		}
		fmt.Fprintf(w, `{"run_id":7,"delivery":"000102030405060708090a0b0c0d0e0f","credential":%q}`, base64.StdEncoding.EncodeToString([]byte(credential)))
	}))
	t.Cleanup(web.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	auth, err := PullCredentialHandoff(context.Background(), PullOptions{URL: web.URL + route, TokenFile: token, RunID: 7, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { auth.Close() })
	return auth.(*credentialPull), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...)
	}
}

// Given a trust anchor file, the handoff's roots are that file's certificate
// and nothing else: not the anchor added to the roots of the worker image. A
// certificate from a CA those roots hold would then be accepted for the
// web's name, and the worker would tell it its step token and take its
// credential. What a system root pool holds differs by platform and is read
// once per process, so a served certificate cannot show this the same way
// everywhere; the pool the client was given is read instead. On Linux the
// system pool carries no mark of being one, so a client that added the
// anchor to it is caught here only where the image has roots on disk; where
// it has none, that client's roots are the anchor alone.
func TestTheTrustAnchorFileIsTheOnlyRootOfThePulledHandoff(t *testing.T) {
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "a step channel authority"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, key)
	if err != nil {
		t.Fatal(err)
	}
	anchor, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	anchorFile := filepath.Join(t.TempDir(), "step-ca.pem")
	if err := os.WriteFile(anchorFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o444); err != nil {
		t.Fatal(err)
	}
	auth, err := PullCredentialHandoff(context.Background(), PullOptions{
		URL: "https://web-step.cicd.svc:8444/runtime/v1/run-credential", TokenFile: filepath.Join(t.TempDir(), "token"),
		CAFile: anchorFile, RunID: 7, Timeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()
	want := x509.NewCertPool()
	want.AddCert(anchor)
	config := auth.(*credentialPull).client.Transport.(*http.Transport).TLSClientConfig
	if config == nil || config.RootCAs == nil {
		t.Fatal("the client has no roots of its own: it would verify the web against the system's")
	}
	if !config.RootCAs.Equal(want) {
		t.Error("the client's roots are not the trust anchor alone")
	}
}

// The acknowledgement route is the element "ready" under the URL the runtime
// gave, however that URL was written.
func TestAPulledHandoffAcknowledgesUnderItsURLHoweverItWasWritten(t *testing.T) {
	for route, want := range map[string][]string{
		"/runtime/v1/run-credential":  {"/runtime/v1/run-credential", "/runtime/v1/run-credential/ready"},
		"/runtime/v1/run-credential/": {"/runtime/v1/run-credential/", "/runtime/v1/run-credential/ready"},
	} {
		pull, paths := pulledFrom(t, "a-credential", route)
		if _, err := io.ReadAll(pull); err != nil {
			t.Fatalf("%s: %v", route, err)
		}
		if err := pull.Acknowledge(); err != nil {
			t.Fatalf("%s: %v", route, err)
		}
		if got := paths(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
			t.Errorf("a handoff from %s asked %v, want %v", route, got, want)
		}
	}
}

// The handoff holds the credential in one slice, and zeroes it when the
// handoff ends: when it is closed, and when it is acknowledged.
func TestAPulledHandoffZeroesItsCredentialWhenItEnds(t *testing.T) {
	const credential = "CANARY-worker-held-credential"
	for name, end := range map[string]func(*credentialPull) error{
		"closed":       func(pull *credentialPull) error { return pull.Close() },
		"acknowledged": func(pull *credentialPull) error { return pull.Acknowledge() },
	} {
		pull, _ := pulledFrom(t, credential, "/runtime/v1/run-credential")
		// Half is read, so both the read and the unread part are held.
		half := make([]byte, len(credential)/2)
		if _, err := io.ReadFull(pull, half); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		held := pull.credential
		if string(held) != credential {
			t.Fatalf("%s: the handoff holds %q", name, held)
		}
		if err := end(pull); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Trim(string(held), "\x00") != "" {
			t.Errorf("%s: the handoff's credential was not zeroed: %q", name, held)
		}
		if pull.credential != nil || pull.unread != nil {
			t.Errorf("%s: the handoff still refers to its credential", name)
		}
	}
}

// The web checks a delivery ID's shape with its own copy of this rule
// (atc/worker/jetbridge); the two share no code, so both are held to the
// golden's lists.
func TestADeliveryIDHasTheGoldensShape(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "run-credential-pull.json"))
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
