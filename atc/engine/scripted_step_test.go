package engine_test

import (
	"context"
	"sync"

	"github.com/concourse/concourse/atc/exec"
)

// scriptedStep is a Step whose behavior the spec writes itself. The engine runs
// a build's step on its own goroutine, so the record of those calls is guarded.
type scriptedStep struct {
	RunStub func(context.Context, exec.RunState) (bool, error)

	mu   sync.Mutex
	runs []scriptedStepRun
}

type scriptedStepRun struct {
	ctx   context.Context
	state exec.RunState
}

func (s *scriptedStep) Run(ctx context.Context, state exec.RunState) (bool, error) {
	s.mu.Lock()
	s.runs = append(s.runs, scriptedStepRun{ctx: ctx, state: state})
	s.mu.Unlock()

	if s.RunStub == nil {
		return false, nil
	}
	return s.RunStub(ctx, state)
}

func (s *scriptedStep) RunReturns(ok bool, err error) {
	s.RunStub = func(context.Context, exec.RunState) (bool, error) {
		return ok, err
	}
}

func (s *scriptedStep) RunArgsForCall(i int) (context.Context, exec.RunState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs[i].ctx, s.runs[i].state
}

func (s *scriptedStep) RunCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.runs)
}

// scriptedStepPods is the runtime's answer about a build's pods: the handles
// of the pods that are not known dead, or the error the listing failed with.
type scriptedStepPods struct {
	live  func() []string
	fails error

	mu    sync.Mutex
	asked []int
}

func (s *scriptedStepPods) NotKnownDead(_ context.Context, buildID int, asked func(handle string) (bool, error)) (string, error) {
	s.mu.Lock()
	s.asked = append(s.asked, buildID)
	s.mu.Unlock()

	if s.fails != nil {
		return "", s.fails
	}
	if s.live == nil {
		return "", nil
	}
	for _, handle := range s.live() {
		ask, err := asked(handle)
		if err != nil {
			return "", err
		}
		if ask {
			return "pod of-" + handle, nil
		}
	}
	return "", nil
}

// builds is the build each question was about, in order.
func (s *scriptedStepPods) builds() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int{}, s.asked...)
}
