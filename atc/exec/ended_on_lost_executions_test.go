package exec_test

import (
	"errors"
	"fmt"

	"github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/hashicorp/go-multierror"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Which build errors have nothing but lost executions as their causes
// (ADR-0017): the build the web finishes by an interruption once it has
// closed its executions as lost.
var _ = Describe("A build that ended on lost executions", func() {
	unresolved := fmt.Errorf("running the task: %w", fmt.Errorf("%w: %w: the pod is gone",
		runtime.ErrExactOutcomeUnresolved, errors.New("no launcher record")))
	interrupted := fmt.Errorf("get: %w", runtime.NewInterruptionError(runtime.Interruption{Reason: runtime.InterruptionPreempted}, nil))

	It("is one whose only cause is an unresolved exact outcome, whatever detail it carries beside it", func() {
		Expect(exec.EndedOnLostExecutions(unresolved)).To(BeTrue())
		Expect(exec.EndedOnLostExecutions(runtime.ErrExactOutcomeUnresolved)).To(BeTrue())
	})

	It("is one whose causes are unresolved outcomes and interruptions", func() {
		Expect(exec.EndedOnLostExecutions(errors.Join(unresolved, interrupted))).To(BeTrue())
		Expect(exec.EndedOnLostExecutions(multierror.Append(unresolved, interrupted))).To(BeTrue())
	})

	It("is not one that also errored for a reason of its own", func() {
		Expect(exec.EndedOnLostExecutions(errors.Join(unresolved, errors.New("nope")))).To(BeFalse())
		Expect(exec.EndedOnLostExecutions(multierror.Append(unresolved, errors.New("nope")))).To(BeFalse())
		Expect(exec.EndedOnLostExecutions(errors.New("nope"))).To(BeFalse())
	})

	It("is not a build that did not error", func() {
		Expect(exec.EndedOnLostExecutions(nil)).To(BeFalse())
	})
})
