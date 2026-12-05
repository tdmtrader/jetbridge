package exec_test

import (
	"context"
	"errors"
	"fmt"

	"code.cloudfoundry.org/lager/v3"
	. "github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/hashicorp/go-multierror"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A build is rerun for an interruption only when nothing else ended it.
var _ = Describe("EndedByInterruption", func() {
	spot1 := runtime.Interruption{Reason: runtime.InterruptionPreempted, Pod: "task-abc", Node: "spot-1", CommandStarted: true}
	spot2 := runtime.Interruption{Reason: runtime.InterruptionNodeLost, Pod: "get-def", Node: "spot-2"}

	lost := func(interruption runtime.Interruption) error {
		return fmt.Errorf("run task: %w", runtime.NewInterruptionError(interruption, errors.New("pod interrupted")))
	}

	// spent is the error of a step whose repeats were all interrupted.
	spent := func() error {
		step := &scriptedStep{RunStub: func(context.Context, RunState) (bool, error) { return false, lost(spot1) }}
		delegates := buildStepDelegateFactory(func(RunState) BuildStepDelegate { return unannouncedRepeats{} })
		_, err := RepeatInterrupted(step, "task", delegates).Run(context.Background(), nil)
		var ended *InterruptedStepError
		Expect(errors.As(err, &ended)).To(BeTrue())
		return err
	}

	It("is not so for no error, or an error that is not an interruption", func() {
		_, ok := EndedByInterruption(nil)
		Expect(ok).To(BeFalse())
		_, ok = EndedByInterruption(errors.New("nope"))
		Expect(ok).To(BeFalse())
		_, ok = EndedByInterruption(context.Canceled)
		Expect(ok).To(BeFalse())
	})

	It("is so for an interruption, however it is wrapped, and says which", func() {
		interruption, ok := EndedByInterruption(fmt.Errorf("step: %w", lost(spot1)))
		Expect(ok).To(BeTrue())
		Expect(interruption).To(Equal(spot1))
	})

	It("is so for a step whose repeats are spent, whatever cause the last repeat carries", func() {
		interruption, ok := EndedByInterruption(fmt.Errorf("step: %w", spent()))
		Expect(ok).To(BeTrue())
		Expect(interruption).To(Equal(spot1))
	})

	It("is so when every step that errored was interrupted, and names the one the build's error says", func() {
		var all error
		all = multierror.Append(all, lost(spot1))
		all = multierror.Append(all, lost(spot2))
		interruption, ok := EndedByInterruption(all)
		Expect(ok).To(BeTrue())
		Expect(interruption).To(Equal(spot1))

		// A step whose repeats are spent is what the build says first
		// (InterruptionMessage).
		interruption, ok = EndedByInterruption(errors.Join(lost(spot2), spent()))
		Expect(ok).To(BeTrue())
		Expect(interruption).To(Equal(spot1))
	})

	// A repeat refused because the earlier run could not be shown dead: the
	// build ended by the interruption, and must not be run beside it.
	Describe("InterruptedRunMayBeAlive", func() {
		refused := func(why error) error {
			runs := 0
			step := &scriptedStep{RunStub: func(context.Context, RunState) (bool, error) {
				runs++
				if runs == 1 {
					return false, lost(spot1)
				}
				return false, fmt.Errorf("find or create container: %w", why)
			}}
			delegates := buildStepDelegateFactory(func(RunState) BuildStepDelegate { return unannouncedRepeats{} })
			_, err := RepeatInterrupted(step, "put", delegates).Run(context.Background(), nil)
			return err
		}

		It("is so for a step whose repeat was refused beside a pod that had not ended", func() {
			err := refused(fmt.Errorf("%w: %w: pod put-abc of the earlier run has not ended",
				runtime.ErrRepeatNotStarted, runtime.ErrEarlierRunMayBeAlive))
			_, ended := EndedByInterruption(err)
			Expect(ended).To(BeTrue())
			Expect(InterruptedRunMayBeAlive(err)).To(BeTrue())

			var beside error
			beside = multierror.Append(beside, lost(spot2))
			beside = multierror.Append(beside, err)
			Expect(InterruptedRunMayBeAlive(beside)).To(BeTrue())
		})

		It("is not so for a repeat no node could take, spent repeats or a bare interruption", func() {
			Expect(InterruptedRunMayBeAlive(refused(fmt.Errorf("%w: no node can take it", runtime.ErrRepeatNotStarted)))).To(BeFalse())
			Expect(InterruptedRunMayBeAlive(spent())).To(BeFalse())
			Expect(InterruptedRunMayBeAlive(lost(spot1))).To(BeFalse())
		})
	})

	It("is not so when another step errored for another reason", func() {
		var mixed error
		mixed = multierror.Append(mixed, lost(spot1))
		mixed = multierror.Append(mixed, errors.New("nope"))
		_, ok := EndedByInterruption(mixed)
		Expect(ok).To(BeFalse())

		_, ok = EndedByInterruption(errors.Join(errors.New("nope"), lost(spot1)))
		Expect(ok).To(BeFalse())

		// A hook that errored after the interrupted step is such a reason.
		var nested error
		nested = multierror.Append(nested, fmt.Errorf("ensure: %w", mixed))
		_, ok = EndedByInterruption(nested)
		Expect(ok).To(BeFalse())
	})
})

// unannouncedRepeats is a delegate of a step whose repeats nobody reads.
type unannouncedRepeats struct{ BuildStepDelegate }

func (unannouncedRepeats) PreparingRepeat(lager.Logger, runtime.Interruption, int, int) {}
func (unannouncedRepeats) RepeatingInterrupted(lager.Logger, int, int)                  {}
