package session_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/concourse/concourse/agent/session"
)

// The pull over the web's step channel. The worker verifies the web against
// the trust anchor file the runtime names (JETBRIDGE_STEP_CA_FILE). This
// package imports nothing of the web's, so the authority here is made by
// hand in the shape of the web's (atc/worker/jetbridge/stepchannel): an
// Ed25519 CA that signs leaves only and is name-constrained to one address,
// an ECDSA P-256 leaf, TLS 1.3 and HTTP/1.1 alone.

type channelAuthority struct {
	t           *testing.T
	key         ed25519.PrivateKey
	certificate *x509.Certificate
}

func newChannelAuthority(t *testing.T, address string) *channelAuthority {
	t.Helper()
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ip := net.ParseIP(address).To4()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "a step channel authority"},
		NotBefore: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign,
		PermittedDNSDomainsCritical: true,
		PermittedIPRanges:           []*net.IPNet{{IP: ip, Mask: net.CIDRMask(32, 32)}},
		ExcludedDNSDomains:          []string{""},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &channelAuthority{t: t, key: key, certificate: certificate}
}

func (a *channelAuthority) anchorFile() string {
	a.t.Helper()
	path := filepath.Join(a.t.TempDir(), "step-ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.certificate.Raw}), 0o444); err != nil {
		a.t.Fatal(err)
	}
	return path
}

func (a *channelAuthority) leaf(address string, notBefore, notAfter time.Time) tls.Certificate {
	a.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		a.t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "a web"},
		NotBefore: notBefore, NotAfter: notAfter, IPAddresses: []net.IP{net.ParseIP(address)},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.certificate, &key.PublicKey, a.key)
	if err != nil {
		a.t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// channelWeb serves the pull's two routes for Run 7 as the web's step
// channel listener does, presenting leaf, and counts the requests it got.
func channelWeb(t *testing.T, leaf tls.Certificate) (url string, requests *atomic.Int32) {
	t.Helper()
	return channelWebSpeaking(t, leaf, tls.VersionTLS13)
}

func channelWebSpeaking(t *testing.T, leaf tls.Certificate, version uint16) (url string, requests *atomic.Int32) {
	t.Helper()
	requests = &atomic.Int32{}
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion: version, MaxVersion: version, NextProtos: []string{"http/1.1"},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &leaf, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if r.TLS == nil || r.TLS.Version != version {
				t.Errorf("a request arrived outside %s: %+v", tls.VersionName(version), r.TLS)
			}
			if strings.HasSuffix(r.URL.Path, "/ready") {
				io.WriteString(w, "{\"run_id\":7,\"status\":\"ready\"}\n")
				return
			}
			credential(w, 7, []byte("over the step channel"))
		}),
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return "https://" + listener.Addr().String() + "/runtime/v1/run-credential", requests
}

func stepToken(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("step-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAPulledHandoffVerifiesTheWebAgainstTheTrustAnchorFile(t *testing.T) {
	authority := newChannelAuthority(t, "127.0.0.1")
	url, requests := channelWeb(t, authority.leaf("127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	auth, err := session.PullCredentialHandoff(context.Background(), session.PullOptions{
		URL: url, TokenFile: stepToken(t), CAFile: authority.anchorFile(), RunID: 7, Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()
	got, err := io.ReadAll(auth)
	if err != nil || string(got) != "over the step channel" {
		t.Fatalf("read %q, %v", got, err)
	}
	if err := acknowledge(t, auth); err != nil {
		t.Fatalf("the acknowledgement: %v", err)
	}
	if requests.Load() != 2 {
		t.Errorf("the web got %d requests, want the poll and the acknowledgement", requests.Load())
	}
}

// A web the trust anchor does not vouch for is told nothing: no request, and
// so no step token, reaches it. The handoff ends within its timeout, and the
// error names what crypto/x509 refused.
func TestAPulledHandoffTellsNothingToAWebItsTrustAnchorDoesNotAccept(t *testing.T) {
	authority := newChannelAuthority(t, "127.0.0.1")
	other := newChannelAuthority(t, "127.0.0.1")
	elsewhere := newChannelAuthority(t, "127.0.0.9")
	now := time.Now()

	for name, tc := range map[string]struct {
		leaf   tls.Certificate
		anchor string
		x509   string
	}{
		"another authority's certificate": {other.leaf("127.0.0.1", now.Add(-time.Hour), now.Add(time.Hour)), authority.anchorFile(),
			"certificate signed by unknown authority"},
		"a certificate for another address": {elsewhere.leaf("127.0.0.9", now.Add(-time.Hour), now.Add(time.Hour)), elsewhere.anchorFile(),
			"127.0.0.9, not 127.0.0.1"},
		"an address the anchor is not constrained to": {authority.leaf("127.0.0.9", now.Add(-time.Hour), now.Add(time.Hour)), authority.anchorFile(),
			"127.0.0.9, not 127.0.0.1"},
		"an expired certificate": {authority.leaf("127.0.0.1", now.Add(-48*time.Hour), now.Add(-24*time.Hour)), authority.anchorFile(),
			"certificate has expired or is not yet valid"},
	} {
		t.Run(name, func(t *testing.T) {
			url, requests := channelWeb(t, tc.leaf)
			const timeout = 1500 * time.Millisecond
			auth, err := session.PullCredentialHandoff(context.Background(), session.PullOptions{
				URL: url, TokenFile: stepToken(t), CAFile: tc.anchor, RunID: 7, Timeout: timeout,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer auth.Close()
			started := time.Now()
			_, err = io.ReadAll(auth)
			if elapsed := time.Since(started); elapsed > timeout+5*time.Second {
				t.Errorf("the handoff took %s of a %s timeout", elapsed, timeout)
			}
			if !errors.Is(err, session.ErrCredentialHandoffTimeout) || !strings.Contains(err.Error(), "x509: ") || !strings.Contains(err.Error(), tc.x509) {
				t.Errorf("the handoff ended with %v, want its timeout naming x509's %q", err, tc.x509)
			}
			if requests.Load() != 0 {
				t.Errorf("%d requests reached a web the anchor does not accept", requests.Load())
			}
		})
	}
}

// The step channel speaks TLS 1.3 alone, so a web that offers less is not it,
// whatever certificate it holds, and is not sent the step token.
func TestAPulledHandoffTellsNothingToAWebThatOffersLessThanTLS13(t *testing.T) {
	authority := newChannelAuthority(t, "127.0.0.1")
	leaf := authority.leaf("127.0.0.1", time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	url, requests := channelWebSpeaking(t, leaf, tls.VersionTLS12)
	auth, err := session.PullCredentialHandoff(context.Background(), session.PullOptions{
		URL: url, TokenFile: stepToken(t), CAFile: authority.anchorFile(), RunID: 7, Timeout: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()
	if _, err := io.ReadAll(auth); !errors.Is(err, session.ErrCredentialHandoffTimeout) || !strings.Contains(err.Error(), "protocol version") {
		t.Errorf("the handoff ended with %v, want its timeout naming the protocol version", err)
	}
	if requests.Load() != 0 {
		t.Errorf("%d requests reached a web that speaks TLS 1.2", requests.Load())
	}
}
