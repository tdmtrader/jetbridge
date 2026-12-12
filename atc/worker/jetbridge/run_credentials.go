package jetbridge

// Under the job step runtime nothing is exec'd into a step pod, so a Run's
// credential cannot be pushed into its producer. The producer asks for it
// instead (the Run credential pull, ADR-0019), and RunCredentials is where the
// two meet: the web's delivery, which holds a credential it has already
// claimed for one pod, and that pod's own request for it.
//
//	the producer polls            ->  the delivery sees the pod is asking
//	the delivery offers           ->  the pod's poll takes the credential
//	the producer stages it, then acknowledges
//	the delivery checks the pod again and settles the offer
//	                              ->  the acknowledgement answers the verdict
//
// Everything is keyed by pod UID, which the caller has from a TokenReview
// (the producer's side) or from the Run's retained start (the delivery's), so
// a credential offered to one pod is never handed to another.
//
// It lives in this web's memory and nowhere else: a credential is in no
// Kubernetes object and no database row, and a web that restarts has
// forgotten every offer. It starts no goroutine. Every wait is a caller's,
// bounded by that caller's context and limit, and released when the store is
// closed. An offer's bytes are a copy this store owns, zeroed the moment the
// offer closes, on every path.

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

const (
	// runCredentialTombstone is how long a closed offer is remembered, without
	// its bytes, so the pod it was for is told what became of it rather than
	// that there never was one.
	runCredentialTombstone = time.Minute
	// runCredentialIdle is how long a pod with no offer is remembered after
	// it last asked.
	runCredentialIdle = 5 * time.Minute
	// runCredentialSweep is the least time between two passes that forget
	// expired tombstones and idle pods. A pass runs inside whichever call
	// finds one due.
	runCredentialSweep = 30 * time.Second
)

var (
	// errNoCredentialOffer is a poll that found nothing offered to its pod
	// here within its hold.
	errNoCredentialOffer = errors.New("no Run credential is offered to this pod here")
	// errCredentialRunMismatch is a pod that asked for one Run's credential
	// while another Run's was offered to it. The offer is failed.
	errCredentialRunMismatch = errors.New("the pod asked for a Run other than the one its credential is offered for")
	// errCredentialOfferClosed is a poll for an offer that is over:
	// acknowledged, settled or withdrawn.
	errCredentialOfferClosed = errors.New("this pod's Run credential offer is closed")
	// errNoSuchDelivery is an acknowledgement that names no delivery this
	// web holds for the pod.
	errNoSuchDelivery = errors.New("no such Run credential delivery for this pod here")
	// errCredentialDeliveryFailed is an acknowledged delivery the web then
	// failed: the pod was no longer the pod, or the acknowledgement named
	// another Run.
	errCredentialDeliveryFailed = errors.New("the Run credential delivery failed after it was acknowledged")
	// errCredentialOfferWithdrawn is an acknowledgement that arrived after
	// the delivery had given up.
	errCredentialOfferWithdrawn = errors.New("the Run credential offer was withdrawn before it was acknowledged")
	// errCredentialVerdictPending is an acknowledgement whose verdict was not
	// in within its limit. It is recorded; asking again waits again.
	errCredentialVerdictPending = errors.New("the Run credential delivery has no verdict yet")
	// errRunCredentialsClosed is any call after the web began shutting down.
	errRunCredentialsClosed = errors.New("this web is shutting down and holds no Run credential")
	// errCredentialOfferOpen is a second offer to a pod that has one open.
	errCredentialOfferOpen = errors.New("the pod already has a Run credential offer open")
	// errPodNeverAsked is a delivery whose pod did not ask here in time.
	errPodNeverAsked = errors.New("the pod did not ask this web for its Run credential")
)

// RunCredentials is one web's Run credential rendezvous. The zero value is
// not usable; NewRunCredentials makes one.
type RunCredentials struct {
	mu     sync.Mutex
	pods   map[types.UID]*credentialRendezvous
	closed bool
	swept  time.Time
	// now is the clock tombstones and idleness are measured on.
	now func() time.Time
}

// credentialRendezvous is what the store knows of one pod.
type credentialRendezvous struct {
	// changed is closed, and replaced, whenever something a waiter may be
	// waiting for has happened to this pod.
	changed chan struct{}
	// lastPoll is when the pod last asked; zero if it never has.
	lastPoll time.Time
	// touched is when the pod was last asked about, by either side.
	touched time.Time
	// offer is the pod's open offer, or the tombstone of its last one.
	offer *credentialOffer
}

// credentialOffer is one credential offered to one pod.
type credentialOffer struct {
	runID    int
	delivery string
	// credential is the store's own copy; nil once the offer is settled.
	credential []byte
	// acknowledged is set by the pod's acknowledgement while the offer is
	// open, and never after.
	acknowledged bool
	// settled is an offer that is over; verdict is why, nil only for an
	// acknowledged delivery the web then confirmed. settledAt starts the
	// tombstone.
	settled   bool
	verdict   error
	settledAt time.Time
}

func NewRunCredentials() *RunCredentials {
	return &RunCredentials{pods: map[types.UID]*credentialRendezvous{}, now: time.Now}
}

// Close ends every open offer, zeroing its bytes, and releases every waiter.
// Nothing is offered, taken or acknowledged afterwards. The web calls it when
// it begins to shut down, so no request waits out its limit on a web that is
// leaving.
func (s *RunCredentials) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	for _, pod := range s.pods {
		if pod.offer != nil {
			s.settleLocked(pod, pod.offer, errRunCredentialsClosed)
		}
		s.notifyLocked(pod)
	}
}

// Closed reports whether Close was called: this rendezvous serves nothing
// more, and a web that boots again makes another.
func (s *RunCredentials) Closed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// awaitPoll waits, up to limit, for pod to have asked this web within fresh.
// A pod that asked recently enough already is answered at once.
func (s *RunCredentials) awaitPoll(ctx context.Context, pod types.UID, fresh, limit time.Duration) error {
	switch s.wait(ctx, pod, limit, func(r *credentialRendezvous) bool {
		return !r.lastPoll.IsZero() && s.now().Sub(r.lastPoll) <= fresh
	}) {
	case waitDone:
		return nil
	case waitClosed:
		return errRunCredentialsClosed
	case waitCancelled:
		return ctx.Err()
	default:
		return errPodNeverAsked
	}
}

// offer makes credential available to pod's next poll for runID, and returns
// the delivery's handle on it. The bytes are copied: the caller's slice stays
// the caller's. A pod has at most one open offer.
func (s *RunCredentials) offer(pod types.UID, runID int, credential []byte) (*runCredentialOffer, error) {
	if pod == "" || runID < 1 || len(credential) == 0 {
		return nil, errors.New("a Run credential offer needs a pod, a Run and a credential")
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errRunCredentialsClosed
	}
	r := s.rendezvousLocked(pod)
	if r.offer != nil && !r.offer.settled {
		return nil, errCredentialOfferOpen
	}
	r.offer = &credentialOffer{runID: runID, delivery: hex.EncodeToString(id[:]), credential: append([]byte(nil), credential...)}
	s.notifyLocked(r)
	return &runCredentialOffer{store: s, pod: pod, offer: r.offer}, nil
}

// runCredentialOffer is the delivery's handle on the offer it made.
type runCredentialOffer struct {
	store *RunCredentials
	pod   types.UID
	offer *credentialOffer
}

// awaitAcknowledgement waits for the pod to acknowledge the delivery. It
// returns nil once it has, the reason once the offer is over without one, or
// the context's error.
func (o *runCredentialOffer) awaitAcknowledgement(ctx context.Context) error {
	var failure error
	switch o.store.waitOpen(ctx, o.pod, -1, func(*credentialRendezvous) bool {
		if o.offer.settled {
			failure = o.offer.verdict
			return true
		}
		return o.offer.acknowledged
	}) {
	case waitDone:
		return failure
	case waitCancelled:
		return ctx.Err()
	default:
		// The store was closed, which settled the offer.
		return errRunCredentialsClosed
	}
}

// settle ends the offer with the delivery's verdict and returns the verdict
// the offer ends with, which is what the pod's acknowledgement is answered.
// They differ when the offer was over already, and nil is kept only for an
// offer the pod acknowledged: readiness is never recorded for a delivery
// nobody acknowledged, or one the pod was told had failed.
func (o *runCredentialOffer) settle(verdict error) error {
	s := o.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if o.offer.settled {
		if o.offer.verdict == nil {
			return nil
		}
		return o.offer.verdict
	}
	if verdict == nil && !o.offer.acknowledged {
		verdict = errCredentialOfferWithdrawn
	}
	s.settleLocked(s.rendezvousLocked(o.pod), o.offer, verdict)
	return verdict
}

// close withdraws an offer that is still open and zeroes its bytes. It does
// nothing to an offer that is over, so a delivery defers it on every path.
func (o *runCredentialOffer) close() {
	s := o.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if !o.offer.settled {
		s.settleLocked(s.rendezvousLocked(o.pod), o.offer, errCredentialOfferWithdrawn)
	}
}

// takenCredential is one answer to a poll. credential is a copy made for this
// answer; whoever takes it clears it.
type takenCredential struct {
	runID      int
	delivery   string
	credential []byte
}

// take is pod's poll for runID's credential: it records that the pod asked,
// then waits up to hold for an offer. The same pod may take the same offer
// again until it acknowledges it (a response can be lost); an offer for
// another Run is failed, and one that is over is refused.
func (s *RunCredentials) take(ctx context.Context, pod types.UID, runID int, hold time.Duration) (takenCredential, error) {
	s.mu.Lock()
	if !s.closed {
		r := s.rendezvousLocked(pod)
		r.lastPoll = s.now()
		s.notifyLocked(r)
	}
	s.mu.Unlock()

	var taken takenCredential
	var refusal error
	switch s.wait(ctx, pod, hold, func(r *credentialRendezvous) bool {
		offer := r.offer
		switch {
		case offer == nil:
			return false
		case offer.settled || offer.acknowledged:
			refusal = errCredentialOfferClosed
		case offer.runID != runID:
			s.settleLocked(r, offer, errCredentialRunMismatch)
			refusal = errCredentialRunMismatch
		default:
			taken = takenCredential{runID: offer.runID, delivery: offer.delivery, credential: append([]byte(nil), offer.credential...)}
		}
		return true
	}) {
	case waitDone:
		return taken, refusal
	case waitClosed:
		return takenCredential{}, errRunCredentialsClosed
	default:
		return takenCredential{}, errNoCredentialOffer
	}
}

// acknowledge is pod saying it has staged the credential of delivery for
// runID. It marks the offer acknowledged, then waits up to limit for the
// delivery's verdict: nil when the delivery confirmed the pod afterwards.
// It can be repeated, against the open offer or its tombstone, and answers
// the same; a closed store still answers for the offers it settled. An
// acknowledgement naming another Run fails the offer.
func (s *RunCredentials) acknowledge(ctx context.Context, pod types.UID, runID int, delivery string, limit time.Duration) error {
	var offer *credentialOffer
	mismatched := false
	s.mu.Lock()
	if r, known := s.pods[pod]; known {
		s.expireLocked(r)
		if r.offer != nil && subtle.ConstantTimeCompare([]byte(r.offer.delivery), []byte(delivery)) == 1 {
			offer = r.offer
			switch {
			case offer.runID != runID:
				mismatched = true
				s.settleLocked(r, offer, errCredentialRunMismatch)
			case !offer.settled && !offer.acknowledged:
				offer.acknowledged = true
				s.notifyLocked(r)
			}
		}
	}
	s.mu.Unlock()
	if offer == nil {
		return errNoSuchDelivery
	}
	if mismatched {
		return errCredentialDeliveryFailed
	}

	var verdict error
	switch s.waitOpen(ctx, pod, limit, func(*credentialRendezvous) bool {
		if !offer.settled {
			return false
		}
		switch {
		case offer.verdict == nil:
		case offer.acknowledged:
			verdict = errCredentialDeliveryFailed
		default:
			verdict = errCredentialOfferWithdrawn
		}
		return true
	}) {
	case waitDone:
		return verdict
	case waitClosed:
		return errRunCredentialsClosed
	default:
		return errCredentialVerdictPending
	}
}

type waitEnd int

const (
	// waitDone is a wait whose check was met.
	waitDone waitEnd = iota
	// waitExpired is a wait whose limit ran out.
	waitExpired
	// waitCancelled is a wait whose context ended.
	waitCancelled
	// waitClosed is a wait the store's Close ended.
	waitClosed
)

// wait blocks until check reports done, the limit runs out (a negative limit
// is none), ctx ends or the store is closed. check is called with the lock
// held, on the pod's rendezvous, each time something happened to the pod; the
// lock is never held while waiting.
func (s *RunCredentials) wait(ctx context.Context, pod types.UID, limit time.Duration, check func(*credentialRendezvous) bool) waitEnd {
	return s.waitFor(ctx, pod, limit, false, check)
}

// waitOpen is wait for a caller holding an offer: the store's Close settles
// the offer, and the check, not the closing, has the last word on it.
func (s *RunCredentials) waitOpen(ctx context.Context, pod types.UID, limit time.Duration, check func(*credentialRendezvous) bool) waitEnd {
	return s.waitFor(ctx, pod, limit, true, check)
}

func (s *RunCredentials) waitFor(ctx context.Context, pod types.UID, limit time.Duration, checkWhenClosed bool, check func(*credentialRendezvous) bool) waitEnd {
	var expired <-chan time.Time
	if limit >= 0 {
		timer := time.NewTimer(limit)
		defer timer.Stop()
		expired = timer.C
	}
	for {
		s.mu.Lock()
		if s.closed && !checkWhenClosed {
			s.mu.Unlock()
			return waitClosed
		}
		r := s.rendezvousLocked(pod)
		if check(r) {
			s.mu.Unlock()
			return waitDone
		}
		if s.closed {
			s.mu.Unlock()
			return waitClosed
		}
		changed := r.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-expired:
			return waitExpired
		case <-ctx.Done():
			return waitCancelled
		}
	}
}

// rendezvousLocked is the pod's rendezvous, made if the store has none, with
// an expired tombstone forgotten. It also runs a sweep if one is due.
func (s *RunCredentials) rendezvousLocked(pod types.UID) *credentialRendezvous {
	now := s.now()
	s.sweepLocked(now)
	r, known := s.pods[pod]
	if !known {
		r = &credentialRendezvous{changed: make(chan struct{})}
		s.pods[pod] = r
	}
	r.touched = now
	s.expireLocked(r)
	return r
}

// expireLocked forgets a tombstone that has lasted its time.
func (s *RunCredentials) expireLocked(r *credentialRendezvous) {
	if r.offer != nil && r.offer.settled && s.now().Sub(r.offer.settledAt) > runCredentialTombstone {
		r.offer = nil
	}
}

// sweepLocked forgets expired tombstones and pods nobody has asked about for
// runCredentialIdle. A pod with an open offer is never forgotten. Whoever was
// waiting on a forgotten pod is woken, and starts again on a new rendezvous.
func (s *RunCredentials) sweepLocked(now time.Time) {
	if now.Sub(s.swept) < runCredentialSweep {
		return
	}
	s.swept = now
	for pod, r := range s.pods {
		s.expireLocked(r)
		if r.offer == nil && now.Sub(r.touched) > runCredentialIdle {
			close(r.changed)
			delete(s.pods, pod)
		}
	}
}

// settleLocked ends an offer: its verdict is recorded, its bytes are zeroed
// and dropped, its tombstone starts, and everyone waiting on the pod is told.
// It does nothing to an offer that is already over.
func (s *RunCredentials) settleLocked(r *credentialRendezvous, offer *credentialOffer, verdict error) {
	if offer.settled {
		return
	}
	clear(offer.credential)
	offer.credential = nil
	offer.settled, offer.verdict, offer.settledAt = true, verdict, s.now()
	s.notifyLocked(r)
}

// notifyLocked wakes everyone waiting on the pod.
func (s *RunCredentials) notifyLocked(r *credentialRendezvous) {
	close(r.changed)
	r.changed = make(chan struct{})
}
