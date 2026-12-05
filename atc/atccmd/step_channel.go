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
// other listener this command binds is named here. And a
// web whose step envelope URL is https stamps its trust anchor into every
// step Job, so the key that anchor is derived from must be one every replica
// and every restart of the web shares: a session signing key `concourse web`
// generated for itself is this process's alone, and under it each step would
// accept only the web process that created it.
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
	if envelope.Scheme == "https" && cmd.SessionSigningKeyGenerated {
		return errors.New("--kubernetes-step-envelope-url is https and no --session-signing-key was given: the step channel's trust anchor is derived " +
			"from the session signing key, and one generated at startup differs in every web process, so a step would accept only the " +
			"process that created it. Give every web the same key with --session-signing-key")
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
// pod to verify the web against: the authority's certificate when the step
// envelope URL is https, and nothing when it is not, since such a pod
// verifies nothing.
func (cmd *RunCommand) stepChannelTrustAnchor() (string, error) {
	if !cmd.servesStepChannel() {
		return "", nil
	}
	envelope, err := cmd.stepEnvelopeURL()
	if err != nil {
		return "", err
	}
	if envelope.Scheme != "https" {
		return "", nil
	}
	authority, err := cmd.stepChannelAuthority()
	if err != nil {
		return "", err
	}
	return string(authority.AnchorPEM()), nil
}

// stepChannelRoutes is everything the step channel's listener serves: the
// step pod routes, and a 404 for any other path.
func (cmd *RunCommand) stepChannelRoutes() http.Handler {
	routes := http.NewServeMux()
	cmd.handleStepPodRoutes(routes)
	return routes
}

// stepChannelServer runs the step channel's listener as a member of the web:
// it listens when the web starts, fails the web if it cannot, and drains
// with the web's other servers when the web is told to stop.
//
// A web whose step envelope URL is plain HTTP sends no step pod to the
// listener, and is not kept from starting by it: where no certificate can be
// made for that URL's host, or the web has no session signing key, it starts
// as it did before there was a step channel, without the listener, and says
// so (stepChannelNotServed).
func (cmd *RunCommand) stepChannelServer(logger lager.Logger) (ifrit.Runner, error) {
	logger = logger.Session("step-channel")
	envelope, err := cmd.stepEnvelopeURL()
	if err != nil {
		return nil, err
	}
	authority, err := cmd.stepChannelAuthority()
	if err != nil {
		if envelope.Scheme != "https" {
			return stepChannelNotServed{logger: logger, reason: err}, nil
		}
		return nil, err
	}
	return &stepChannelServer{
		logger:        logger,
		headerTimeout: stepChannelHeaderTimeout,
		address:       net.JoinHostPort(cmd.BindIP.String(), fmt.Sprint(cmd.Kubernetes.StepChannelBindPort)),
		handler:       cmd.stepChannelRoutes(),
		authority:     authority,
		scheme:        envelope.Scheme,
	}, nil
}

// stepChannelNotServed stands in for the listener in a web that sends no
// step pod to it and cannot make its certificate. It logs why once.
type stepChannelNotServed struct {
	logger lager.Logger
	reason error
}

func (s stepChannelNotServed) Run(signals <-chan os.Signal, ready chan<- struct{}) error {
	s.logger.Error("step-channel-not-listening", s.reason, lager.Data{
		"consequence": "no step pod is sent to the step channel while --kubernetes-step-envelope-url is plain HTTP; it cannot be https until this is put right",
	})
	close(ready)
	<-signals
	return nil
}

type stepChannelServer struct {
	logger    lager.Logger
	address   string
	handler   http.Handler
	authority *stepchannel.Authority
	// scheme is the step envelope URL's: whether step Jobs are sent here.
	scheme string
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
		"address":                  listener.Addr().String(),
		"host":                     s.authority.Host(),
		"anchor_sha256":            s.authority.AnchorFingerprint(),
		"step_envelope_url_scheme": s.scheme,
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
