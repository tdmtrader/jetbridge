package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/concourse/concourse/artifactcap"
	"github.com/concourse/concourse/artifactwire"
	"github.com/concourse/concourse/cmd/artifact-daemon/outputplane"
	"github.com/concourse/concourse/hangar"

	"code.cloudfoundry.org/lager/v3"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Config is every flag the artifact daemon takes. BindFlags fills it from a
// command line, Validate settles what has to be decided before anything with a
// side effect, and run starts the daemon from it.
type Config struct {
	Port                     int
	ListenAddress            string
	MetricsPort              int
	StoragePath              string
	TTL                      time.Duration
	ShutdownTimeout          time.Duration
	ResolveCapabilityKeyFile string
	NodeName                 string
	PeerDiscovery            bool
	Namespace                string
	Kubeconfig               string
	ServiceName              string
	LabelKey                 string
	TLSCert                  string
	TLSKey                   string
	TLSCACert                string
	MirrorReplicas           int
	MirrorConcurrency        int
	MirrorTimeout            time.Duration
	GCEPreemptionNotice      string

	// The output plane: exact execution control, and with --output-bucket the
	// durable-capture extension -- the one tree path, an input publication in
	// and a managed read out. Mounted on this daemon's listener when
	// --execution-control is given; its warrants are verified against the
	// Hangar key, and its control and steps directories are this daemon's
	// storage root and its steps/ beneath it.
	ExecutionControl bool
	HangarKeyFile    string

	// Plane is the output plane's own configuration, bound by its package.
	Plane outputplane.Config
}

// BindFlags registers every flag the daemon takes on flags, writing into
// config. The output plane binds its own.
func BindFlags(flags *flag.FlagSet, config *Config) {
	flags.IntVar(&config.Port, "port", 7780, "HTTP server port")
	flags.StringVar(&config.ListenAddress, "listen-address", "", "Address to bind the HTTP server to. Empty means every address, which is what the daemon does in a pod: one network namespace, one address, one daemon. Set it to hold a single address instead — for running two daemons on one host, where the kernel will only let two listeners share a port if each holds a different, specific address.")
	flags.IntVar(&config.MetricsPort, "metrics-port", 0, "Port for a plain-HTTP listener that serves /metrics and nothing else, for a Prometheus scraper that cannot complete the mTLS port's handshake. 0 opens no listener. Bound on --listen-address, like --port.")
	flags.StringVar(&config.StoragePath, "storage-path", "/var/concourse/artifacts", "Path to artifact storage directory")
	flags.DurationVar(&config.TTL, "ttl", 2*time.Hour, "TTL for artifact cleanup sweep")
	flags.DurationVar(&config.ShutdownTimeout, "shutdown-timeout", 25*time.Second, "How long SIGTERM may take: in-flight requests (an output-plane publish among them) drain first, then mirror jobs, within this. Keep it under the pod's terminationGracePeriodSeconds.")
	flags.StringVar(&config.ResolveCapabilityKeyFile, "resolve-capability-key", "", "Path to the raw 32-byte key that authorizes resolve operations. Required: every resolve carries a capability signed with it.")
	flags.StringVar(&config.NodeName, "node-name", "", "Kubernetes node name (for node labeling)")
	flags.BoolVar(&config.PeerDiscovery, "peer-discovery", false, "Enable EndpointSlice peer discovery without node labeling; this also enables outbound mirroring (--mirror-replicas, default 2); --node-name continues to enable both")
	flags.StringVar(&config.Namespace, "namespace", "default", "Kubernetes namespace")
	flags.StringVar(&config.Kubeconfig, "kubeconfig", "", "Path to a kubeconfig file. When empty the in-cluster config is used, which is what the daemon does in a pod. Set this to run the daemon against a cluster from outside one — for debugging against a live cluster, and for tests that need two daemons able to discover each other.")
	flags.StringVar(&config.ServiceName, "service-name", "artifact-daemon", "Headless service name for EndpointSlice peer discovery")
	flags.StringVar(&config.LabelKey, "label-key", "concourse.dev/artifact-cache", "Node label key to set on startup")
	flags.StringVar(&config.TLSCert, "tls-cert", "", "Path to TLS server certificate (enables HTTPS with mTLS)")
	flags.StringVar(&config.TLSKey, "tls-key", "", "Path to TLS server private key")
	flags.StringVar(&config.TLSCACert, "tls-ca-cert", "", "Path to CA certificate for verifying client certificates")
	flags.IntVar(&config.MirrorReplicas, "mirror-replicas", 2, "Replication factor for outbound mirror: 0=disabled, N=local + (N-1) peers, -1=all peers")
	flags.IntVar(&config.MirrorConcurrency, "mirror-concurrency", 4, "Max concurrent in-flight mirror jobs")
	flags.DurationVar(&config.MirrorTimeout, "mirror-timeout", 5*time.Minute, "Per-peer per-job mirror PUT timeout")
	flags.StringVar(&config.GCEPreemptionNotice, "gce-preemption-notice", "auto", "Whether to watch the Compute Engine metadata server for notice that this machine is being preempted or terminated for host maintenance: auto watches where a metadata server answers as Google's and serves instance/preempted, and nothing where none does; off never asks. While a notice holds the daemon keeps its node's ready label off and the notice written on its Node, and when it begins it mirrors what is unmirrored; the node is put back when the notice is taken back. A termination taint on the daemon's own Node, and a stop while the Node says it is shutting down, are notice whatever this is set to. Needs --node-name.")
	flags.BoolVar(&config.ExecutionControl, "execution-control", false, "Mount the output plane on this daemon's listener: exact execution control, and with --output-bucket the capture extension. Requires --hangar-key.")
	flags.StringVar(&config.HangarKeyFile, "hangar-key", "", "Path to the raw 32-byte Hangar key. It signs every warrant the web presents: read, execution control and output capture. Required with, and only with, --execution-control.")
	outputplane.BindFlags(flags, &config.Plane)
}

// validated is what Validate decides: whether the listener speaks mTLS, and
// the two keys, read and checked.
type validated struct {
	tls                  bool
	resolveCapabilityKey []byte
	hangarKey            []byte
}

// startupRefusal is a configuration Validate refuses, with the action it is
// logged under.
type startupRefusal struct {
	action string
	err    error
}

func (refusal *startupRefusal) Error() string { return refusal.err.Error() }

func (refusal *startupRefusal) Unwrap() error { return refusal.err }

// Validate is everything decided before anything with a side effect — the
// node labels run makes first — so a refused configuration has nothing to
// clean up. A refusal is always a *startupRefusal.
func (config Config) Validate() (validated, error) {
	tlsEnabled, err := daemonTLSMode(config.TLSCert, config.TLSKey, config.TLSCACert)
	if err != nil {
		return validated{}, &startupRefusal{action: "tls-config-invalid", err: err}
	}

	// Loaded before the node is labelled for the same reason. Build pods are
	// scheduled only onto nodes carrying the readiness label, so a daemon that
	// labelled first and then died on an unreadable key kept attracting pods
	// through every restart of its crash loop — and exited without removing
	// the label, since this exit ran no cleanup.
	resolveCapabilityKey, err := loadResolveCapabilityKey(config.ResolveCapabilityKeyFile)
	if err != nil {
		return validated{}, &startupRefusal{action: "failed-to-load-resolve-capability-key", err: err}
	}
	// The Hangar key, for the same reason and at the same moment. One key
	// signs every warrant the web presents, and the output plane verifies
	// every one of them against these bytes.
	hangarKey, err := loadHangarKey(config.HangarKeyFile, config.ExecutionControl)
	if err != nil {
		return validated{}, &startupRefusal{action: "failed-to-load-hangar-key", err: err}
	}

	return validated{tls: tlsEnabled, resolveCapabilityKey: resolveCapabilityKey, hangarKey: hangarKey}, nil
}

func main() {
	var config Config
	BindFlags(flag.CommandLine, &config)
	flag.Parse()

	logger := lager.NewLogger("artifact-daemon")
	logger.RegisterSink(lager.NewWriterSink(os.Stdout, lager.INFO))

	os.Exit(run(logger, config))
}

// run starts the daemon and serves until a signal or a server failure, then
// takes it down. It returns the process's exit code.
func run(logger lager.Logger, config Config) int {
	settled, err := config.Validate()
	if err != nil {
		refusal := err.(*startupRefusal)
		logger.Error(refusal.action, refusal.err)
		return 1
	}
	tlsEnabled := settled.tls
	resolveCapabilityKey := settled.resolveCapabilityKey
	config.Plane.Key = settled.hangarKey

	// How the daemon reaches the cluster is an INPUT, resolved once here and
	// handed to everything that needs it: the node labelers and, below, peer
	// discovery. Two adapters sit on this one seam — the in-cluster config in a
	// pod, an explicit --kubeconfig from outside one — and the modules that
	// consume the client (NodeLabeler, PeerResolver) never learn which. A
	// daemon with neither --node-name nor --peer-discovery labels nothing and
	// has no peers, so it builds no client at all. --peer-discovery asks for
	// the client and the peers without the labeling: the brine live tier runs
	// the daemon with namespace-local read access only, which cannot patch a
	// node.
	var labeler *NodeLabeler
	var k8sClient kubernetes.Interface
	if daemonClientNeeded(config.NodeName, config.PeerDiscovery) {
		var err error
		k8sClient, err = buildK8sClient(config.Kubeconfig)
		if err != nil {
			logger.Error("failed-to-create-k8s-client", err)
			return 1
		}
	}
	// The collectors are made here, before the server that serves them: the
	// notice handling below starts first and counts on the same page.
	daemonMetrics := newMetrics()
	var notice *PreemptionNotice
	if config.NodeName != "" {
		labeler = NewNodeLabeler(logger, k8sClient, config.NodeName, config.LabelKey)

		// The node is labelled here unless something says it is being taken
		// (preemption_notice.go): then it is held back until that is over.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		var err error
		notice, err = StartPreemptionNotice(ctx, PreemptionNoticeConfig{
			Logger: logger, Client: k8sClient, Node: config.NodeName, Labeler: labeler, GCEMode: config.GCEPreemptionNotice,
			Metrics: daemonMetrics,
		})
		cancel()
		if err != nil {
			logger.Error("failed-to-label-node", err)
			return 1
		}
		logger.Info("node-labeling-decided", lager.Data{"node": config.NodeName, "label": config.LabelKey, "held-back": notice.handler.Noticed()})
	} else {
		logger.Info("skipping-node-labeling", lager.Data{"reason": "no --node-name provided"})
	}

	// The daemon now creates its own storage directory. New production
	// behaviour, and deliberate: the storage root is acquired at construction,
	// and a missing hostPath would otherwise turn a first boot into a startup
	// failure. The chart's hostPath uses DirectoryOrCreate, so the kubelet
	// normally makes it — this covers the cases where it has not.
	if err := os.MkdirAll(config.StoragePath, 0755); err != nil {
		logger.Error("failed-to-create-storage-path", err, lager.Data{"path": config.StoragePath})
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = cleanupDaemonServices(cleanupCtx, labeler, nil, func() error { return nil })
		cleanupCancel()
		return 1
	}

	server, err := NewServer(logger, config.StoragePath, config.NodeName, resolveCapabilityKey)
	if err != nil {
		logger.Error("failed-to-open-storage-root", err, lager.Data{"path": config.StoragePath})
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = cleanupDaemonServices(cleanupCtx, labeler, nil, func() error { return nil })
		cleanupCancel()
		return 1
	}
	server.UseMetrics(daemonMetrics)
	closePlane := func() error { return nil }

	// Set up alias persistence so volume-handle mappings survive restarts.
	aliasStore := NewAliasStore(logger, config.StoragePath, server.Root())
	server.Registry().SetAliasStore(aliasStore)

	// Scan hostPath at startup to populate registry with existing artifacts.
	if err := server.Registry().ScanHostPath(config.StoragePath); err != nil {
		logger.Error("failed-to-scan-hostpath", err)
		// Non-fatal — daemon can still serve explicitly registered artifacts.
	}

	// Load persisted aliases (after scan so stale validation can check paths).
	if err := server.Registry().LoadAliases(); err != nil {
		logger.Error("failed-to-load-aliases", err)
		// Non-fatal — aliases will be re-registered by ATC on next build.
	}

	// TTL sweeper (with registry ref for alias cleanup). Started below.
	sweepDone := make(chan struct{})

	var tlsCfg *tls.Config
	if tlsEnabled {
		var err error
		tlsCfg, err = BuildTLSConfig(config.TLSCert, config.TLSKey, config.TLSCACert)
		if err != nil {
			logger.Error("failed-to-build-tls-config", err)
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = cleanupDaemonServices(cleanupCtx, labeler, nil, closePlane)
			cleanupCancel()
			return 1
		}
	}

	var plane *outputplane.Plane
	if config.ExecutionControl {
		config.Plane.NodeName = config.NodeName
		config.Plane.ControlDir = config.StoragePath
		config.Plane.StepsDir = outputStepsDir(config.StoragePath)
		if err := validateOutputScratch(config.Plane.ScratchDir, config.StoragePath); err != nil {
			logger.Error("output-scratch-invalid", err)
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = cleanupDaemonServices(cleanupCtx, labeler, nil, closePlane)
			cleanupCancel()
			return 1
		}
		if err := os.MkdirAll(config.Plane.StepsDir, 0755); err != nil {
			logger.Error("failed-to-create-steps-path", err, lager.Data{"path": config.Plane.StepsDir})
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = cleanupDaemonServices(cleanupCtx, labeler, nil, closePlane)
			cleanupCancel()
			return 1
		}
		var nodes kubernetes.Interface
		if config.NodeName != "" {
			nodes = k8sClient
		}
		var servingCertificate []byte
		if tlsCfg != nil && len(tlsCfg.Certificates) > 0 && len(tlsCfg.Certificates[0].Certificate) > 0 {
			servingCertificate = tlsCfg.Certificates[0].Certificate[0]
		}
		plane, err = outputplane.Open(context.Background(), config.Plane, nodes, servingCertificate, os.Stdout)
		if err != nil {
			logger.Error("output-plane-config-invalid", err)
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = cleanupDaemonServices(cleanupCtx, labeler, nil, closePlane)
			cleanupCancel()
			return 1
		}
		server.SetOutputPlane(plane.Handler())
		closePlane = plane.Close
	}

	sweeper := NewSweeper(logger, config.StoragePath, config.TTL, 5*time.Minute, server.Registry())
	sweeper.SetGuard(server.Guard())
	sweeper.SetSourceLedger(server.SourceLedger())
	// The sweep spares the directory of a step whose pod is still on this
	// node, running or finished. It needs the client and the step pod namespace; a daemon with
	// neither has no pod view, and a step that outlives --ttl is not protected.
	// A view that is configured is probed once here: a missing pods Role fails
	// the deploy, as a failed node label does, rather than silently stopping
	// every step-directory sweep for the life of the daemon.
	if k8sClient != nil && config.NodeName != "" && config.Plane.PodTerminationsNamespace != "" {
		stepPods := outputplane.NewNodePods(k8sClient, config.Plane.PodTerminationsNamespace, config.NodeName)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := ProbeStepPods(ctx, stepPods)
		cancel()
		if err != nil {
			logger.Error("failed-to-list-step-pods", err)
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = cleanupDaemonServices(cleanupCtx, labeler, nil, closePlane)
			cleanupCancel()
			return 1
		}
		sweeper.SetStepPods(stepPods)
	} else {
		logger.Info("sweeper-has-no-step-pod-view", lager.Data{
			"reason": "needs --node-name and --pod-terminations-namespace; a step pod's directory is swept by mtime alone",
		})
	}

	// Set up peer resolver for cross-node artifact resolution. It shares the
	// client built above: peer discovery is one more consumer of the same
	// seam, not a second place that works out how to reach the cluster.
	var mirror *Mirror
	if k8sClient != nil {
		podIP := os.Getenv("POD_IP")

		var peerTLS *artifactwire.TLS
		if tlsEnabled {
			peerTLS = &artifactwire.TLS{
				CertPath:   config.TLSCert, // daemon uses its own server cert as client cert for peers
				KeyPath:    config.TLSKey,
				CACertPath: config.TLSCACert,
				// Peers are dialed by pod IP; their certificate names the
				// headless service, so that is what they are verified against.
				ServerName: peerTLSServerName(config.ServiceName, config.Namespace),
			}
		}

		peers := NewPeerResolver(logger, k8sClient, config.Namespace, config.ServiceName, config.Port, podIP, peerTLS)
		server.SetPeerResolver(peers)
		logger.Info("peer-resolver-configured", lager.Data{"service": config.ServiceName, "my-ip": podIP})

		// Wire up the outbound mirror manager. The mirror reuses the
		// peer resolver for endpoint discovery and shares the daemon's
		// TLS config (when enabled) for cross-node PUTs.
		if config.MirrorReplicas != 0 {
			mirrorClient := buildMirrorHTTPClient(logger, peerTLS, config.MirrorTimeout)
			scheme := "http"
			if tlsEnabled {
				scheme = "https"
			}
			mirror = NewMirror(MirrorConfig{
				StoragePath:    config.StoragePath,
				Port:           config.Port,
				Scheme:         scheme,
				Replicas:       config.MirrorReplicas,
				Concurrency:    config.MirrorConcurrency,
				PerPeerTimeout: config.MirrorTimeout,
				Peers:          peers,
				Client:         mirrorClient,
				Logger:         logger.Session("mirror"),
				Guard:          server.Guard(),
				Root:           server.Root(),
				Metrics:        daemonMetrics,
			})
			server.SetMirrorTrigger(mirror.Trigger)
			logger.Info("mirror-configured", lager.Data{
				"replicas":    config.MirrorReplicas,
				"concurrency": config.MirrorConcurrency,
				"timeout":     config.MirrorTimeout.String(),
			})
		} else {
			logger.Info("mirror-disabled", lager.Data{"reason": "--mirror-replicas=0"})
		}
	}

	// A notice that this node is being taken evacuates the mirror.
	if notice != nil && mirror != nil {
		notice.SetMirror(mirror)
	}

	go func() {
		sweeper.Run(sweepDone)
	}()

	var handlerOpts []HandlerOption
	if tlsEnabled {
		handlerOpts = append(handlerOpts, WithTLS())
	}

	// An empty --listen-address keeps the address the daemon has always had:
	// net.JoinHostPort("", "7780") is ":7780", every address on the host.
	httpServer := &http.Server{
		Addr:    net.JoinHostPort(config.ListenAddress, strconv.Itoa(config.Port)),
		Handler: server.Handler(handlerOpts...),
	}

	if tlsEnabled {
		httpServer.TLSConfig = tlsCfg
	}

	// Bound before the node is labelled, so a taken metrics port stops the
	// daemon at startup instead of leaving it ready and unscrapeable -- which
	// is how the daemon went unmonitored before this listener existed.
	var metricsServer *http.Server
	var metricsListener net.Listener
	if config.MetricsPort != 0 {
		metricsServer = &http.Server{
			Addr:              net.JoinHostPort(config.ListenAddress, strconv.Itoa(config.MetricsPort)),
			Handler:           server.MetricsHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		metricsListener, err = net.Listen("tcp", metricsServer.Addr)
		if err != nil {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			cleanupErr := cleanupDaemonServices(cleanupCtx, labeler, nil, closePlane)
			cleanupCancel()
			logger.Error("failed-to-bind-metrics-listener", errors.Join(err, cleanupErr))
			return 1
		}
	}

	// Bound before the output plane advertises, for the same reason as the
	// metrics listener: a label that goes on first is a pod scheduled onto a
	// node that cannot yet answer.
	listener, err := net.Listen("tcp", httpServer.Addr)
	if err != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		cleanupErr := cleanupDaemonServices(cleanupCtx, labeler, nil, closePlane)
		cleanupCancel()
		logger.Error("failed-to-bind-listener", errors.Join(err, cleanupErr))
		return 1
	}
	// The bound address, as a plain line: --port=0 asks the kernel for a port,
	// and a harness that started the daemon that way learns it from here
	// rather than from a probe that another process could answer.
	fmt.Fprintf(os.Stdout, "artifact-daemon listening on %s\n", listener.Addr())
	// The output plane's readiness labels go on last, after the listener exists:
	// a label advertised before the daemon can answer is a pod scheduled onto
	// a node whose hold is refused on arrival.
	if plane != nil {
		advertiseCtx, advertiseCancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := plane.Advertise(advertiseCtx)
		advertiseCancel()
		if err != nil {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			cleanupErr := cleanupDaemonServices(cleanupCtx, labeler, func() error {
				return errors.Join(plane.Withdraw(cleanupCtx), listener.Close())
			}, closePlane)
			cleanupCancel()
			logger.Error("failed-to-advertise-output-plane", errors.Join(err, cleanupErr))
			return 1
		}
	}

	// One slot per server, so the one that fails second never blocks on a
	// send nobody receives.
	errCh := make(chan error, 2)
	if metricsServer != nil {
		go func() {
			logger.Info("serving-metrics", lager.Data{"address": metricsServer.Addr})
			errCh <- metricsServer.Serve(metricsListener)
		}()
	}
	go func() {
		logger.Info("starting", lager.Data{
			"port":           config.Port,
			"listen-address": config.ListenAddress,
			"storage-path":   config.StoragePath,
			"node-name":      config.NodeName,
			"namespace":      config.Namespace,
			"ttl":            config.TTL.String(),
			"tls":            tlsEnabled,
		})
		if tlsEnabled {
			// The listener is already bound so readiness is truthful; ServeTLS
			// still owns TLS negotiation and HTTP/2 setup.
			errCh <- httpServer.ServeTLS(listener, "", "")
		} else {
			errCh <- httpServer.Serve(listener)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	var serverFailure error
	select {
	case sig := <-sigCh:
		logger.Info("shutting-down", lager.Data{"signal": sig.String()})
	case err := <-errCh:
		logger.Error("server-failed", err)
		serverFailure = err
	}

	// The grace budget goes to the requests in flight first -- an output-plane
	// publish or seal among them -- and to the background work after, each
	// bounded by what is left of it. The labels come off before the listener
	// closes: a node that still advertises a protocol it has stopped serving is
	// where the scheduler sends the next capture.
	ctx, cancel := context.WithTimeout(context.Background(), config.ShutdownTimeout)
	defer cancel()
	// A stop that comes with the node's own shutdown is a notice, and the
	// Node says whether it is one (PreemptionNotice.Stopping).
	if notice != nil {
		notice.Stopping(ctx)
	}
	cleanupErr := cleanupDaemonServices(ctx, labeler, func() error {
		var err error
		if plane != nil {
			err = plane.Withdraw(ctx)
		}
		err = errors.Join(err, httpServer.Shutdown(ctx))
		if metricsServer != nil {
			err = errors.Join(err, metricsServer.Shutdown(ctx))
		}
		return err
	}, closePlane)

	// Drain mirror jobs with what is left of the budget. Best-effort: Stop
	// blocks until in-flight jobs complete, and an unfinished mirror is a
	// peer that resolves the artifact from this node or a peer.
	if mirror != nil {
		stopped := make(chan struct{})
		go func() { drainMirror(ctx, logger, mirror); close(stopped) }()
		select {
		case <-stopped:
		case <-ctx.Done():
			logger.Info("mirror-drain-abandoned", lager.Data{"reason": "shutdown budget spent"})
		}
	}

	// Stop sweeper.
	close(sweepDone)

	if cleanupErr != nil {
		logger.Error("shutdown-error", cleanupErr)
		return 1
	}
	if serverFailure != nil && !errors.Is(serverFailure, http.ErrServerClosed) {
		return 1
	}

	logger.Info("stopped")
	return 0
}

// buildK8sClient creates a Kubernetes client, from an explicit kubeconfig when
// one is given and from the in-cluster config otherwise.
//
// The in-cluster path is what runs in production. The kubeconfig path exists
// because without it the daemon cannot talk to any cluster it is not running
// inside: rest.InClusterConfig reads KUBERNETES_SERVICE_HOST and a
// service-account token whose path client-go hardcodes. That made the daemon
// undebuggable from a laptop, and made peer discovery — the whole of
// mirroring and cross-node fallback — unreachable by any test that
// does not deploy into Kubernetes. atc/worker/jetbridge/config.go has taken
// both paths since it was written; this brings the daemon into line with it.
func buildK8sClient(kubeconfig string) (kubernetes.Interface, error) {
	if kubeconfig != "" {
		config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			return nil, fmt.Errorf("kubeconfig %q: %w", kubeconfig, err)
		}
		return kubernetes.NewForConfig(config)
	}
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("in-cluster config: %w", err)
	}
	return kubernetes.NewForConfig(config)
}

// buildMirrorHTTPClient constructs the http.Client used by the Mirror
// manager for PUT /stream-in to peers. When peerTLS is configured, the
// client uses mTLS, built from the same artifactwire.TLS as the peer probe and
// fetch clients, so it verifies peers against the same name.
func buildMirrorHTTPClient(logger lager.Logger, peerTLS *artifactwire.TLS, timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()

	if peerTLS != nil && peerTLS.CertPath != "" {
		tlsConfig, err := peerTLS.ClientConfig()
		if err != nil {
			logger.Error("mirror-configure-mtls-failed", err)
		} else {
			transport.TLSClientConfig = tlsConfig
			logger.Info("mirror-mtls-enabled", lager.Data{"server-name": tlsConfig.ServerName})
		}
	}

	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}
}

// loadResolveCapabilityKey reads --resolve-capability-key and checks it is
// exactly the raw key a verifier accepts, before the daemon advertises itself.
// It is required: /resolve-batch is mTLS-exempt, so the capability is its only
// authentication.
func loadResolveCapabilityKey(path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("--resolve-capability-key is required")
	}
	key, err := artifactcap.LoadKeyFile(path)
	if err != nil {
		return nil, fmt.Errorf("read --resolve-capability-key: %w", err)
	}
	return key, nil
}

// loadHangarKey reads --hangar-key and checks it is exactly the raw key a
// warrant verifier accepts, before the daemon advertises itself. It is
// required when anything on this daemon verifies a warrant -- the output
// plane, mounted by --execution-control -- and refused otherwise: a key
// mounted into a process that cannot need it is a key an exploit of that
// process gets for free.
func loadHangarKey(path string, required bool) ([]byte, error) {
	if path == "" {
		if required {
			return nil, errors.New("--hangar-key is required with --execution-control")
		}
		return nil, nil
	}
	if !required {
		return nil, errors.New("--hangar-key is set but --execution-control is not; nothing on this daemon verifies a warrant")
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read --hangar-key: %w", err)
	}
	if len(key) != hangar.WarrantKeyBytes {
		return nil, fmt.Errorf("--hangar-key must contain exactly %d raw bytes, not %d", hangar.WarrantKeyBytes, len(key))
	}
	return key, nil
}

// cleanupDaemonServices takes the daemon down in the order its startup went
// up, reversed: the readiness label comes off first, so the scheduler stops
// sending pods to a node that is about to stop answering; then the listeners
// (shutdown); then the output plane's store client. Every exit path in main
// goes through it, and each argument may be nil or absent for a daemon that
// never got that far.
func cleanupDaemonServices(ctx context.Context, labeler *NodeLabeler, shutdown, closePlane func() error) error {
	var errs []error
	if labeler != nil {
		errs = append(errs, labeler.RemoveLabel(ctx))
	}
	if shutdown != nil {
		errs = append(errs, shutdown())
	}
	if closePlane != nil {
		errs = append(errs, closePlane())
	}
	return errors.Join(errs...)
}

// daemonClientNeeded reports whether the daemon must talk to the Kubernetes
// API at all. A node name means labeling (and, through the same client,
// peers); --peer-discovery means peers alone, for a namespace-scoped
// ServiceAccount that may not patch nodes.
func daemonClientNeeded(nodeName string, peerDiscovery bool) bool {
	return nodeName != "" || peerDiscovery
}

// outputStepsDir is the directory under the storage path that holds step
// directories. The suffix is a constant: no key is joined.
func outputStepsDir(storagePath string) string {
	return filepath.Join(storagePath, "steps")
}
