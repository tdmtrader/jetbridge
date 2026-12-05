package atccmd

// The step channel's listener: the web's own TLS server for the routes a
// step Job's pod calls on it, under the trust anchor the web derives from its
// session signing key (docs/adr/0019). It exists only under the job step
// runtime. Under exec nothing here listens and nothing here is required.

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"github.com/tedsuo/ifrit"

	"github.com/concourse/concourse/atc/worker/jetbridge"
	"github.com/concourse/concourse/atc/worker/jetbridge/stepchannel"
)

const (
	// stepChannelHeaderTimeout bounds a connection's TLS handshake and the
	// reading of a request's headers.
	stepChannelHeaderTimeout = 10 * time.Second
	// stepChannelRequestBackstop bounds the reading of any request and the
	// writing of any answer, whatever path it names. The step routes hold
	// their own connections to a minute from the moment they start, which
	// replaces this for them; it is what bounds a request to a path the
	// listener does not serve.
	stepChannelRequestBackstop = 90 * time.Second
	// stepChannelIdleTimeout closes a connection its caller keeps open
	// between requests. The launcher and a Run's worker open one per request.
	stepChannelIdleTimeout = 30 * time.Second
	// stepChannelMaxHeaderBytes is ample for a request whose only header of
	// size is a projected ServiceAccount token.
	stepChannelMaxHeaderBytes = 64 << 10
	// stepChannelDrain is how long a stopping web lets requests on the
	// listener finish, as its other servers do.
	stepChannelDrain = time.Minute
)

// servesStepChannel reports whether this web has a step channel at all: it
// runs steps on Kubernetes, as step Jobs.
func (cmd *RunCommand) servesStepChannel() bool {
	return cmd.Kubernetes.Namespace != "" && cmd.Kubernetes.StepRuntime == jetbridge.StepRuntimeJob
}

// stepEnvelopeURL is --kubernetes-step-envelope-url, parsed.
func (cmd *RunCommand) stepEnvelopeURL() (*url.URL, error) {
	parsed, err := url.Parse(cmd.Kubernetes.StepEnvelopeURL)
	if err != nil {
		return nil, fmt.Errorf("--kubernetes-step-envelope-url: %w", err)
	}
	return parsed, nil
}

// validateStepChannel is the step channel's rules on the flags alone, under
// the job step runtime.
//
// The listener's port must be one the web can bind beside its others: every
// other listener this command binds is named here. Step pods are sent to it
// over https and nothing else: the step pod routes are served nowhere but
// the listener, so a plain-HTTP step envelope URL would send every step to a
// port that does not answer it. And the web stamps its trust anchor into
// every step Job, so the key that anchor is derived from must be one every
// replica and every restart of the web shares: a session signing key
// `concourse web` generated for itself is this process's alone, and under it
// each step would accept only the web process that created it.
func (cmd *RunCommand) validateStepChannel() error {
	port := cmd.Kubernetes.StepChannelBindPort
	if port == 0 {
		return errors.New("--kubernetes-step-channel-bind-port must be a port: under --kubernetes-step-runtime=job the web serves step pods there")
	}
	for _, other := range []struct {
		flag string
		port uint16
	}{
		{"--bind-port", cmd.BindPort},
		{"--tls-bind-port", cmd.TLSBindPort},
		{"--debug-bind-port", cmd.DebugBindPort},
		{"--prometheus-bind-port", cmd.prometheusBindPort()},
	} {
		if other.port == port {
			return fmt.Errorf("--kubernetes-step-channel-bind-port and %s are both %d: the step channel has a listener of its own; give one of them another port", other.flag, port)
		}
	}
	envelope, err := cmd.stepEnvelopeURL()
	if err != nil {
		return err
	}
	if envelope.Scheme != "https" {
		return fmt.Errorf("--kubernetes-step-envelope-url is %s: under --kubernetes-step-runtime=job step pods reach the web only over its "+
			"step channel, which is TLS. Name the Service of the step channel's port (--kubernetes-step-channel-bind-port, %d) over https, "+
			"e.g. https://concourse-web-step.cicd.svc:%d%s. The chart renders it; a web that reads this under the chart is ahead of its "+
			"chart, so sync the chart", cmd.Kubernetes.StepEnvelopeURL, port, port, jetbridge.StepEnvelopePath)
	}
	if cmd.SessionSigningKeyGenerated {
		return errors.New("no --session-signing-key was given: the step channel's trust anchor is derived from the session signing key, " +
			"and one generated at startup differs in every web process, so a step would accept only the process that created it. " +
			"Under --kubernetes-step-runtime=job give every web the same key with --session-signing-key")
	}
	return nil
}

// prometheusBindPort is the port of the Prometheus metrics listener, or zero
// when the web has none or its flag names no port number.
func (cmd *RunCommand) prometheusBindPort() uint16 {
	if !cmd.Metrics.Prometheus.IsConfigured() {
		return 0
	}
	port, err := strconv.ParseUint(cmd.Metrics.Prometheus.BindPort, 10, 16)
	if err != nil {
		return 0
	}
	return uint16(port)
}

// stepChannelAuthority is this web's step channel authority, derived once
// from the session signing key for the host of the step envelope URL: the
// name step pods reach the web by, and so the name its certificate carries.
func (cmd *RunCommand) stepChannelAuthority() (*stepchannel.Authority, error) {
	cmd.stepChannelOnce.Do(func() {
		cmd.stepChannel, cmd.stepChannelErr = cmd.deriveStepChannelAuthority()
	})
	return cmd.stepChannel, cmd.stepChannelErr
}

func (cmd *RunCommand) deriveStepChannelAuthority() (*stepchannel.Authority, error) {
	if cmd.Auth.AuthFlags.SigningKey == nil || cmd.Auth.AuthFlags.SigningKey.PrivateKey == nil {
		return nil, errors.New("the step channel's trust anchor is derived from the session signing key, and this web has none (--session-signing-key)")
	}
	envelope, err := cmd.stepEnvelopeURL()
	if err != nil {
		return nil, err
	}
	authority, err := stepchannel.NewAuthority(cmd.Auth.AuthFlags.SigningKey.PrivateKey, envelope.Hostname())
	if err != nil {
		return nil, fmt.Errorf("--kubernetes-step-envelope-url: %w", err)
	}
	return authority, nil
}

// stepChannelTrustAnchor is what the runtime stamps into a step Job for its
// pod to verify the web against: the authority's certificate. A web on exec
// has no step channel and stamps nothing.
func (cmd *RunCommand) stepChannelTrustAnchor() (string, error) {
	if !cmd.servesStepChannel() {
		return "", nil
	}
	authority, err := cmd.stepChannelAuthority()
	if err != nil {
		return "", err
	}
	return string(authority.AnchorPEM()), nil
}

// stepChannelRoutes is everything the step channel's listener serves: the
// routes a step pod calls for itself under the job step runtime, and a 404
// for any other path. Their caller authenticates with its pod-bound step
// token, not a Concourse session: each handler verifies it with the cluster.
// They are served here and nowhere else (notOnTheStepChannel).
func (cmd *RunCommand) stepChannelRoutes() http.Handler {
	routes := http.NewServeMux()
	// A step pod's launcher fetching its step envelope.
	if cmd.stepEnvelopeHTTPHandler != nil {
		routes.Handle(jetbridge.StepEnvelopePath, cmd.stepEnvelopeHTTPHandler)
	}
	// An exact task's command asking for its Run's credential, and
	// acknowledging it.
	if handler := cmd.runCredentialHTTPHandler; handler != nil {
		routes.HandleFunc(jetbridge.RunCredentialPath, handler.ServePoll)
		routes.HandleFunc(jetbridge.RunCredentialReadyPath, handler.ServeReady)
	}
	return routes
}

// stepPodRoutesPrefix is the path every step pod route is under.
const stepPodRoutesPrefix = "/runtime/"

// notOnTheStepChannel is what the web's own ports answer for the step pod
// routes: 404, saying where they are. Without it those paths would fall to
// the web UI, which answers every path it does not know with its page, and
// a caller sent to the wrong port would read a 200 it cannot parse.
func notOnTheStepChannel(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "the step pod routes are served on the web's step channel (--kubernetes-step-channel-bind-port), not on this port", http.StatusNotFound)
}

// stepChannelServer runs the step channel's listener as a member of the web:
// it listens when the web starts, fails the web if it cannot, and drains
// with the web's other servers when the web is told to stop.
func (cmd *RunCommand) stepChannelServer(logger lager.Logger) (ifrit.Runner, error) {
	authority, err := cmd.stepChannelAuthority()
	if err != nil {
		return nil, err
	}
	return &stepChannelServer{
		logger:        logger.Session("step-channel"),
		headerTimeout: stepChannelHeaderTimeout,
		address:       net.JoinHostPort(cmd.BindIP.String(), fmt.Sprint(cmd.Kubernetes.StepChannelBindPort)),
		handler:       cmd.stepChannelRoutes(),
		authority:     authority,
	}, nil
}

type stepChannelServer struct {
	logger    lager.Logger
	address   string
	handler   http.Handler
	authority *stepchannel.Authority
	// headerTimeout is stepChannelHeaderTimeout, but for a test.
	headerTimeout time.Duration
}

func (s *stepChannelServer) Run(signals <-chan os.Signal, ready chan<- struct{}) error {
	listener, err := net.Listen("tcp", s.address)
	if err != nil {
		return fmt.Errorf("the step channel cannot listen on %s (--kubernetes-step-channel-bind-port): %w", s.address, err)
	}
	server := s.httpServer()
	served := make(chan error, 1)
	go func() { served <- server.Serve(tls.NewListener(listener, s.authority.ServerTLSConfig())) }()

	// The line an operator looks for to know that this image serves the step
	// channel, and under which trust anchor: every replica of one deployment
	// logs the same fingerprint.
	s.logger.Info("step-channel-listening", lager.Data{
		"address":       listener.Addr().String(),
		"host":          s.authority.Host(),
		"anchor_sha256": s.authority.AnchorFingerprint(),
	})
	close(ready)

	select {
	case err := <-served:
		return err
	case <-signals:
		ctx, cancel := context.WithTimeout(context.Background(), stepChannelDrain)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			s.logger.Info("step-channel-drain-cut-short", lager.Data{"reason": err.Error()})
			_ = server.Close()
		}
		return nil
	}
}

// httpServer is the listener's server. It is the web's own and not the one
// its other listeners share, so that it can bound what a caller with no
// session, only a network path to the port, may hold open.
func (s *stepChannelServer) httpServer() *http.Server {
	return &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: s.headerTimeout,
		ReadTimeout:       stepChannelRequestBackstop,
		WriteTimeout:      stepChannelRequestBackstop,
		IdleTimeout:       stepChannelIdleTimeout,
		MaxHeaderBytes:    stepChannelMaxHeaderBytes,
		// HTTP/1.1 only: the authority's configuration offers nothing else,
		// and an empty map keeps net/http from adding HTTP/2 to it.
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
		ErrorLog:     log.New(stepChannelErrorLog{s.logger}, "", 0),
	}
}

// stepChannelErrorLog is where net/http's own lines for the listener go: a
// handshake a pod gave up on, because its trust anchor is not this web's, is
// one of them.
type stepChannelErrorLog struct{ logger lager.Logger }

func (l stepChannelErrorLog) Write(line []byte) (int, error) {
	l.logger.Info("step-channel-server", lager.Data{"message": strings.TrimSpace(string(line))})
	return len(line), nil
}
