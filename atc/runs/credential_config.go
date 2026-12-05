package runs

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/concourse/concourse/hangar/executioncontrol"
)

// CredentialTransport reaches the Pod and process a Run's retained start
// names, on the node of that name. It creates no worker.
//
// PreflightCredential is asked before the Run's one-use claim is committed
// and before a byte of the credential is read. It only reads -- it writes to
// no Pod, no node and no store, and it is given no credential -- and reports
// whether a delivery to this start would be refused as things are: the
// execution is not running, the Pod is gone or was replaced, the Pod is not
// where the transport would meet it. It may wait, within ctx, for the Pod to
// get there. nil grants nothing: DeliverCredential makes every one of these
// checks again itself, after the claim, and a Run never treats a passed
// preflight as a fact about the Pod.
//
// DeliverCredential delivers an already-claimed credential, and is called
// only after the Run has committed its claim. nil means the worker
// acknowledged readiness for runID and the Pod was still that Pod afterwards.
// The Pod is given at most lifetime from its start. The credential is the
// caller's: a transport keeps no reference to it once it returns, and puts it
// in no error, log line or Kubernetes object.
type CredentialTransport interface {
	PreflightCredential(ctx context.Context, node string, start executioncontrol.Acknowledgement,
		runID int, lifetime time.Duration) error
	DeliverCredential(ctx context.Context, node string, start executioncontrol.Acknowledgement,
		runID int, lifetime time.Duration, credential []byte) error
}

// MaxCredentialSessionLifetime is the longest a Pod handed a credential may
// live from its start: a worker's two-minute wait for its handoff and the
// thirty minutes of the longest provider session. A handoff configured with
// more is refused before anything is claimed.
const MaxCredentialSessionLifetime = 32 * time.Minute

// CredentialHandoffConfig is trusted startup configuration, never request data.
type CredentialHandoffConfig struct {
	Transport CredentialTransport
	Lifetime  time.Duration
	// WorkerImages are the only images a credential may be delivered into,
	// each a digest-qualified reference (repository@sha256:...). The Run's
	// snapshotted result producer must declare exactly docker:///<pin> as its
	// Pod's only image. Empty admits no delivery at all: the image comes from
	// a template any member able to set it controls, so an unpinned
	// deployment is one that hands the owner's credentials to that member.
	WorkerImages []string
}

// host[:port]/path components, an optional tag, then a mandatory digest.
var credentialWorkerImage = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*(?::[0-9]+)?` +
	`(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)*(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?@sha256:[0-9a-f]{64}$`)

// ValidateCredentialWorkerImage refuses a pin that is not a digest-qualified
// image reference. A tag can be moved after it is pinned.
func ValidateCredentialWorkerImage(image string) error {
	if !credentialWorkerImage.MatchString(image) {
		return fmt.Errorf("credential worker image %q must be a digest-qualified reference, repository@sha256:<64 hex>", image)
	}
	return nil
}

// AdmitWorkerImage refuses delivery, with ErrCredentialDelivery, unless
// producer -- the result producer's rootfs_uri as atc.RunTaskImage reports it
// -- is exactly docker:///<pin> for a valid configured pin.
func (config CredentialHandoffConfig) AdmitWorkerImage(producer string) error {
	for _, pin := range config.WorkerImages {
		if ValidateCredentialWorkerImage(pin) == nil && producer == "docker:///"+pin {
			return nil
		}
	}
	return ErrCredentialDelivery
}
