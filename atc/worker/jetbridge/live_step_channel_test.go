//go:build live
// +build live

package jetbridge_test

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/concourse/concourse/atc/worker/jetbridge"
)

// The deployed web's step channel (docs/adr/0019): under the job step
// runtime it listens on a port of its own, for step pods only, over TLS 1.3,
// under a certificate for the host of its step envelope URL, and serves the
// step pod routes there and nothing else.
//
// This test holds no trust anchor: the anchor is derived from the web's
// session signing key and reaches only the step Jobs the web builds. So it
// does not verify the certificate's chain. It reads what the listener
// presents and what it serves; that a step pod accepts the certificate under
// its stamped anchor is what TestLiveJobRuntimeResourceCommand and the exact
// tests prove against a step channel of their own, and what every step of a
// Run through the deployed web proves once the deployment's step envelope
// URL is https.
func TestLiveDeployedWebServesTheStepChannel(t *testing.T) {
	if runtime, _ := deployed.webFlag("kubernetes-step-runtime"); runtime != jetbridge.StepRuntimeJob {
		t.Skip("the deployed web is not on the job step runtime: it has no step channel")
	}
	if !inCluster() {
		t.Skip("not running in the cluster: the step channel is reachable from step pods only")
	}
	port, err := deployed.webPort("step")
	if err != nil {
		t.Fatal(err)
	}
	rawURL, _ := deployed.webFlag("kubernetes-step-envelope-url")
	envelopeURL, err := url.Parse(rawURL)
	if err != nil || envelopeURL.Hostname() == "" {
		t.Fatalf("the deployed web's --kubernetes-step-envelope-url is %q (%v)", rawURL, err)
	}
	address := net.JoinHostPort(deployed.webPod.Status.PodIP, port)
	dialer := &net.Dialer{Timeout: 10 * time.Second}

	// The chain is not verified here (see above); the name is not either,
	// since the pod is dialled by its address.
	unverified := &tls.Config{InsecureSkipVerify: true}
	conn, err := tls.DialWithDialer(dialer, "tcp", address, unverified)
	if err != nil {
		t.Fatalf("no TLS at %s: %v", address, err)
	}
	state := conn.ConnectionState()
	conn.Close()
	if state.Version != tls.VersionTLS13 {
		t.Errorf("the step channel negotiated %s, want TLS 1.3", tls.VersionName(state.Version))
	}
	if len(state.PeerCertificates) != 1 {
		t.Fatalf("the step channel presented %d certificates, want its leaf alone", len(state.PeerCertificates))
	}
	leaf := state.PeerCertificates[0]
	if leaf.Issuer.CommonName != "JetBridge step channel CA" || leaf.IsCA {
		t.Errorf("the step channel presented a certificate issued by %q (a CA: %t), want a leaf of the step channel authority", leaf.Issuer.CommonName, leaf.IsCA)
	}
	if err := leaf.VerifyHostname(envelopeURL.Hostname()); err != nil || len(leaf.DNSNames)+len(leaf.IPAddresses) != 1 {
		t.Errorf("the step channel's certificate names %v %v, want the step envelope URL's host %s alone (%v)",
			leaf.DNSNames, leaf.IPAddresses, envelopeURL.Hostname(), err)
	}
	if now := time.Now(); now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		t.Errorf("the step channel's certificate is valid %s to %s, not now", leaf.NotBefore, leaf.NotAfter)
	}

	// Nothing older than TLS 1.3 is spoken.
	if old, err := tls.DialWithDialer(dialer, "tcp", address, &tls.Config{InsecureSkipVerify: true, MaxVersion: tls.VersionTLS12}); err == nil {
		old.Close()
		t.Error("the step channel completed a TLS 1.2 handshake")
	}

	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: unverified, DisableKeepAlives: true}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	status := func(method, target string) int {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, method, target, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("%s %s: %v", method, target, err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	// With no step token each step pod route answers its own 401.
	for _, path := range []string{jetbridge.StepEnvelopePath, jetbridge.RunCredentialPath, jetbridge.RunCredentialReadyPath} {
		if code := status(http.MethodPost, "https://"+address+path); code != http.StatusUnauthorized {
			t.Errorf("POST %s on the step channel with no token answered %d, want 401", path, code)
		}
	}
	// The web's API and UI are not on the step channel.
	for _, path := range []string{"/", "/api/v1/info", "/sky/login"} {
		if code := status(http.MethodGet, "https://"+address+path); code != http.StatusNotFound {
			t.Errorf("GET %s on the step channel answered %d, want 404", path, code)
		}
	}
}
