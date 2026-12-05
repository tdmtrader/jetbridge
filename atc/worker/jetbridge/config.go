package jetbridge

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"path"
	"time"

	"github.com/concourse/concourse/hangar/output"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	// ArtifactResolveInitRetryBudget matches ten wget attempts at 180 seconds
	// plus the backoff between them.
	ArtifactResolveInitRetryBudget = 31 * time.Minute

	artifactResolveExpirySafetyMargin = 5 * time.Minute

	// DefaultPodStartupTimeout is the default maximum time to wait for a
	// pod to reach Running state before failing the task.
	DefaultPodStartupTimeout = 5 * time.Minute

	// DefaultPodSchedulingTimeout is the default maximum time to wait for
	// an Unschedulable pod to be scheduled before failing the task.
	DefaultPodSchedulingTimeout = 15 * time.Minute

	// workerLabelKey is the Pod label used to identify Pods managed by a
	// particular Concourse K8s worker.
	workerLabelKey = "concourse.ci/worker"

	// typeLabelKey is the Pod label used to record the Concourse container
	// type (task, get, put, etc.).
	typeLabelKey = "concourse.ci/type"

	// handleLabelKey is the Pod label that stores the DB container handle
	// (UUID). With readable pod names, this label maps back to the DB row.
	handleLabelKey = "concourse.ci/handle"

	// CacheBasePath is the mount path inside pods where task caches are
	// attached. Cache entries live in subdirectories keyed by volume handle.
	// The volume behind it is node-local or an emptyDir -- see CacheStore.
	CacheBasePath = "/concourse/cache"

	// DefaultArtifactHelperImage is the container image used for init
	// containers that fetch artifacts from the DaemonSet. Only needs tar.
	// Pinned by tag and multi-arch index digest: these init containers carry
	// warrants, so a mutable tag would let whoever controls it run code
	// beside them. deploy/chart/values.yaml pins the same image.
	DefaultArtifactHelperImage = "alpine:3.24.4@sha256:93b41ef40b1677fce8fcc64ff4af09daddfacf5040afde618bc46c1e2d1cc7d4"

	// StepRuntimeExec and StepRuntimeJob are the two values of
	// Config.StepRuntime.
	StepRuntimeExec = "exec"
	StepRuntimeJob  = "job"

	// StepPrivilegeAny and StepPrivilegeGranted are the two values of
	// Config.StepPrivilege.
	StepPrivilegeAny     = "any"
	StepPrivilegeGranted = "granted"

	// ArtifactMountPath is the mount path inside init containers where
	// the artifact hostPath volume is attached.
	ArtifactMountPath = "/artifacts"
)

// ArtifactKey returns the artifact key for a given volume handle. The key
// is the handle itself (identity function). Kept for readability and
// greppability — callers use ArtifactKey(h) instead of bare h so artifact
// key construction sites are easy to find.
func ArtifactKey(handle string) string {
	return handle
}

// CacheStore values for --kubernetes-cache-store. Controls which backend
// is used for task caches.
const (
	// CacheStoreHostPath stores caches as directories on the node filesystem,
	// surviving pod restarts on the same node.
	CacheStoreHostPath = "hostpath"

	// CacheStoreEmptyDir uses ephemeral emptyDir volumes. Caches are lost
	// on pod termination.
	CacheStoreEmptyDir = "emptydir"
)

// ValidCacheStores is the set of valid --kubernetes-cache-store values.
var ValidCacheStores = map[string]bool{
	CacheStoreHostPath: true,
	CacheStoreEmptyDir: true,
}

// Config holds the configuration for connecting to a Kubernetes cluster
// and running Concourse tasks as K8s Jobs.
type Config struct {
	// Namespace is the Kubernetes namespace in which to create Jobs and Pods.
	Namespace string

	// KubeconfigPath is the path to a kubeconfig file. If empty, in-cluster
	// configuration is attempted.
	KubeconfigPath string

	// PodStartupTimeout is the maximum time to wait for a pod to reach
	// Running state. If zero, DefaultPodStartupTimeout is used.
	PodStartupTimeout time.Duration

	// PodSchedulingTimeout is the maximum time to wait for an Unschedulable
	// pod to be scheduled. If zero, DefaultPodSchedulingTimeout is used.
	PodSchedulingTimeout time.Duration

	// PreferredStepNode, when non-nil, is a node label every step pod
	// prefers (see PreferredStepNodeWeight). It steers work toward a bigger
	// or idler node without making that node a dependency.
	PreferredStepNode *StepNodeLabel

	// RequiredStepNode, when non-nil, is a node label every step pod must
	// land on: it is ANDed into each required node-selector term, beside the
	// storage backend's own. A pod with no such node schedulable waits
	// Pending, up to PodSchedulingTimeout.
	RequiredStepNode *StepNodeLabel

	// StepTolerations are tolerations every step pod carries beyond the ones
	// its step-node labels imply (see StepNodeLabel). The brine live fixture
	// sets them to follow the taints of the node it pins steps to.
	StepTolerations []corev1.Toleration

	// ResourceTypeImages maps base resource type names (e.g. "time", "git")
	// to Docker image references. When the ATC requests a container for a
	// base resource type, this mapping is used to resolve the image name
	// for the K8s pod. If nil, DefaultResourceTypeImages is used.
	ResourceTypeImages map[string]string

	// ImagePullSecrets is a list of Kubernetes Secret names to use as
	// imagePullSecrets on every created pod. These secrets must exist in
	// the configured namespace.
	ImagePullSecrets []string

	// ServiceAccount is the Kubernetes ServiceAccount name to set on
	// created pods. If empty, the namespace's default SA is used.
	ServiceAccount string

	// StepPodGrants map a build's authoritative owner to the ServiceAccount
	// its step pods run under (--kubernetes-step-pod-grant). A pod outside
	// every grant runs as ServiceAccount, the default step pod identity.
	StepPodGrants []StepPodGrant

	// StepPrivilege is the privilege gate's mode (--kubernetes-step-privilege).
	// StepPrivilegeAny, and empty, admit a step pod's privilege as its task or
	// resource type asks, whatever step pod grants say. StepPrivilegeGranted
	// admits privilege only under a step pod grant that declares
	// privileged=true (step_pod_admission.go).
	StepPrivilege string

	// CacheStore selects the task cache backend explicitly. Valid values:
	// "hostpath" (node-local directories), "emptydir" (ephemeral).
	// When empty, the backend is auto-selected based on which config
	// fields are set (hostpath > emptydir).
	CacheStore string

	// CacheHostPath is the base directory on the node filesystem for
	// persistent task caches. Each cache gets a subdirectory keyed by
	// (jobID, stepName, path). Data survives pod restarts on the same
	// node. When empty, caches fall back to emptyDir (ephemeral).
	CacheHostPath string

	// ArtifactHelperImage overrides DefaultArtifactHelperImage for init
	// containers that fetch artifacts from the DaemonSet.
	ArtifactHelperImage string

	// StepRuntime selects how a step's command reaches its pod: StepRuntimeExec
	// (a pause pod the web execs into) or StepRuntimeJob (a suspended
	// batch/v1 Job whose pod runs the command from its spec under the
	// launcher). Empty means exec.
	StepRuntime string

	// LauncherImage is the image the launcher init container copies the
	// jb-launcher binary from under StepRuntimeJob: the jetbridge image
	// itself, which ships the binary beside the web.
	LauncherImage string

	// StepEnvelopeURL is where a step pod's launcher fetches its step
	// envelope (a resource command's request JSON) under StepRuntimeJob,
	// presenting its pod-bound projected ServiceAccount token: an https URL
	// of the web's step channel, at its in-cluster Service. The pod verifies
	// the web against StepChannelCA.
	StepEnvelopeURL string

	// StepChannelCA is the step channel trust anchor, a PEM certificate: what
	// a step Job's pod verifies the web against. The web derives it from its
	// session signing key (stepchannel.Authority) and stamps it into every
	// step Job whose pod calls the web; no such Job is built without it.
	StepChannelCA string

	// ImageRegistry names the registry auth secret for resource type images.
	// When set, its SecretName is auto-added to imagePullSecrets on every
	// pod. Nil means disabled.
	ImageRegistry *ImageRegistryConfig

	// ArtifactDaemonPort is the HTTP port for the DaemonSet artifact server.
	ArtifactDaemonPort int

	// ArtifactDaemonHostPath is the hostPath directory for artifact storage
	// on each node when using the DaemonSet backend.
	ArtifactDaemonHostPath string

	// ArtifactDaemonNamespace is the namespace the artifact daemon runs in -
	// its headless Service, EndpointSlices and certificate SANs - when that
	// differs from the namespace this config schedules pods into. Empty means
	// the daemon shares Namespace. Read it through DaemonNamespace.
	ArtifactDaemonNamespace string

	// ArtifactDaemonService is the headless Service name for per-pod DNS
	// resolution of the DaemonSet pods.
	ArtifactDaemonService string

	// ArtifactDaemonTLSCert is the path to the client certificate for mTLS
	// connections to the artifact daemon.
	ArtifactDaemonTLSCert string

	// ArtifactDaemonTLSKey is the path to the client private key for mTLS
	// connections to the artifact daemon.
	ArtifactDaemonTLSKey string

	// ArtifactDaemonTLSCACert is the path to the CA certificate for verifying
	// the artifact daemon's server certificate.
	ArtifactDaemonTLSCACert string

	// ArtifactDaemonResolveCapabilityKey is the raw 32-byte key the ATC signs
	// resolve capabilities with. The daemon verifies with the same key. It is
	// required: the daemon refuses an unsigned resolve.
	ArtifactDaemonResolveCapabilityKey []byte

	// ArtifactDaemonTLSEnabled indicates whether TLS is enabled for daemon
	// communication. Derived from the presence of TLS cert/key/CA paths.
	ArtifactDaemonTLSEnabled bool

	// OutputPlaneEnabled turns on the durable output-capture extension: the
	// capture control init, the ledger-checked cleanup probe, the output
	// plane's node ready label and the ATC's control calls. Off, every one of
	// those is absent and an ordinary pod is byte-identical to the one this
	// runtime built before the output plane existed.
	OutputPlaneEnabled bool

	// OutputOperationTimeout matches the output plane's budget; managed-read
	// leases and their callers must cover that same operation.
	OutputOperationTimeout time.Duration
}

// ImageRegistryConfig holds the registry auth for resource type image pulls.
type ImageRegistryConfig struct {
	// SecretName is the name of a K8s Secret (type kubernetes.io/dockerconfigjson)
	// to use as an imagePullSecret on every created pod. Must exist in the
	// configured namespace. Empty means no registry auth.
	SecretName string
}

// NewConfig creates a Config with the given namespace and kubeconfig path.
// If namespace is empty, it defaults to "default".
func NewConfig(namespace, kubeconfigPath string) Config {
	if namespace == "" {
		namespace = "default"
	}
	return Config{
		Namespace:              namespace,
		KubeconfigPath:         kubeconfigPath,
		PodStartupTimeout:      DefaultPodStartupTimeout,
		OutputOperationTimeout: output.DefaultOperationTimeout,
	}
}

// RunCredentialURL is where an exact task's command asks the web for its
// Run's credential under StepRuntimeJob: StepEnvelopeURL with its last path
// segment replaced, so the two routes are reached through the same Service
// and no flag names the second.
func (c Config) RunCredentialURL() (string, error) {
	envelope, err := url.Parse(c.StepEnvelopeURL)
	if err != nil {
		return "", fmt.Errorf("the step envelope URL is not a URL: %w", err)
	}
	if (envelope.Scheme != "http" && envelope.Scheme != "https") || envelope.Host == "" {
		return "", errors.New("the step envelope URL must be an http or https URL with a host")
	}
	route := path.Clean(envelope.Path)
	if path.Base(route) != path.Base(StepEnvelopePath) {
		return "", fmt.Errorf("the step envelope URL must end in %q for the Run credential URL to be derived from it", path.Base(StepEnvelopePath))
	}
	envelope.Path = path.Join(path.Dir(route), path.Base(RunCredentialPath))
	envelope.RawPath, envelope.RawQuery, envelope.Fragment = "", "", ""
	return envelope.String(), nil
}

// stepChannel checks that a step Job's pod can be sent to the web's step
// channel and can verify it there: StepEnvelopeURL is https, and
// StepChannelCA is a certificate to verify the web against. Either one
// missing would fail every step in its pod, so the Job is not built.
func (c Config) stepChannel() error {
	envelope, err := url.Parse(c.StepEnvelopeURL)
	if err != nil {
		return fmt.Errorf("the step envelope URL is not a URL: %w", err)
	}
	if envelope.Scheme != "https" {
		return fmt.Errorf("the step envelope URL %s is not https: a step pod reaches the web only over its step channel, which is TLS", c.StepEnvelopeURL)
	}
	if !x509.NewCertPool().AppendCertsFromPEM([]byte(c.StepChannelCA)) {
		return errors.New("there is no step channel trust anchor for the pod to verify the web against")
	}
	return nil
}

// NewClientset creates a Kubernetes clientset from the Config. If
// KubeconfigPath is set, it builds the client from that file. Otherwise, it
// attempts in-cluster configuration.
func NewClientset(cfg Config) (kubernetes.Interface, error) {
	restConfig, err := RestConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building k8s rest config: %w", err)
	}

	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("creating k8s clientset: %w", err)
	}

	return clientset, nil
}

// RestConfig returns the *rest.Config for the given Config. This is exported
// so callers (e.g. the PodExecutor) can use it alongside the clientset.
func RestConfig(cfg Config) (*rest.Config, error) {
	if cfg.KubeconfigPath != "" {
		return clientcmd.BuildConfigFromFlags("", cfg.KubeconfigPath)
	}
	return rest.InClusterConfig()
}
