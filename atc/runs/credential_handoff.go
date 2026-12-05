package runs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/runinput"
)

var (
	ErrCredentialInput    = errors.New("invalid session credential input")
	ErrCredentialDelivery = errors.New("credential delivery was not acknowledged; inspect the existing Run")
	// ErrCredentialNotReady is a handoff refused before its claim: the Run's
	// producer was not in a state to be handed a credential. Nothing was
	// claimed and no credential was read, so the same handoff may be made
	// again. Why is in the web's log, not here.
	ErrCredentialNotReady = errors.New("the Run's producer is not ready for its credential; nothing was claimed, and the handoff may be made again")
)

func (a *admitter) SetCredentialHandoffConfig(config CredentialHandoffConfig) {
	a.credentialHandoff = config
}

func (a *admitter) credentialTarget(ctx context.Context, ref TemplateRef, principal Principal, number int, result string, action string, claim bool) (db.RunCredentialTarget, error) {
	var target db.RunCredentialTarget
	subject, ok := principal.Claims["sub"].(string)
	if !ok || subject == "" {
		return target, ErrUnauthorized
	}
	tx, err := a.conn.BeginTx(ctx, nil)
	if err != nil {
		return target, err
	}
	defer db.Rollback(tx)
	auth, err := a.authorizeActionLocked(ctx, tx, ref.Team, principal, atc.CreatePipelineRunV2)
	if err != nil {
		return target, err
	}
	// This action may be configured more strictly than creation, while a
	// stricter creation role must still apply to credential-bearing sessions.
	if _, err = a.authorizeAction(tx, ref.Team, principal, action); err != nil {
		return target, err
	}
	pipeline, err := a.resolveTemplate(tx, auth, ref)
	if err != nil {
		return target, err
	}
	target, err = db.LoadRunCredentialTarget(ctx, tx, pipeline.ID(), number, runinput.PrincipalDigest(subject), result, claim)
	if errors.Is(err, db.ErrRunCredentialOwner) {
		return target, ErrUnauthorized
	}
	if err != nil {
		return target, err
	}
	// Only a new delivery reaches the image; a claimed or ready session is a
	// recorded fact. Refusing here also rolls back a claim made just above.
	if target.Status == "available" || target.ClaimedNow {
		if err := a.credentialHandoff.AdmitWorkerImage(target.WorkerImage); err != nil {
			return target, err
		}
	}
	return target, db.HangarCommitError(tx.Commit())
}

func (a *admitter) InspectCredentialHandoff(ctx context.Context, ref TemplateRef, principal Principal, number int, result string) (atc.RunCredentialSession, error) {
	target, err := a.credentialTarget(ctx, ref, principal, number, result, atc.GetPipelineRunCredentialSession, false)
	return target.RunCredentialSession, err
}

// HandoffCredentials owns and closes input. No database transaction remains
// open while reading or forwarding it. The second authorization and the claim
// commit together, after reading, so a revoked owner cannot use an open upload.
//
// Between the first authorization and the read, the transport looks at the
// producer (PreflightCredential). The claim is one-use and a failed delivery
// is never retried, so a producer that is plainly not there to receive is
// found while the handoff can still be made again. The look runs only for a
// caller already authorized as the Run's owner for an available session, so
// it tells nobody anything about a Run that is not theirs; and it decides
// nothing afterwards -- the claim, the second authorization and the
// delivery's own checks are what they were.
func (a *admitter) HandoffCredentials(ctx context.Context, ref TemplateRef, principal Principal, number int, result string, input io.ReadCloser) (atc.RunCredentialSession, error) {
	if input == nil {
		return atc.RunCredentialSession{}, ErrCredentialInput
	}
	defer input.Close()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = input.Close() })
	defer stop()
	target, err := a.credentialTarget(ctx, ref, principal, number, result, atc.HandoffPipelineRunCredentials, false)
	if err != nil || target.Status != "available" {
		return target.RunCredentialSession, err
	}
	config := a.credentialHandoff
	if config.Transport == nil || config.Lifetime <= 0 || config.Lifetime > MaxCredentialSessionLifetime {
		return target.RunCredentialSession, ErrCredentialDelivery
	}
	if err := config.Transport.PreflightCredential(ctx, target.NodeName, *target.Start, target.RunID, config.Lifetime); err != nil {
		return target.RunCredentialSession, ErrCredentialNotReady
	}
	data, err := io.ReadAll(io.LimitReader(input, 65537))
	defer clear(data)
	if err != nil || len(data) > 65536 || !json.Valid(data) {
		return target.RunCredentialSession, ErrCredentialInput
	}
	target, err = a.credentialTarget(ctx, ref, principal, number, result, atc.HandoffPipelineRunCredentials, true)
	if err != nil || !target.ClaimedNow {
		return target.RunCredentialSession, err
	}
	// The claim is spent from here: a delivery that fails is never retried.
	if err = config.Transport.DeliverCredential(ctx, target.NodeName, *target.Start, target.RunID, config.Lifetime, data); err != nil {
		return target.RunCredentialSession, ErrCredentialDelivery
	}
	// A disconnected caller does not erase an observed worker acknowledgement.
	// This bounded transaction records a fact, not renewed caller authority.
	recordCtx, recordCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer recordCancel()
	tx, err := a.conn.BeginTx(recordCtx, nil)
	if err != nil {
		return target.RunCredentialSession, ErrCredentialDelivery
	}
	defer db.Rollback(tx)
	if err = db.RecordRunCredentialReady(recordCtx, tx, target.RunID, target.Capture); err != nil {
		return target.RunCredentialSession, ErrCredentialDelivery
	}
	if err = tx.Commit(); err != nil {
		return target.RunCredentialSession, ErrCredentialDelivery
	}
	target.Status = "ready"
	return target.RunCredentialSession, nil
}
