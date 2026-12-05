package atccmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	"github.com/concourse/flag/v2"
	"github.com/golang-jwt/jwt/v5"
	"github.com/tedsuo/ifrit"

	"github.com/concourse/concourse/atc/runs"
	"github.com/concourse/concourse/atc/worker/jetbridge"
	"github.com/concourse/concourse/atc/worker/jetbridge/stepchannel"
)

const (
	stepHost         = "ci-web-step.cicd.svc"
	httpsEnvelopeURL = "https://" + stepHost + ":8444/runtime/v1/step-envelope"
	httpEnvelopeURL  = "http://ci-web.cicd.svc:8080/runtime/v1/step-envelope"
)

// sessionSigningKey is a session signing key as --session-signing-key reads
// one: the key the step channel authority's own tests pin their anchors to.
func sessionSigningKey(t *testing.T) *flag.PrivateKey {
	t.Helper()
	encoded, err := os.ReadFile("../worker/jetbridge/stepchannel/testdata/session_signing_key.pem")
	if err != nil {
		t.Fatal(err)
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM(encoded)
	if err != nil {
		t.Fatal(err)
	}
	return &flag.PrivateKey{PrivateKey: key}
}

// stepChannelCommand is a web on the job step runtime with the session
// signing key, on the binary's default ports.
func stepChannelCommand(t *testing.T, envelopeURL string) *RunCommand {
	t.Helper()
	cmd := jetbridgeCommand(t)
	cmd.Kubernetes.StepRuntime = jetbridge.StepRuntimeJob
	cmd.Kubernetes.LauncherImage = "registry.example/jetbridge:test"
	cmd.Kubernetes.StepEnvelopeURL = envelopeURL
	cmd.Kubernetes.StepChannelBindPort = 8444
	cmd.BindPort, cmd.DebugBindPort = 8080, 8079
	cmd.Auth.AuthFlags.SigningKey = sessionSigningKey(t)
	return cmd
}

// Under the job step runtime the step channel has a listener of its own, so
// its port must be one, and one no other listener of the web has. With an
// https step envelope URL the web stamps a trust anchor into every step Job,
// which a session signing key generated at startup cannot give: no other
// replica, and no later start of this one, would hold it. A plain-HTTP URL
// stamps nothing and is still accepted.
func TestTheStepChannelsFlagsAreCheckedAtStartupUnderJob(t *testing.T) {
	for name, tc := range map[string]struct {
		configure func(*RunCommand)
		refusal   string
	}{
		"https, a given key": {func(*RunCommand) {}, ""},
		"http, a given key":  {func(cmd *RunCommand) { cmd.Kubernetes.StepEnvelopeURL = httpEnvelopeURL }, ""},
		"http, a generated key": {func(cmd *RunCommand) {
			cmd.Kubernetes.StepEnvelopeURL, cmd.SessionSigningKeyGenerated = httpEnvelopeURL, true
		}, ""},
		"https, a generated key": {func(cmd *RunCommand) { cmd.SessionSigningKeyGenerated = true }, "no --session-signing-key was given"},
		"no port":                {func(cmd *RunCommand) { cmd.Kubernetes.StepChannelBindPort = 0 }, "--kubernetes-step-channel-bind-port must be a port"},
		"the web's port":         {func(cmd *RunCommand) { cmd.Kubernetes.StepChannelBindPort = 8080 }, "--kubernetes-step-channel-bind-port and --bind-port are both 8080"},
		"the web's TLS port":     {func(cmd *RunCommand) { cmd.TLSBindPort = 8444 }, "--kubernetes-step-channel-bind-port and --tls-bind-port are both 8444"},
		"the debug port":         {func(cmd *RunCommand) { cmd.DebugBindPort = 8444 }, "--kubernetes-step-channel-bind-port and --debug-bind-port are both 8444"},
		"the Prometheus port": {func(cmd *RunCommand) {
			cmd.Metrics.Prometheus.BindIP, cmd.Metrics.Prometheus.BindPort = "0.0.0.0", "8444"
		}, "--kubernetes-step-channel-bind-port and --prometheus-bind-port are both 8444"},
		"a Prometheus port with no IP listens nowhere": {func(cmd *RunCommand) { cmd.Metrics.Prometheus.BindPort = "8444" }, ""},
		"another Prometheus port is no bar": {func(cmd *RunCommand) {
			cmd.Metrics.Prometheus.BindIP, cmd.Metrics.Prometheus.BindPort = "0.0.0.0", "9391"
		}, ""},
		"http, a host no certificate can name": {func(cmd *RunCommand) {
			cmd.Kubernetes.StepEnvelopeURL = "http://web_main.cicd.svc:8080/runtime/v1/step-envelope"
		}, ""},
		"no TLS port, no collision":  {func(cmd *RunCommand) { cmd.TLSBindPort = 0 }, ""},
		"another TLS port is no bar": {func(cmd *RunCommand) { cmd.TLSBindPort = 443 }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := stepChannelCommand(t, httpsEnvelopeURL)
			tc.configure(cmd)
			err := cmd.validateK8sRuntime()
			switch {
			case tc.refusal == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.refusal != "" && (err == nil || !strings.Contains(err.Error(), tc.refusal)):
				t.Fatalf("%v, want a refusal saying %q", err, tc.refusal)
			}

			// The exec step runtime has no step channel: none of this is
			// asked of it.
			cmd.Kubernetes.StepRuntime = jetbridge.StepRuntimeExec
			if err := cmd.validateK8sRuntime(); err != nil {
				t.Fatalf("exec: refused for a step channel it does not have: %v", err)
			}
		})
	}
}

// What a step Job carries to verify the web against is the anchor of this
// web's session signing key for the step envelope URL's host, and the same
// from every web that holds the key. A plain-HTTP URL, and the exec step
// runtime, stamp nothing.
func TestTheRuntimeIsHandedTheTrustAnchorOnlyForAnHTTPSStepEnvelopeURL(t *testing.T) {
	want, err := stepchannel.NewAuthority(sessionSigningKey(t).PrivateKey, stepHost)
	if err != nil {
		t.Fatal(err)
	}

	for replica := range 2 {
		config, err := stepChannelCommand(t, httpsEnvelopeURL).assembleJetbridgeConfig()
		if err != nil {
			t.Fatal(err)
		}
		if config.StepChannelCA == "" || config.StepChannelCA != string(want.AnchorPEM()) {
			t.Fatalf("replica %d: the runtime was handed %q, want the anchor of the session signing key for %s", replica, config.StepChannelCA, stepHost)
		}
	}

	plain, err := stepChannelCommand(t, httpEnvelopeURL).assembleJetbridgeConfig()
	if err != nil || plain.StepChannelCA != "" {
		t.Errorf("an http step envelope URL: handed %q (%v), want no anchor", plain.StepChannelCA, err)
	}

	exec := stepChannelCommand(t, httpsEnvelopeURL)
	exec.Kubernetes.StepRuntime = jetbridge.StepRuntimeExec
	config, err := exec.assembleJetbridgeConfig()
	if err != nil || config.StepChannelCA != "" {
		t.Errorf("the exec step runtime: handed %q (%v), want no anchor", config.StepChannelCA, err)
	}

	// A web with no session signing key at all cannot be on https: it says
	// so instead of stamping nothing.
	keyless := stepChannelCommand(t, httpsEnvelopeURL)
	keyless.Auth.AuthFlags.SigningKey = nil
	if _, err := keyless.assembleJetbridgeConfig(); err == nil || !strings.Contains(err.Error(), "--session-signing-key") {
		t.Errorf("no session signing key: %v, want a refusal naming the flag", err)
	}
	// And a host no certificate can name is refused by the flag's name.
	unnameable := stepChannelCommand(t, "https://*.cicd.svc:8444/runtime/v1/step-envelope")
	if _, err := unnameable.assembleJetbridgeConfig(); err == nil || !strings.Contains(err.Error(), "--kubernetes-step-envelope-url") {
		t.Errorf("a host no certificate can name: %v, want a refusal naming the flag", err)
	}
}

// A web whose step envelope URL is plain HTTP sends no step pod to the
// listener, so nothing about the listener keeps it from starting: with a host
// no certificate can name, or no session signing key at all, it starts as it
// did before there was a step channel. It does not listen, and says why.
func TestAWebOnAPlainHTTPStepEnvelopeURLStartsWithoutAListenerItCannotCertify(t *testing.T) {
	unnameable := stepChannelCommand(t, "http://web_main.cicd.svc:8080/runtime/v1/step-envelope")
	keyless := stepChannelCommand(t, httpEnvelopeURL)
	keyless.Auth.AuthFlags.SigningKey = nil
	for name, cmd := range map[string]*RunCommand{"a host no certificate can name": unnameable, "no session signing key": keyless} {
		t.Run(name, func(t *testing.T) {
			if err := cmd.validateK8sRuntime(); err != nil {
				t.Fatalf("refused at startup: %v", err)
			}
			if config, err := cmd.assembleJetbridgeConfig(); err != nil || config.StepChannelCA != "" {
				t.Fatalf("the runtime was handed %q (%v), want no anchor and no error", config.StepChannelCA, err)
			}
			cmd.BindIP = flag.IP{IP: net.IPv4(127, 0, 0, 1)}
			cmd.Kubernetes.StepChannelBindPort = freePort(t)
			logger := lagertest.NewTestLogger("web")
			runner, err := cmd.stepChannelServer(logger)
			if err != nil {
				t.Fatalf("the web would not start: %v", err)
			}
			process := ifrit.Background(runner)
			select {
			case <-process.Ready():
			case err := <-process.Wait():
				t.Fatalf("the member ended: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("the member never became ready, and the web would not either")
			}
			if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", cmd.Kubernetes.StepChannelBindPort), time.Second); err == nil {
				conn.Close()
				t.Error("something listens on the step channel's port")
			}
			if logged := string(logger.Buffer().Contents()); !strings.Contains(logged, "step-channel-not-listening") || strings.Contains(logged, "step-channel-listening") {
				t.Errorf("the web did not say that it is not listening, and why: %s", logged)
			}
			process.Signal(os.Interrupt)
			select {
			case err := <-process.Wait():
				if err != nil {
					t.Errorf("stopped with %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the member did not stop when the web was told to")
			}
		})
	}
}

// listeningStepChannel starts cmd's step channel listener on a loopback port
// and returns its address, the process, and the log it wrote.
func listeningStepChannel(t *testing.T, cmd *RunCommand) (string, ifrit.Process, *lagertest.TestLogger) {
	t.Helper()
	return listeningStepChannelWith(t, cmd, func(*stepChannelServer) {})
}

func listeningStepChannelWith(t *testing.T, cmd *RunCommand, configure func(*stepChannelServer)) (string, ifrit.Process, *lagertest.TestLogger) {
	t.Helper()
	cmd.BindIP = flag.IP{IP: net.IPv4(127, 0, 0, 1)}
	cmd.Kubernetes.StepChannelBindPort = freePort(t)
	logger := lagertest.NewTestLogger("web")
	runner, err := cmd.stepChannelServer(logger)
	if err != nil {
		t.Fatal(err)
	}
	configure(runner.(*stepChannelServer))
	process := ifrit.Background(runner)
	select {
	case <-process.Ready():
	case err := <-process.Wait():
		t.Fatalf("the step channel did not listen: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the step channel did not listen")
	}
	t.Cleanup(func() {
		process.Signal(os.Kill)
		<-process.Wait()
	})
	return fmt.Sprintf("127.0.0.1:%d", cmd.Kubernetes.StepChannelBindPort), process, logger
}

func generatedKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func freePort(t *testing.T) uint16 {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return uint16(listener.Addr().(*net.TCPAddr).Port)
}

// stepPod is an HTTP client as a step pod is one: it trusts only the anchor
// it was stamped with, asks for the step channel's host by name, and reaches
// it at address.
func stepPod(t *testing.T, anchorPEM []byte, address string, configure func(*tls.Config)) *http.Client {
	t.Helper()
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(anchorPEM) {
		t.Fatal("the anchor is no certificate")
	}
	config := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}
	if configure != nil {
		configure(config)
	}
	transport := &http.Transport{
		TLSClientConfig:   config,
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 10 * time.Second}
}

// Under the job step runtime the step pod routes are served in two places
// while step Jobs may still hold a plain-HTTP step envelope URL: by the
// web's own handler, as before, and by the step channel's listener, over TLS
// 1.3, under a certificate the pod's stamped anchor accepts for the step
// envelope URL's host. The listener serves nothing else, and tells the
// operator where it listens and under which anchor.
func TestTheStepPodRoutesAreServedByTheStepChannelListenerAndByTheWebsHandler(t *testing.T) {
	cmd := stepChannelCommand(t, httpsEnvelopeURL)
	cmd.runAdmitter = runs.NewAdmitter(nil, nil, nil, nil, nil)
	credentials, err := cmd.runCredentialHandler(lagertest.NewTestLogger("routes"))
	if err != nil || credentials == nil {
		t.Fatalf("the job step runtime built no handler (%v)", err)
	}
	cmd.runCredentialHTTPHandler = credentials
	// In the envelope route's place, a handler that reports how the request
	// reached it and whether its connection takes the deadlines the real
	// routes bound themselves by.
	cmd.stepEnvelopeHTTPHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		controller := http.NewResponseController(w)
		deadline := time.Now().Add(time.Minute)
		if err := controller.SetReadDeadline(deadline); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := controller.SetWriteDeadline(deadline); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		version := "plain"
		if r.TLS != nil {
			version = tls.VersionName(r.TLS.Version) + " " + r.Proto
		}
		fmt.Fprint(w, version)
	})

	anchor, err := cmd.stepChannelTrustAnchor()
	if err != nil {
		t.Fatal(err)
	}
	address, _, logger := listeningStepChannel(t, cmd)
	pod := stepPod(t, []byte(anchor), address, nil)
	stepChannel := "https://" + net.JoinHostPort(stepHost, "8444")

	elsewhere := http.NotFoundHandler()
	plain := httptest.NewServer(cmd.constructHTTPHandler(lagertest.NewTestLogger("routes"), elsewhere, elsewhere, elsewhere, elsewhere, nil))
	defer plain.Close()

	post := func(client *http.Client, url string) (int, string) {
		t.Helper()
		response, err := client.Post(url, "application/json", strings.NewReader(`{"run_id":7}`))
		if err != nil {
			t.Fatalf("POST %s: %v", url, err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(body)
	}

	for name, served := range map[string]struct {
		client   *http.Client
		base     string
		envelope string
	}{
		"the step channel listener": {pod, stepChannel, "TLS 1.3 HTTP/1.1"},
		"the web's own handler":     {http.DefaultClient, plain.URL, "plain"},
	} {
		if code, body := post(served.client, served.base+jetbridge.StepEnvelopePath); code != http.StatusOK || body != served.envelope {
			t.Errorf("%s: the envelope route answered %d %q, want 200 %q", name, code, body, served.envelope)
		}
		// With no token the credential routes answer their own 401, which
		// comes after they bounded their connection.
		for _, path := range []string{jetbridge.RunCredentialPath, jetbridge.RunCredentialReadyPath} {
			if code, _ := post(served.client, served.base+path); code != http.StatusUnauthorized {
				t.Errorf("%s: POST %s answered %d, want the route's own 401", name, path, code)
			}
		}
	}

	// The listener is for step pods only: the web's API, its UI and its
	// login are not there.
	for _, path := range []string{"/", "/api/v1/info", "/sky/login", "/runtime/v1/step-envelope/", "/runtime/v1"} {
		if code, _ := post(pod, stepChannel+path); code != http.StatusNotFound {
			t.Errorf("the step channel listener answered %d for %s, want 404", code, path)
		}
	}

	lines := logger.LogMessages()
	if len(lines) == 0 || lines[0] != "web.step-channel.step-channel-listening" {
		t.Fatalf("the listener logged %v, want step-channel-listening first", lines)
	}
	data := logger.Logs()[0].Data
	authority, err := cmd.stepChannelAuthority()
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(anchor))
	if data["address"] != address || data["host"] != stepHost || data["step_envelope_url_scheme"] != "https" ||
		data["anchor_sha256"] != authority.AnchorFingerprint() || len(authority.AnchorFingerprint()) != 64 || block == nil {
		t.Errorf("step-channel-listening says %v, want the address %s, the host %s, the scheme and the anchor's SHA-256", data, address, stepHost)
	}
}

// What the listener will not do: speak plain HTTP, speak a TLS older than
// 1.3, speak HTTP/2, or satisfy a pod whose anchor is another key's or who
// asked for another name.
func TestTheStepChannelListenerServesOnlyTLS13UnderItsOwnAnchorAndHost(t *testing.T) {
	cmd := stepChannelCommand(t, httpsEnvelopeURL)
	cmd.stepEnvelopeHTTPHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, r.Proto) })
	anchor, err := cmd.stepChannelTrustAnchor()
	if err != nil {
		t.Fatal(err)
	}
	address, _, _ := listeningStepChannel(t, cmd)
	envelope := "https://" + net.JoinHostPort(stepHost, "8444") + jetbridge.StepEnvelopePath

	response, err := stepPod(t, []byte(anchor), address, func(c *tls.Config) { c.NextProtos = []string{"h2", "http/1.1"} }).Get(envelope)
	if err != nil {
		t.Fatalf("a pod that also offers HTTP/2: %v", err)
	}
	proto, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if string(proto) != "HTTP/1.1" || response.TLS.NegotiatedProtocol != "http/1.1" {
		t.Errorf("a pod that also offers HTTP/2 was served %s over %q, want HTTP/1.1", proto, response.TLS.NegotiatedProtocol)
	}

	if response, err := http.Get("http://" + address + jetbridge.StepEnvelopePath); err == nil {
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode == http.StatusOK || !strings.Contains(string(body), "HTTP request to an HTTPS server") {
			t.Errorf("plain HTTP to the listener was answered %d %q", response.StatusCode, body)
		}
	}

	otherKey, err := stepchannel.NewAuthority(generatedKey(t), stepHost)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		anchor    []byte
		configure func(*tls.Config)
		url       string
		refusal   string
	}{
		"TLS 1.2 at most":      {[]byte(anchor), func(c *tls.Config) { c.MinVersion, c.MaxVersion = tls.VersionTLS12, tls.VersionTLS12 }, envelope, "protocol version"},
		"another key's anchor": {otherKey.AnchorPEM(), nil, envelope, "certificate signed by unknown authority"},
		"another name":         {[]byte(anchor), nil, "https://ci-web.cicd.svc:8444" + jetbridge.StepEnvelopePath, "not ci-web.cicd.svc"},
	} {
		response, err := stepPod(t, tc.anchor, address, tc.configure).Get(tc.url)
		if err == nil {
			response.Body.Close()
			t.Errorf("%s: served %d", name, response.StatusCode)
			continue
		}
		if !strings.Contains(err.Error(), tc.refusal) {
			t.Errorf("%s: %v, want a failure saying %q", name, err, tc.refusal)
		}
	}
}

// The listener's server is the web's own, so that it bounds what a caller
// with only a network path to the port can hold open: the handshake and the
// headers, any whole request, an idle connection, and the size of a header.
func TestTheStepChannelListenerBoundsEveryConnection(t *testing.T) {
	cmd := stepChannelCommand(t, httpsEnvelopeURL)
	cmd.BindIP = flag.IP{IP: net.IPv4(127, 0, 0, 1)}
	runner, err := cmd.stepChannelServer(lagertest.NewTestLogger("web"))
	if err != nil {
		t.Fatal(err)
	}
	server := runner.(*stepChannelServer).httpServer()
	for name, bound := range map[string]time.Duration{
		"ReadHeaderTimeout": server.ReadHeaderTimeout,
		"ReadTimeout":       server.ReadTimeout,
		"WriteTimeout":      server.WriteTimeout,
		"IdleTimeout":       server.IdleTimeout,
	} {
		if bound <= 0 || bound > 2*time.Minute {
			t.Errorf("%s is %s, want a bound of at most two minutes", name, bound)
		}
	}
	if server.ReadHeaderTimeout > 15*time.Second {
		t.Errorf("a handshake and a request's headers may take %s", server.ReadHeaderTimeout)
	}
	if server.MaxHeaderBytes <= 0 || server.MaxHeaderBytes > 1<<20 {
		t.Errorf("a request's headers may be %d bytes", server.MaxHeaderBytes)
	}
	if server.TLSNextProto == nil || len(server.TLSNextProto) != 0 {
		t.Error("the server would add HTTP/2 to the listener")
	}

	// A connection that sends nothing is closed by the server, not held: a
	// short bound in the real one's place shows the bound is applied.
	cmd.stepEnvelopeHTTPHandler = http.NotFoundHandler()
	address, _, _ := listeningStepChannelWith(t, cmd, func(s *stepChannelServer) { s.headerTimeout = 200 * time.Millisecond })
	silent, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	silent.SetReadDeadline(time.Now().Add(5 * time.Second))
	began := time.Now()
	if _, err := silent.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
		t.Errorf("a silent connection was still open after %s (%v)", time.Since(began), err)
	}
}

// A port another process holds fails the web's start, by the flag's name.
// Told to stop, the listener lets a request in flight finish and then
// accepts nothing.
func TestTheStepChannelListenerFailsOnAHeldPortAndDrainsWhenStopped(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	taken := stepChannelCommand(t, httpsEnvelopeURL)
	taken.BindIP = flag.IP{IP: net.IPv4(127, 0, 0, 1)}
	taken.Kubernetes.StepChannelBindPort = uint16(held.Addr().(*net.TCPAddr).Port)
	runner, err := taken.stepChannelServer(lagertest.NewTestLogger("web"))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ifrit.Background(runner).Wait():
		if err == nil || !strings.Contains(err.Error(), "--kubernetes-step-channel-bind-port") || !strings.Contains(err.Error(), held.Addr().String()) {
			t.Errorf("a held port: %v, want a failure naming the flag and the address", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a held port did not fail the listener")
	}

	cmd := stepChannelCommand(t, httpsEnvelopeURL)
	entered, release := make(chan struct{}), make(chan struct{})
	cmd.stepEnvelopeHTTPHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		fmt.Fprint(w, "finished")
	})
	anchor, err := cmd.stepChannelTrustAnchor()
	if err != nil {
		t.Fatal(err)
	}
	address, process, _ := listeningStepChannel(t, cmd)
	envelope := "https://" + net.JoinHostPort(stepHost, "8444") + jetbridge.StepEnvelopePath

	// Made here and not in the goroutine: a client that cannot be made
	// fails the test where it can.
	pod := stepPod(t, []byte(anchor), address, nil)
	answered := make(chan string, 1)
	go func() {
		response, err := pod.Get(envelope)
		if err != nil {
			answered <- err.Error()
			return
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		answered <- string(body)
	}()
	select {
	case <-entered:
	case got := <-answered:
		t.Fatalf("the request never reached its handler: %s", got)
	case <-time.After(10 * time.Second):
		t.Fatal("the request never reached its handler")
	}
	process.Signal(os.Interrupt)
	select {
	case err := <-process.Wait():
		t.Fatalf("the listener exited with a request in flight (%v)", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if got := <-answered; got != "finished" {
		t.Errorf("the request in flight was answered %q", got)
	}
	select {
	case err := <-process.Wait():
		if err != nil {
			t.Errorf("the stopped listener exited with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stopped listener did not exit")
	}
	if conn, err := net.DialTimeout("tcp", address, time.Second); err == nil {
		conn.Close()
		t.Error("the stopped listener still accepts connections")
	}
}

// The exec step runtime, and a web with no Kubernetes runtime, have no step
// channel: no member of the web listens for one, and they need no session
// signing key for it.
func TestOnlyTheJobStepRuntimeHasAStepChannel(t *testing.T) {
	job := stepChannelCommand(t, httpEnvelopeURL)
	if !job.servesStepChannel() {
		t.Error("a web on the job step runtime with an http step envelope URL has no step channel listener")
	}
	exec := stepChannelCommand(t, httpsEnvelopeURL)
	exec.Kubernetes.StepRuntime = jetbridge.StepRuntimeExec
	none := stepChannelCommand(t, httpsEnvelopeURL)
	none.Kubernetes.Namespace = ""
	for name, cmd := range map[string]*RunCommand{"exec": exec, "no Kubernetes runtime": none} {
		if cmd.servesStepChannel() {
			t.Errorf("%s: the web would listen for a step channel", name)
		}
	}

	// The member list is where the listener is started: it is added there
	// under exactly this condition.
	source, err := os.ReadFile("wiring_api.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(source, []byte("if cmd.servesStepChannel() {\n\t\tstepChannel, err := cmd.stepChannelServer(logger)")) {
		t.Error("constructAPIMembers no longer starts the step channel listener under servesStepChannel()")
	}
}
