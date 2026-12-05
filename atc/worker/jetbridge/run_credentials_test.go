package jetbridge

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"runtime"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

const (
	podA = types.UID("uid-pod-a")
	podB = types.UID("uid-pod-b")
)

// canaryCredential is a credential no log line, error or object may hold.
var canaryCredential = []byte(`{"tokens":{"refresh":"CANARY-7f3e9a-owner-credential"}}`)

func bounded(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// offered is the store's own copy of an open offer's bytes, read under its
// lock: what a test watches to see the bytes zeroed.
func offered(s *RunCredentials, offer *runCredentialOffer) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return offer.offer.credential
}

func zeroed(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func mustOffer(t *testing.T, s *RunCredentials, pod types.UID, runID int) *runCredentialOffer {
	t.Helper()
	offer, err := s.offer(pod, runID, canaryCredential)
	if err != nil {
		t.Fatal(err)
	}
	return offer
}

func TestAnOfferedRunCredentialIsTakenByItsPodInEitherOrder(t *testing.T) {
	t.Run("the offer is there when the pod asks", func(t *testing.T) {
		s := NewRunCredentials()
		offer := mustOffer(t, s, podA, 7)
		defer offer.close()
		taken, err := s.take(bounded(t), podA, 7, time.Second)
		if err != nil || taken.runID != 7 || len(taken.delivery) != 32 || !bytes.Equal(taken.credential, canaryCredential) {
			t.Fatalf("the pod took %+v: %v", taken, err)
		}
	})
	t.Run("the pod is asking when the offer is made", func(t *testing.T) {
		s := NewRunCredentials()
		type answer struct {
			taken takenCredential
			err   error
		}
		answered := make(chan answer, 1)
		go func() {
			taken, err := s.take(bounded(t), podA, 7, 5*time.Second)
			answered <- answer{taken, err}
		}()
		if err := s.awaitPoll(bounded(t), podA, time.Second, 5*time.Second); err != nil {
			t.Fatalf("the pod's poll was not seen: %v", err)
		}
		offer := mustOffer(t, s, podA, 7)
		defer offer.close()
		got := <-answered
		if got.err != nil || !bytes.Equal(got.taken.credential, canaryCredential) {
			t.Fatalf("the held poll was not woken with the credential: %v", got.err)
		}
	})
	t.Run("the copy a pod takes is its own", func(t *testing.T) {
		s := NewRunCredentials()
		offer := mustOffer(t, s, podA, 7)
		taken, err := s.take(bounded(t), podA, 7, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		given := append([]byte(nil), canaryCredential...)
		clear(taken.credential)
		if !bytes.Equal(offered(s, offer), given) {
			t.Fatal("clearing a taken copy cleared the offer")
		}
		offer.close()
	})
}

func TestARunCredentialIsNeverHandedToAnotherPod(t *testing.T) {
	s := NewRunCredentials()
	offer := mustOffer(t, s, podA, 7)
	defer offer.close()
	if taken, err := s.take(bounded(t), podB, 7, 50*time.Millisecond); !errors.Is(err, errNoCredentialOffer) || taken.credential != nil {
		t.Fatalf("another pod's poll was answered %v", err)
	}
	// And its acknowledgement, even naming the delivery, reaches nothing.
	taken, err := s.take(bounded(t), podA, 7, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.acknowledge(bounded(t), podB, 7, taken.delivery, 50*time.Millisecond); !errors.Is(err, errNoSuchDelivery) {
		t.Fatalf("another pod acknowledged the delivery: %v", err)
	}
	if err := offer.settle(nil); !errors.Is(err, errCredentialOfferWithdrawn) {
		t.Fatalf("an offer only another pod acknowledged settled %v", err)
	}
}

func TestAPodHasOneOpenRunCredentialOffer(t *testing.T) {
	s := NewRunCredentials()
	first := mustOffer(t, s, podA, 7)
	if _, err := s.offer(podA, 7, canaryCredential); !errors.Is(err, errCredentialOfferOpen) {
		t.Fatalf("a second offer was made: %v", err)
	}
	if _, err := s.offer(podB, 8, canaryCredential); err != nil {
		t.Fatalf("another pod's offer was refused: %v", err)
	}
	first.close()
	second := mustOffer(t, s, podA, 9)
	defer second.close()
	if taken, err := s.take(bounded(t), podA, 9, time.Second); err != nil || taken.runID != 9 {
		t.Fatalf("the offer after a closed one: %+v %v", taken, err)
	}
	for _, bad := range []struct {
		pod        types.UID
		run        int
		credential []byte
	}{{"", 7, canaryCredential}, {podA, 0, canaryCredential}, {podA, 7, nil}} {
		if _, err := s.offer(bad.pod, bad.run, bad.credential); err == nil {
			t.Errorf("an offer of %+v was made", bad)
		}
	}
}

func TestAPollForAnotherRunFailsTheOffer(t *testing.T) {
	s := NewRunCredentials()
	offer := mustOffer(t, s, podA, 7)
	held := offered(s, offer)
	if taken, err := s.take(bounded(t), podA, 8, time.Second); !errors.Is(err, errCredentialRunMismatch) || taken.credential != nil {
		t.Fatalf("a poll for another Run was answered %v", err)
	}
	if err := offer.awaitAcknowledgement(bounded(t)); !errors.Is(err, errCredentialRunMismatch) {
		t.Fatalf("the delivery was told %v", err)
	}
	if !zeroed(held) || offered(s, offer) != nil {
		t.Fatal("a failed offer kept its bytes")
	}
	if _, err := s.take(bounded(t), podA, 7, 50*time.Millisecond); !errors.Is(err, errCredentialOfferClosed) {
		t.Fatalf("the right Run, after the failure, was answered %v", err)
	}
}

func TestAPodMayTakeItsOfferAgainUntilItAcknowledgesIt(t *testing.T) {
	s := NewRunCredentials()
	offer := mustOffer(t, s, podA, 7)
	first, err := s.take(bounded(t), podA, 7, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.take(bounded(t), podA, 7, time.Second)
	if err != nil || again.delivery != first.delivery || !bytes.Equal(again.credential, canaryCredential) {
		t.Fatalf("the same pod's second take: %v", err)
	}

	acknowledged := make(chan error, 1)
	go func() { acknowledged <- s.acknowledge(bounded(t), podA, 7, first.delivery, 5*time.Second) }()
	if err := offer.awaitAcknowledgement(bounded(t)); err != nil {
		t.Fatal(err)
	}
	// Acknowledged, not yet settled: the credential is not handed out again.
	if _, err := s.take(bounded(t), podA, 7, 50*time.Millisecond); !errors.Is(err, errCredentialOfferClosed) {
		t.Fatalf("an acknowledged offer was taken again: %v", err)
	}
	if err := offer.settle(nil); err != nil {
		t.Fatal(err)
	}
	if err := <-acknowledged; err != nil {
		t.Fatalf("the acknowledgement was answered %v", err)
	}
	if _, err := s.take(bounded(t), podA, 7, 50*time.Millisecond); !errors.Is(err, errCredentialOfferClosed) {
		t.Fatalf("a settled offer was taken again: %v", err)
	}
}

func TestAnAcknowledgementIsAnsweredTheDeliverysVerdict(t *testing.T) {
	taking := func(t *testing.T) (*RunCredentials, *runCredentialOffer, string) {
		s := NewRunCredentials()
		offer := mustOffer(t, s, podA, 7)
		taken, err := s.take(bounded(t), podA, 7, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return s, offer, taken.delivery
	}
	t.Run("confirmed, and repeatable against the tombstone", func(t *testing.T) {
		s, offer, delivery := taking(t)
		held := offered(s, offer)
		answered := make(chan error, 1)
		go func() { answered <- s.acknowledge(bounded(t), podA, 7, delivery, 5*time.Second) }()
		if err := offer.awaitAcknowledgement(bounded(t)); err != nil {
			t.Fatal(err)
		}
		if err := offer.settle(nil); err != nil {
			t.Fatal(err)
		}
		if err := <-answered; err != nil {
			t.Fatalf("answered %v", err)
		}
		if !zeroed(held) {
			t.Fatal("a settled offer kept its bytes")
		}
		for range 2 {
			if err := s.acknowledge(bounded(t), podA, 7, delivery, time.Second); err != nil {
				t.Fatalf("a repeated acknowledgement was answered %v", err)
			}
		}
	})
	t.Run("the settlement arrives before the acknowledgement's wait begins", func(t *testing.T) {
		s, offer, delivery := taking(t)
		// The acknowledgement is recorded, its wait times out, and the verdict
		// is settled afterwards: asking again answers it.
		if err := s.acknowledge(bounded(t), podA, 7, delivery, 0); !errors.Is(err, errCredentialVerdictPending) {
			t.Fatalf("an unsettled acknowledgement was answered %v", err)
		}
		if err := offer.awaitAcknowledgement(bounded(t)); err != nil {
			t.Fatal(err)
		}
		if err := offer.settle(nil); err != nil {
			t.Fatal(err)
		}
		if err := s.acknowledge(bounded(t), podA, 7, delivery, time.Second); err != nil {
			t.Fatalf("answered %v", err)
		}
	})
	t.Run("failed after it was acknowledged", func(t *testing.T) {
		s, offer, delivery := taking(t)
		answered := make(chan error, 1)
		go func() { answered <- s.acknowledge(bounded(t), podA, 7, delivery, 5*time.Second) }()
		if err := offer.awaitAcknowledgement(bounded(t)); err != nil {
			t.Fatal(err)
		}
		cause := errors.New("the pod was replaced")
		if err := offer.settle(cause); !errors.Is(err, cause) {
			t.Fatalf("settled %v", err)
		}
		if err := <-answered; !errors.Is(err, errCredentialDeliveryFailed) {
			t.Fatalf("answered %v", err)
		}
		if err := s.acknowledge(bounded(t), podA, 7, delivery, time.Second); !errors.Is(err, errCredentialDeliveryFailed) {
			t.Fatalf("repeated, answered %v", err)
		}
	})
	t.Run("withdrawn before it was acknowledged", func(t *testing.T) {
		s, offer, delivery := taking(t)
		offer.close()
		if err := s.acknowledge(bounded(t), podA, 7, delivery, time.Second); !errors.Is(err, errCredentialOfferWithdrawn) {
			t.Fatalf("answered %v", err)
		}
		// A late acknowledgement never turns a withdrawn offer into a ready one.
		if err := offer.settle(nil); !errors.Is(err, errCredentialOfferWithdrawn) {
			t.Fatalf("a withdrawn offer settled %v", err)
		}
	})
	t.Run("naming no delivery", func(t *testing.T) {
		s, offer, _ := taking(t)
		defer offer.close()
		if err := s.acknowledge(bounded(t), podA, 7, "00000000000000000000000000000000", time.Second); !errors.Is(err, errNoSuchDelivery) {
			t.Fatalf("answered %v", err)
		}
		if err := s.acknowledge(bounded(t), types.UID("uid-unknown"), 7, "", time.Second); !errors.Is(err, errNoSuchDelivery) {
			t.Fatalf("an unknown pod was answered %v", err)
		}
		// Naming nothing acknowledged nothing.
		if err := offer.settle(nil); !errors.Is(err, errCredentialOfferWithdrawn) {
			t.Fatalf("settled %v", err)
		}
	})
	t.Run("naming another Run", func(t *testing.T) {
		s, offer, delivery := taking(t)
		held := offered(s, offer)
		if err := s.acknowledge(bounded(t), podA, 8, delivery, time.Second); !errors.Is(err, errCredentialDeliveryFailed) {
			t.Fatalf("answered %v", err)
		}
		if err := offer.awaitAcknowledgement(bounded(t)); !errors.Is(err, errCredentialRunMismatch) {
			t.Fatalf("the delivery was told %v", err)
		}
		if !zeroed(held) {
			t.Fatal("the failed offer kept its bytes")
		}
	})
	t.Run("naming another Run after it was confirmed", func(t *testing.T) {
		s, offer, delivery := taking(t)
		go func() { _ = s.acknowledge(bounded(t), podA, 7, delivery, 5*time.Second) }()
		if err := offer.awaitAcknowledgement(bounded(t)); err != nil {
			t.Fatal(err)
		}
		if err := offer.settle(nil); err != nil {
			t.Fatal(err)
		}
		if err := s.acknowledge(bounded(t), podA, 8, delivery, time.Second); !errors.Is(err, errCredentialDeliveryFailed) {
			t.Fatalf("another Run was answered %v", err)
		}
	})
}

func TestADeliveryWaitsOnlyAsLongAsItsContext(t *testing.T) {
	s := NewRunCredentials()
	offer := mustOffer(t, s, podA, 7)
	held := offered(s, offer)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := offer.awaitAcknowledgement(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("an unacknowledged offer answered %v", err)
	}
	offer.close()
	offer.close()
	if !zeroed(held) || offered(s, offer) != nil {
		t.Fatal("a withdrawn offer kept its bytes")
	}
}

func TestADeliveryWaitsForItsPodToAsk(t *testing.T) {
	t.Run("a pod that asked recently is known at once", func(t *testing.T) {
		s := NewRunCredentials()
		_, _ = s.take(bounded(t), podA, 7, 0)
		if err := s.awaitPoll(bounded(t), podA, time.Second, 0); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a poll that is too old does not count", func(t *testing.T) {
		s := NewRunCredentials()
		now := time.Now()
		s.now = func() time.Time { return now }
		_, _ = s.take(bounded(t), podA, 7, 0)
		now = now.Add(11 * time.Second)
		if err := s.awaitPoll(bounded(t), podA, 10*time.Second, 20*time.Millisecond); !errors.Is(err, errPodNeverAsked) {
			t.Fatalf("an old poll answered %v", err)
		}
	})
	t.Run("another pod's poll does not count", func(t *testing.T) {
		s := NewRunCredentials()
		_, _ = s.take(bounded(t), podB, 7, 0)
		if err := s.awaitPoll(bounded(t), podA, time.Second, 20*time.Millisecond); !errors.Is(err, errPodNeverAsked) {
			t.Fatalf("answered %v", err)
		}
	})
	t.Run("a poll that arrives during the wait ends it", func(t *testing.T) {
		s := NewRunCredentials()
		seen := make(chan error, 1)
		go func() { seen <- s.awaitPoll(bounded(t), podA, time.Second, 5*time.Second) }()
		time.Sleep(10 * time.Millisecond)
		_, _ = s.take(bounded(t), podA, 7, 0)
		if err := <-seen; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("the context ends the wait", func(t *testing.T) {
		s := NewRunCredentials()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := s.awaitPoll(ctx, podA, time.Second, 5*time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("answered %v", err)
		}
	})
}

func TestAClosedOfferIsRememberedForAMinuteWithoutItsBytes(t *testing.T) {
	s := NewRunCredentials()
	now := time.Now()
	s.now = func() time.Time { return now }
	offer := mustOffer(t, s, podA, 7)
	taken, err := s.take(bounded(t), podA, 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	offer.close()

	now = now.Add(runCredentialTombstone - time.Second)
	if _, err := s.take(bounded(t), podA, 7, 0); !errors.Is(err, errCredentialOfferClosed) {
		t.Fatalf("within the tombstone a poll was answered %v", err)
	}
	if err := s.acknowledge(bounded(t), podA, 7, taken.delivery, 0); !errors.Is(err, errCredentialOfferWithdrawn) {
		t.Fatalf("within the tombstone an acknowledgement was answered %v", err)
	}
	now = now.Add(2 * time.Second)
	if err := s.acknowledge(bounded(t), podA, 7, taken.delivery, 0); !errors.Is(err, errNoSuchDelivery) {
		t.Fatalf("after the tombstone an acknowledgement was answered %v", err)
	}
	if _, err := s.take(bounded(t), podA, 7, 0); !errors.Is(err, errNoCredentialOffer) {
		t.Fatalf("after the tombstone a poll was answered %v", err)
	}
}

func TestIdlePodsAreForgottenAndPodsWithAnOpenOfferAreNot(t *testing.T) {
	s := NewRunCredentials()
	now := time.Now()
	s.now = func() time.Time { return now }
	known := func() int {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.pods)
	}
	_, _ = s.take(bounded(t), podA, 7, 0)
	offer := mustOffer(t, s, podB, 8)
	closed, _ := s.offer(types.UID("uid-pod-c"), 9, canaryCredential)
	closed.close()
	if known() != 3 {
		t.Fatalf("%d pods known", known())
	}

	// A delivery waiting on a pod through the sweep that forgets the pod is
	// not stranded on the forgotten rendezvous: the pod's next poll reaches it.
	waiter := types.UID("uid-pod-w")
	waited := make(chan error, 1)
	go func() { waited <- s.awaitPoll(bounded(t), waiter, time.Hour, 5*time.Second) }()
	for known() != 4 {
		time.Sleep(time.Millisecond)
	}

	now = now.Add(runCredentialIdle + time.Second)
	_, _ = s.take(bounded(t), types.UID("uid-pod-d"), 1, 0)
	s.mu.Lock()
	_, keptAsked := s.pods[podA]
	_, keptOffer := s.pods[podB]
	_, keptClosed := s.pods[types.UID("uid-pod-c")]
	s.mu.Unlock()
	if keptAsked || !keptOffer || keptClosed {
		t.Fatalf("after the idle time: the pod that only asked kept %v, the open offer's pod kept %v, the closed offer's pod kept %v",
			keptAsked, keptOffer, keptClosed)
	}
	if taken, err := s.take(bounded(t), podB, 8, 0); err != nil || !bytes.Equal(taken.credential, canaryCredential) {
		t.Fatalf("the open offer did not outlast the sweep: %v", err)
	}
	_, _ = s.take(bounded(t), waiter, 1, 0)
	offer.close()
	if err := <-waited; err != nil {
		t.Fatalf("the waiter on a forgotten pod: %v", err)
	}
}

// Close is the web shutting down: every open offer is zeroed, every waiter of
// every kind is released at once, and nothing is offered or taken afterwards.
func TestClosingTheStoreReleasesEveryWaiterAndZeroesEveryOffer(t *testing.T) {
	before := runtime.NumGoroutine()
	s := NewRunCredentials()
	unacknowledged := mustOffer(t, s, podA, 7)
	acknowledged := mustOffer(t, s, podB, 8)
	taken, err := s.take(bounded(t), podB, 8, 0)
	if err != nil {
		t.Fatal(err)
	}
	heldA, heldB := offered(s, unacknowledged), offered(s, acknowledged)

	hour := context.Background()
	results := make(chan error, 5)
	var waiting sync.WaitGroup
	wait := func(f func() error) {
		waiting.Add(1)
		go func() {
			defer waiting.Done()
			results <- f()
		}()
	}
	wait(func() error { return unacknowledged.awaitAcknowledgement(hour) })
	wait(func() error { return s.acknowledge(hour, podB, 8, taken.delivery, time.Hour) })
	wait(func() error { _, err := s.take(hour, types.UID("uid-pod-c"), 9, time.Hour); return err })
	wait(func() error { return s.awaitPoll(hour, types.UID("uid-pod-d"), time.Second, time.Hour) })
	if err := acknowledged.awaitAcknowledgement(bounded(t)); err != nil {
		t.Fatal(err)
	}
	wait(func() error { _, err := s.take(hour, podA, 99, time.Hour); return err })
	time.Sleep(20 * time.Millisecond)

	s.Close()
	s.Close()
	released := make(chan struct{})
	go func() { waiting.Wait(); close(released) }()
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("a waiter outlived the store's Close")
	}
	close(results)
	for err := range results {
		if err == nil {
			t.Error("a waiter was released as if it had succeeded")
		}
	}
	if !zeroed(heldA) || !zeroed(heldB) {
		t.Fatal("a closed store kept an offer's bytes")
	}
	// The delivery that was acknowledged is not told it succeeded.
	if err := acknowledged.settle(nil); err == nil {
		t.Fatal("an offer the closing store failed settled as ready")
	}
	if _, err := s.offer(podA, 7, canaryCredential); !errors.Is(err, errRunCredentialsClosed) {
		t.Fatalf("a closed store took an offer: %v", err)
	}
	if _, err := s.take(bounded(t), podA, 7, time.Second); !errors.Is(err, errRunCredentialsClosed) {
		t.Fatalf("a closed store answered a poll %v", err)
	}
	if err := s.awaitPoll(bounded(t), podA, time.Second, time.Second); !errors.Is(err, errRunCredentialsClosed) {
		t.Fatalf("a closed store awaited a poll: %v", err)
	}
	// The store itself never started a goroutine: with the waiters gone,
	// none is left.
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("%d goroutines before, %d after", before, after)
	}
}

// One delivery and one producer, started together and delayed at random, with
// the delivery sometimes giving up, the store sometimes closing and the
// delivery's check sometimes failing. Whatever the interleaving: nobody
// waits past its bound, the two sides never disagree that the handoff is
// ready, and the offer's bytes are zero once the delivery has returned.
// Run it with -count to see more interleavings.
func TestTheRendezvousHoldsUnderRandomInterleavings(t *testing.T) {
	for round := range 300 {
		random := rand.New(rand.NewSource(int64(round)))
		giveUp, closeStore, failCheck := random.Intn(5) == 0, random.Intn(7) == 0, random.Intn(4) == 0
		delays := [4]time.Duration{}
		for i := range delays {
			delays[i] = time.Duration(random.Intn(300)) * time.Microsecond
		}

		s := NewRunCredentials()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var held []byte
		var deliveryErr, producerErr error
		var both sync.WaitGroup
		both.Add(2)
		go func() { // the delivery
			defer both.Done()
			time.Sleep(delays[0])
			if err := s.awaitPoll(ctx, podA, time.Second, 2*time.Second); err != nil {
				deliveryErr = err
				return
			}
			offer, err := s.offer(podA, 7, canaryCredential)
			if err != nil {
				deliveryErr = err
				return
			}
			held = offered(s, offer)
			defer offer.close()
			waitCtx := ctx
			if giveUp {
				var stop context.CancelFunc
				waitCtx, stop = context.WithTimeout(ctx, delays[1])
				defer stop()
			}
			if err := offer.awaitAcknowledgement(waitCtx); err != nil {
				deliveryErr = err
				return
			}
			time.Sleep(delays[2])
			var verdict error
			if failCheck {
				verdict = errors.New("the pod was replaced")
			}
			deliveryErr = offer.settle(verdict)
		}()
		go func() { // the producer
			defer both.Done()
			var taken takenCredential
			for {
				var err error
				taken, err = s.take(ctx, podA, 7, 2*time.Millisecond)
				if err == nil {
					break
				}
				if !errors.Is(err, errNoCredentialOffer) {
					producerErr = err
					return
				}
			}
			clear(taken.credential)
			time.Sleep(delays[3])
			for {
				err := s.acknowledge(ctx, podA, 7, taken.delivery, 5*time.Millisecond)
				if !errors.Is(err, errCredentialVerdictPending) {
					producerErr = err
					return
				}
			}
		}()
		if closeStore {
			time.Sleep(delays[1])
			s.Close()
		}
		finished := make(chan struct{})
		go func() { both.Wait(); close(finished) }()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Fatalf("round %d: a side never returned", round)
		}
		cancel()
		if ctx.Err() == context.DeadlineExceeded {
			t.Fatalf("round %d: a side waited out the whole bound: delivery %v, producer %v", round, deliveryErr, producerErr)
		}
		if (deliveryErr == nil) != (producerErr == nil) {
			t.Fatalf("round %d (give up %v, close %v, fail %v): the delivery ended %v and the producer %v",
				round, giveUp, closeStore, failCheck, deliveryErr, producerErr)
		}
		if deliveryErr == nil && failCheck {
			t.Fatalf("round %d: a failed check was recorded as ready", round)
		}
		if !zeroed(held) {
			t.Fatalf("round %d: the offer's bytes outlived the delivery", round)
		}
	}
}
