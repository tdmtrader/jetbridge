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
	"github.com/concourse/concourse/cmd/artifact-daemon/outputplane"
	"github.com/concourse/concourse/hangar"

	"code.cloudfoundry.org/lager/v3"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

func main() {
	port := flag.Int("port", 7780, "HTTP server port")
	listenAddress := flag.String("listen-address", "", "Address to bind the HTTP server to. Empty means every address, which is what the daemon does in a pod: one network namespace, one address, one daemon. Set it to hold a single address instead — for running two daemons on one host, where the kernel will only let two listeners share a port if each holds a different, specific address.")
	metricsPort := flag.Int("metrics-port", 0, "Port for a plain-HTTP listener that serves /metrics and nothing else, for a Prometheus scraper that cannot complete the mTLS port's handshake. 0 opens no listener. Bound on --listen-address, like --port.")
	storagePath := flag.String("storage-path", "/var/concourse/artifacts", "Path to artifact storage directory")
	ttl := flag.Duration("ttl", 2*time.Hour, "TTL for artifact cleanup sweep")
	shutdownTimeout := flag.Duration("shutdown-timeout", 25*time.Second, "How long SIGTERM may take: in-flight requests (an output-plane publish among them) drain first, then mirror jobs, within this. Keep it under the pod's terminationGracePeriodSeconds.")
	resolveCapabilityKeyFile := flag.String("resolve-capability-key", "", "Path to the raw 32-byte key that authorizes resolve operations. Required: every resolve carries a capability signed with it.")
	nodeName := flag.String("node-name", "", "Kubernetes node name (for node labeling)")
	peerDiscovery := flag.Bool("peer-discovery", false, "Enable EndpointSlice peer discovery without node labeling; this also enables outbound mirroring (--mirror-replicas, default 2); --node-name continues to enable both")
	namespace := flag.String("namespace", "default", "Kubernetes namespace")
	kubeconfig := flag.String("kubeconfig", "", "Path to a kubeconfig file. When empty the in-cluster config is used, which is what the daemon does in a pod. Set this to run the daemon against a cluster from outside one — for debugging against a live cluster, and for tests that need two daemons able to discover each other.")
	serviceName := flag.String("service-name", "artifact-daemon", "Headless service name for EndpointSlice peer discovery")
	labelKey := flag.String("label-key", "concourse.dev/artifact-cache", "Node label key to set on startup")
	tlsCert := flag.String("tls-cert", "", "Path to TLS server certificate (enables HTTPS with mTLS)")
	tlsKey := flag.String("tls-key", "", "Path to TLS server private key")
	tlsCACert := flag.String("tls-ca-cert", "", "Path to CA certificate for verifying client certificates")
	mirrorReplicas := flag.Int("mirror-replicas", 2, "Replication factor for outbound mirror: 0=disabled, N=local + (N-1) peers, -1=all peers")
	mirrorConcurrency := flag.Int("mirror-concurrency", 4, "Max concurrent in-flight mirror jobs")
	mirrorTimeout := flag.Duration("mirror-timeout", 5*time.Minute, "Per-peer per-job mirror PUT timeout")
	gcePreemptionNotice := flag.String("gce-preemption-notice", "auto", "Whether to watch the Compute Engine metadata server for notice that this machine is being preempted or terminated for host maintenance: auto watches where a metadata server answers as Google's and serves instance/preempted, and nothing where none does; off never asks. On notice the daemon takes its node's ready label off, writes the notice on its Node and mirrors what is unmirrored. A termination taint on the daemon's own Node is notice whatever this is set to. Needs --node-name.")

	// The output plane: exact execution control, and with --output-bucket the
	// durable-capture extension -- the one tree path, an input publication in
	// and a managed read out. Mounted on this daemon's listener when
	// --execution-control is given; its warrants are verified against the
	// Hangar key, and its control and steps directories are this daemon's
	// storage root and its steps/ beneath it.
	executionControl := flag.Bool("execution-control", false, "Mount the output plane on this daemon's listener: exact execution control, and with --output-bucket the capture extension. Requires --hangar-key.")
	hangarKeyFile := flag.String("hangar-key", "", "Path to the raw 32-byte Hangar key. It signs every warrant the web presents: read, execution control and output capture. Required with, and only with, --execution-control.")
	var planeConfig outputplane.Config
	outputplane.BindFlags(flag.CommandLine, &planeConfig)

	flag.Parse()

	logger := lager.NewLogger("artifact-daemon")
	logger.RegisterSink(lager.NewWriterSink(os.Stdout, lager.INFO))

	// Decided before anything with a side effect — the node labels below —
	// so a refused configuration has nothing to clean up.
	tlsEnabled, err := daemonTLSMode(*tlsCert, *tlsKey, *tlsCACert)
	if err != nil {
		logger.Error("tls-config-invalid", err)
		os.Exit(1)
	}

	// Loaded before the node is labelled for the same reason. Build pods are
	// scheduled only onto nodes carrying the readiness label, so a daemon that
	// labelled first and then died on an unreadable key kept attracting pods
	// through every restart of its crash loop — and exited without removing
	// the label, since this exit ran no cleanup.
	resolveCapabilityKey, err := loadResolveCapabilityKey(*resolveCapabilityKeyFile)
	if err != nil {
		logger.Error("failed-to-load-resolve-capability-key", err)
		os.Exit(1)
	}
	// The Hangar key, for the same reason and at the same moment. One key
	// signs every warrant the web presents, and the output plane verifies
	// every one of them against these bytes.
	hangarKey, err := loadHangarKey(*hangarKeyFile, *executionControl)
	if err != nil {
		logger.Error("failed-to-load-hangar-key", err)
		os.Exit(1)
	}
	planeConfig.Key = hangarKey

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
	if daemonClientNeeded(*nodeName, *peerDiscovery) {
		var err error
		k8sClient, err = buildK8sClient(*kubeconfig)
		if err != nil {
			logger.Error("failed-to-create-k8s-client", err)
			os.Exit(1)
		}
	}
	if *nodeName != "" {
		labeler = NewNodeLabeler(logger, k8sClient, *nodeName, *labelKey)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := labeler.AddLabel(ctx); err != nil {
			cancel()
			logger.Error("failed-to-label-node", err)
			os.Exit(1)
		}
		cancel()
		logger.Info("node-labeled", lager.Data{"node": *nodeName, "label": *labelKey})
	} else {
		logger.Info("skipping-node-labeling", lager.Data{"reason": "no --node-name provided"})
	}

	// The daemon now creates its own storage directory. New production
	// behaviour, and deliberate: the storage root is acquired at construction,
	// and a missing hostPath would otherwise turn a first boot into a startup
	// failure. The chart's hostPath uses DirectoryOrCreate, so the kubelet
	// normally makes it — this covers the cases where it has not.
	if err := os.MkdirAll(*storagePath, 0755); err != nil {
		logger.Error("failed-to-create-storage-path", err, lager.Data{"path": *storagePath})
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = cleanupDaemonServices(cleanupCtx, labeler, nil, func() error { return nil })
		cleanupCancel()
		os.Exit(1)
	}

	server, err := NewServer(logger, *storagePath, *nodeName, resolveCapabilityKey)
	if err != nil {
		logger.Error("failed-to-open-storage-root", err, lager.Data{"path": *storagePath})
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = cleanupDaemonServices(cleanupCtx, labeler, nil, func() error { return nil })
		cleanupCancel()
		os.Exit(1)
	}
	closePlane := func() error { return nil }

	// Set up alias persistence so volume-handle mappings survive restarts.
	aliasStore := NewAliasStore(logger, *storagePath, server.Root())
	server.Registry().SetAliasStore(aliasStore)

	// Scan hostPath at startup to populate registry with existing artifacts.
	if err := server.Registry().ScanHostPath(*storagePath); err != nil {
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
		tlsCfg, err = BuildTLSConfig(*tlsCert, *tlsKey, *tlsCACert)
		if err != nil {
			logger.Error("failed-to-build-tls-config", err)
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = cleanupDaemonServices(cleanupCtx, labeler, nil, closePlane)
			cleanupCancel()
			os.Exit(1)
		}
	}

	var plane *outputplane.Plane
	if *executionControl {
		planeConfig.NodeName = *nodeName
		planeConfig.ControlDir = *storagePath
		planeConfig.StepsDir = filepath.Join(*storagePath, "steps")
		if err := validateOutputScratch(planeConfig.ScratchDir, *storagePath); err != nil {
			logger.Error("output-scratch-invalid", err)
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = cleanupDaemonServices(cleanupCtx, labeler, nil, closePlane)
			cleanupCancel()
			os.Exit(1)
		}
		if err := os.MkdirAll(planeConfig.StepsDir, 0755); err != nil {
			logger.Error("failed-to-create-steps-path", err, lager.Data{"path": planeConfig.StepsDir})
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = cleanupDaemonServices(cleanupCtx, labeler, nil, closePlane)
			cleanupCancel()
			os.Exit(1)
		}
		var nodes kubernetes.Interface
		if *nodeName != "" {
			nodes = k8sClient
		}
		var servingCertificate []byte
		if tlsCfg != nil && len(tlsCfg.Certificates) > 0 && len(tlsCfg.Certificates[0].Certificate) > 0 {
			servingCertificate = tlsCfg.Certificates[0].Certificate[0]
		}
		plane, err = outputplane.Open(context.Background(), planeConfig, nodes, servingCertificate, os.Stdout)
		if err != nil {
			logger.Error("output-plane-config-invalid", err)
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = cleanupDaemonServices(cleanupCtx, labeler, nil, closePlane)
			cleanupCancel()
			os.Exit(1)
		}
		server.SetOutputPlane(plane.Handler())
		closePlane = plane.Close
	}

	sweeper := NewSweeper(logger, *storagePath, *ttl, 5*time.Minute, server.Registry())
	sweeper.SetGuard(server.Guard())
	sweeper.SetSourceLedger(server.SourceLedger())
	// The sweep spares the directory of a step whose pod is still on this
	// node, running or finished. It needs the client and the step pod namespace; a daemon with
	// neither has no pod view, and a step that outlives --ttl is not protected.
	// A view that is configured is probed once here: a missing pods Role fails
	// the deploy, as a failed node label does, rather than silently stopping
	// every step-directory sweep for the life of the daemon.
	if k8sClient != nil && *nodeName != "" && planeConfig.PodTerminationsNamespace != "" {
		stepPods := outputplane.NewNodePods(k8sClient, planeConfig.PodTerminationsNamespace, *nodeName)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := ProbeStepPods(ctx, stepPods)
		cancel()
		if err != nil {
			logger.Error("failed-to-list-step-pods", err)
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = cleanupDaemonServices(cleanupCtx, labeler, nil, closePlane)
			cleanupCancel()
			os.Exit(1)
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

		var peerTLS *PeerTLSConfig
		if tlsEnabled {
			peerTLS = &PeerTLSConfig{
				CertPath:   *tlsCert, // daemon uses its own server cert as client cert for peers
				KeyPath:    *tlsKey,
				CACertPath: *tlsCACert,
				// Peers are dialed by pod IP; their certificate names the
				// headless service, so that is what they are verified against.
				ServerName: peerTLSServerName(*serviceName, *namespace),
			}
		}

		peers := NewPeerResolver(logger, k8sClient, *namespace, *serviceName, *port, podIP, peerTLS)
		server.SetPeerResolver(peers)
		logger.Info("peer-resolver-configured", lager.Data{"service": *serviceName, "my-ip": podIP})

		// Wire up the outbound mirror manager. The mirror reuses the
		// peer resolver for endpoint discovery and shares the daemon's
		// TLS config (when enabled) for cross-node PUTs.
		if *mirrorReplicas != 0 {
			mirrorClient := buildMirrorHTTPClient(logger, peerTLS, *mirrorTimeout)
			scheme := "http"
			if tlsEnabled {
				scheme = "https"
			}
			mirror = NewMirror(MirrorConfig{
				StoragePath:    *storagePath,
				Port:           *port,
				Scheme:         scheme,
				Replicas:       *mirrorReplicas,
				Concurrency:    *mirrorConcurrency,
				PerPeerTimeout: *mirrorTimeout,
				Peers:          peers,
				Client:         mirrorClient,
				Logger:         logger.Session("mirror"),
				Guard:          server.Guard(),
				Root:           server.Root(),
			})
			server.SetMirrorTrigger(mirror.Trigger)
			logger.Info("mirror-configured", lager.Data{
				"replicas":    *mirrorReplicas,
				"concurrency": *mirrorConcurrency,
				"timeout":     mirrorTimeout.String(),
			})
		} else {
			logger.Info("mirror-disabled", lager.Data{"reason": "--mirror-replicas=0"})
		}
	}

	// Notice that this node is being taken (preemption_notice.go). The
	// watches end with the process; what a notice starts is bounded by its
	// window, and the mirror's Stop waits for an evacuation still sending.
	if labeler != nil {
		var evacuator Evacuator
		if mirror != nil {
			evacuator = mirror
		}
		notice := &NoticeHandler{Logger: logger.Session("preemption-notice"), Labeler: labeler, Mirror: evacuator, Window: defaultNoticeWindow}
		go func() {
			taints := &NodeTaintNotice{Client: k8sClient, Node: *nodeName}
			if source, noticed := taints.AwaitNotice(context.Background(), logger.Session("node-taint-notice")); noticed {
				notice.Notice(source)
			}
		}()
		switch *gcePreemptionNotice {
		case "off":
		case "auto":
			go func() {
				gceLogger := logger.Session("gce-preemption-notice")
				metadata := NewGCEMetadata()
				if !detectGCEMetadata(context.Background(), metadata) {
					gceLogger.Info("not-watching", lager.Data{"reason": "no metadata server answers as Google's with instance/preempted"})
					return
				}
				gceLogger.Info("watching", lager.Data{"metadata": metadata.BaseURL})
				if source, noticed := metadata.AwaitNotice(context.Background(), gceLogger); noticed {
					notice.Notice(source)
				}
			}()
		default:
			logger.Error("invalid-gce-preemption-notice", fmt.Errorf("--gce-preemption-notice is %q, want auto or off", *gcePreemptionNotice))
			os.Exit(1)
		}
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
		Addr:    net.JoinHostPort(*listenAddress, strconv.Itoa(*port)),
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
	if *metricsPort != 0 {
		metricsServer = &http.Server{
			Addr:              net.JoinHostPort(*listenAddress, strconv.Itoa(*metricsPort)),
			Handler:           server.MetricsHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		metricsListener, err = net.Listen("tcp", metricsServer.Addr)
		if err != nil {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			cleanupErr := cleanupDaemonServices(cleanupCtx, labeler, nil, closePlane)
			cleanupCancel()
			logger.Error("failed-to-bind-metrics-listener", errors.Join(err, cleanupErr))
			os.Exit(1)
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
		os.Exit(1)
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
			os.Exit(1)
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
			"port":           *port,
			"listen-address": *listenAddress,
			"storage-path":   *storagePath,
			"node-name":      *nodeName,
			"namespace":      *namespace,
			"ttl":            ttl.String(),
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
	ctx, cancel := context.WithTimeout(context.Background(), *shutdownTimeout)
	defer cancel()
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
		go func() {
			// What failed before is tried once more, and what is queued is
			// sent at once rather than in turn: a daemon told to stop may be
			// on a node that is shutting down.
			result := mirror.Evacuate(ctx)
			logger.Info("mirror-evacuated", lager.Data{"mirrored": result.Mirrored, "failed": result.Failed, "in-flight": result.InFlight})
			mirror.Stop()
			close(stopped)
		}()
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
		os.Exit(1)
	}
	if serverFailure != nil && !errors.Is(serverFailure, http.ErrServerClosed) {
		os.Exit(1)
	}

	logger.Info("stopped")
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
// client uses mTLS, built by the same PeerTLSConfig.clientTLS as the peer
// probe and fetch clients, so it verifies peers against the same name.
func buildMirrorHTTPClient(logger lager.Logger, peerTLS *PeerTLSConfig, timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()

	if peerTLS != nil && peerTLS.CertPath != "" {
		tlsConfig, err := peerTLS.clientTLS()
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
// detectGCEMetadata asks for the metadata server a few times: a pod's network
// can come up a moment after its process. A daemon off Compute Engine gives up
// within seconds and asks no more.
func detectGCEMetadata(ctx context.Context, metadata *GCEMetadata) bool {
	for attempt := 0; attempt < 3; attempt++ {
		if metadata.Detect(ctx) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Second):
		}
	}
	return false
}

func daemonClientNeeded(nodeName string, peerDiscovery bool) bool {
	return nodeName != "" || peerDiscovery
}
