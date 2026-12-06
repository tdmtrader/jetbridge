package launcher

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/concourse/concourse/atc/worker/jetbridge/stepchannel"
)

// The launcher against a TLS server, holding a trust anchor in --ca-file as
// a step pod does. The accepted case is the web's own step channel authority;
// the refused ones present what an authority never issues (another name, an
// expired leaf), so those certificates are made here by hand.

var sessionKey = sync.OnceValues(func() (*rsa.PrivateKey, error) { return rsa.GenerateKey(rand.Reader, 2048) })

// stepChannelAuthority is the web's authority for the loopback address the
// test servers listen on, from one session signing key for the whole run.
func stepChannelAuthority(t *testing.T) *stepchannel.Authority {
	t.Helper()
	key, err := sessionKey()
	if err != nil {
		t.Fatal(err)
	}
	authority, err := stepchannel.NewAuthority(key, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	return authority
}

func writeAnchor(t *testing.T, anchorPEM []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "step-ca.pem")
	if err := os.WriteFile(path, anchorPEM, 0o444); err != nil {
		t.Fatal(err)
	}
	return path
}

// tlsEnvelopeServer serves one envelope over TLS with exactly the given
// configuration, and counts the requests that got as far as its handler. It
// is not an httptest server: that one adds a certificate of its own to a
// configuration with none, and serves it to a client that names an address.
func tlsEnvelopeServer(t *testing.T, config *tls.Config, stdin string) (string, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	listener, err := tls.Listen("tcp", "127.0.0.1:0", config)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_ = json.NewEncoder(w).Encode(envelope{Stdin: base64.StdEncoding.EncodeToString([]byte(stdin))})
		}),
		// The refused handshakes these tests cause are not the test's news.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return "https://" + listener.Addr().String(), &calls
}

// handMadeAuthority is a CA of the test's own, and leaf makes a server
// certificate under it.
type handMadeAuthority struct {
	t           *testing.T
	key         *ecdsa.PrivateKey
	certificate *x509.Certificate
}

func newHandMadeAuthority(t *testing.T) *handMadeAuthority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "a hand-made authority"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &handMadeAuthority{t: t, key: key, certificate: certificate}
}

func (a *handMadeAuthority) anchorPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.certificate.Raw})
}

func (a *handMadeAuthority) leaf(address string, notBefore, notAfter time.Time) *tls.Config {
	a.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		a.t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "a hand-made leaf"},
		NotBefore: notBefore, NotAfter: notAfter, IPAddresses: []net.IP{net.ParseIP(address)},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.certificate, &key.PublicKey, a.key)
	if err != nil {
		a.t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
}

func TestTheEnvelopeIsFetchedFromTheWebsStepChannelUnderItsTrustAnchor(t *testing.T) {
	authority := stepChannelAuthority(t)
	url, calls := tlsEnvelopeServer(t, authority.ServerTLSConfig(), "over the step channel\n")
	code, stdout, stderr, _ := runLauncher(t,
		"--envelope-url", url+"/runtime/v1/step-envelope",
		"--ca-file", writeAnchor(t, authority.AnchorPEM()),
		"--token-file", writeToken(t, "tok"),
		"--", "cat")
	if code != 0 || stdout != "over the step channel\n" || calls.Load() != 1 {
		t.Fatalf("exit %d, stdout %q, %d requests, stderr %q", code, stdout, calls.Load(), stderr)
	}
}

// A certificate the pod's trust anchor does not accept is not waited out.
// The anchor is fixed for the pod's life, so the fetch ends on the first
// attempt, long before its timeout, saying what was refused and
// why that happens; no request is sent, so the token is not either; and the
// record is the one an undelivered envelope leaves, which is what lets the
// web close a start it may have recorded.
func TestACertificateTheTrustAnchorDoesNotAcceptEndsTheFetchAtOnceByName(t *testing.T) {
	authority := stepChannelAuthority(t)
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := stepchannel.NewAuthority(otherKey, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	handMade := newHandMadeAuthority(t)
	now := time.Now()

	for _, tc := range []struct {
		name   string
		server *tls.Config
		anchor []byte
		x509   string
	}{
		{"the session signing key changed after the step was created",
			rotated.ServerTLSConfig(), authority.AnchorPEM(), "certificate signed by unknown authority"},
		{"something else answered, under a certificate for another address",
			handMade.leaf("127.0.0.9", now.Add(-time.Hour), now.Add(time.Hour)), handMade.anchorPEM(), "127.0.0.9, not 127.0.0.1"},
		{"the certificate has expired",
			handMade.leaf("127.0.0.1", now.Add(-48*time.Hour), now.Add(-24*time.Hour)), handMade.anchorPEM(), "certificate has expired or is not yet valid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, calls := tlsEnvelopeServer(t, tc.server, "never served\n")
			started := time.Now()
			code, stdout, stderr, termPath := runLauncher(t,
				"--envelope-url", url+"/runtime/v1/step-envelope",
				"--ca-file", writeAnchor(t, tc.anchor),
				// Far longer than the fetch may take, and short enough that a
				// launcher that did retry would fail this test, not hang it.
				"--envelope-timeout", "20s",
				"--token-file", writeToken(t, "tok"),
				"--", "sh", "-c", "echo ran")
			if elapsed := time.Since(started); elapsed > 5*time.Second {
				t.Errorf("the fetch took %s: a refused certificate was retried", elapsed)
			}
			if code != 125 || stdout != "" {
				t.Fatalf("exit %d, stdout %q (stderr %q)", code, stdout, stderr)
			}
			host := strings.TrimPrefix(url, "https://")
			for _, want := range []string{
				"the web's certificate was not accepted by this pod's step channel trust anchor",
				tc.x509,
				"the session signing key changed after this step was created, or something else answered at " + host,
			} {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr lacks %q:\n%s", want, stderr)
				}
			}
			if strings.Contains(stderr, "gave up after") {
				t.Errorf("the fetch was retried:\n%s", stderr)
			}
			if calls.Load() != 0 {
				t.Errorf("%d requests reached a server whose certificate was refused", calls.Load())
			}
			if msg := readTermination(t, termPath); msg.Exit != 125 || !msg.EnvelopeNeverReceived {
				t.Errorf("the record is %+v, want exit 125 and the envelope never received", msg)
			}
		})
	}

	// With no --ca-file the certificate is held to the system's roots, and
	// the refusal says so: it names no trust anchor the pod was not given.
	t.Run("no trust anchor was given", func(t *testing.T) {
		url, _ := tlsEnvelopeServer(t, authority.ServerTLSConfig(), "never served\n")
		code, _, stderr, termPath := runLauncher(t,
			"--envelope-url", url, "--envelope-timeout", "20s", "--token-file", writeToken(t, "tok"), "--", "true")
		if code != 125 || !strings.Contains(stderr, "was not accepted by this pod's system roots") || strings.Contains(stderr, "trust anchor") {
			t.Fatalf("exit %d, stderr %q", code, stderr)
		}
		if msg := readTermination(t, termPath); !msg.EnvelopeNeverReceived {
			t.Errorf("the record is %+v", msg)
		}
	})
}

// The launcher speaks TLS 1.3 or nothing. A server that offers only 1.2 is a
// failed connection like any other: retried until the fetch gives up, with
// no request sent.
func TestTheEnvelopeFetchSpeaksNoTLSBelow13(t *testing.T) {
	handMade := newHandMadeAuthority(t)
	config := handMade.leaf("127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	config.MaxVersion = tls.VersionTLS12
	url, calls := tlsEnvelopeServer(t, config, "never served\n")
	code, _, stderr, _ := runLauncher(t,
		"--envelope-url", url,
		"--ca-file", writeAnchor(t, handMade.anchorPEM()),
		"--envelope-timeout", "60ms",
		"--token-file", writeToken(t, "tok"),
		"--", "true")
	if code != 125 || calls.Load() != 0 || !strings.Contains(stderr, "gave up after 60ms") {
		t.Fatalf("exit %d, %d requests, stderr %q", code, calls.Load(), stderr)
	}
}

// A redirect is never followed, over TLS or not: the token goes to the URL
// the runtime named and nowhere an answer points.
func TestARedirectIsNeverFollowed(t *testing.T) {
	var followed atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed.Add(1)
		_ = json.NewEncoder(w).Encode(envelope{Stdin: base64.StdEncoding.EncodeToString([]byte("from elsewhere\n"))})
	}))
	t.Cleanup(elsewhere.Close)

	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		var asked atomic.Int32
		redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked.Add(1)
			http.Redirect(w, r, elsewhere.URL, status)
		}))
		code, stdout, stderr, termPath := runLauncher(t,
			"--envelope-url", redirecting.URL, "--token-file", writeToken(t, "tok"), "--", "cat")
		redirecting.Close()
		if code != 125 || stdout != "" || !strings.Contains(stderr, "the step envelope URL redirects, and a redirect is never followed") {
			t.Errorf("%d: exit %d, stdout %q, stderr %q", status, code, stdout, stderr)
		}
		if asked.Load() != 1 {
			t.Errorf("%d: the redirecting server was asked %d times, want once: a redirect is final", status, asked.Load())
		}
		if msg := readTermination(t, termPath); !msg.EnvelopeNeverReceived {
			t.Errorf("%d: the record is %+v", status, msg)
		}
	}
	if followed.Load() != 0 {
		t.Errorf("%d requests followed a redirect", followed.Load())
	}
}

// A trust anchor is for an https URL. Given one with any other, the launcher
// was meant to verify the web and cannot: it asks nothing.
func TestATrustAnchorWithAURLThatIsNotHTTPSIsRefusedBeforeAnyRequest(t *testing.T) {
	authority := stepChannelAuthority(t)
	srv, calls := envelopeServer(t, "tok", "in clear\n")
	code, stdout, stderr, termPath := runLauncher(t,
		"--envelope-url", srv.URL,
		"--ca-file", writeAnchor(t, authority.AnchorPEM()),
		"--token-file", writeToken(t, "tok"),
		"--", "cat")
	if code != 125 || stdout != "" || !strings.Contains(stderr, "--ca-file is for an https --envelope-url") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if calls.Load() != 0 {
		t.Errorf("%d requests were made in clear", calls.Load())
	}
	if msg := readTermination(t, termPath); !msg.EnvelopeNeverReceived {
		t.Errorf("the record is %+v", msg)
	}
}

// Given a trust anchor, the launcher's roots are that anchor and nothing
// else: not the anchor added to the roots of the image the step runs in,
// which the step's author chooses. A certificate from a CA those roots hold
// would then be accepted for the web's name. What a system root pool holds
// differs by platform and is read once per process, so a served certificate
// cannot show this the same way everywhere; the pool the client was given is
// read instead. On Linux the system pool carries no mark of being one, so a
// client that added the anchor to it is caught here only where the image has
// roots on disk; where it has none, that client's roots are the anchor alone.
func TestTheTrustAnchorIsTheOnlyRootOfTheEnvelopeFetch(t *testing.T) {
	anchor := newHandMadeAuthority(t).anchorPEM()
	client, err := newHTTPClient("https://web-step.ci.svc:8444/runtime/v1/step-envelope", writeAnchor(t, anchor))
	if err != nil {
		t.Fatal(err)
	}
	want := x509.NewCertPool()
	if !want.AppendCertsFromPEM(anchor) {
		t.Fatal("the anchor is no certificate")
	}
	roots := client.Transport.(*http.Transport).TLSClientConfig.RootCAs
	if roots == nil {
		t.Fatal("the client has no roots of its own: it would verify the web against the system's")
	}
	if !roots.Equal(want) {
		t.Error("the client's roots are not the trust anchor alone")
	}
}
