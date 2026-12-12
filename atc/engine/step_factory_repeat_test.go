package engine

import (
	"testing"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/exec"
)

// Which steps are run again in place after an interruption is decided where
// the steps are made. A task, a get, a put and a check are. No step of a
// Run's build is: its lost exact execution keeps the outcome its node
// recorded, or stays unresolved, for the Run to repeat (ADR-0015, ADR-0020). And no step of a job that says
// `repeat_on_node_loss: false` is.

type repeatTestBuild struct {
	db.Build
	runJobName string
}

func (b repeatTestBuild) RunJobName() string { return b.runJobName }

func repeatsInterruptions(t *testing.T, step exec.Step) bool {
	t.Helper()
	logged, ok := step.(exec.LogErrorStep)
	if !ok {
		t.Fatalf("expected the step's errors to be logged outermost, got %T", step)
	}
	_, repeats := logged.Step.(exec.RepeatInterruptedStep)
	return repeats
}

// turnsRepeatsOff is whether the step is made so that neither it nor a step
// it runs inside itself is run again after an interruption.
func turnsRepeatsOff(t *testing.T, step exec.Step) bool {
	t.Helper()
	logged, ok := step.(exec.LogErrorStep)
	if !ok {
		t.Fatalf("expected the step's errors to be logged outermost, got %T", step)
	}
	_, off := logged.Step.(exec.WithoutInterruptionRepeatsStep)
	return off
}

func TestWhichStepsAreRunAgainAfterAnInterruption(t *testing.T) {
	factory := &coreStepFactory{}
	jobBuild := DelegateFactory{build: repeatTestBuild{}}
	runBuild := DelegateFactory{build: repeatTestBuild{runJobName: "unit"}}

	task := atc.Plan{ID: "task", Task: &atc.TaskPlan{Name: "unit"}}
	get := atc.Plan{ID: "get", Get: &atc.GetPlan{Name: "repo"}}
	check := atc.Plan{ID: "check", Check: &atc.CheckPlan{Name: "repo"}}
	put := atc.Plan{ID: "put", Put: &atc.PutPlan{Name: "image"}}

	if !repeatsInterruptions(t, factory.TaskStep(task, exec.StepMetadata{}, db.ContainerMetadata{}, jobBuild)) {
		t.Error("a task interrupted by the loss of its pod is not run again")
	}
	if !repeatsInterruptions(t, factory.GetStep(get, exec.StepMetadata{}, db.ContainerMetadata{}, jobBuild)) {
		t.Error("a get interrupted by the loss of its pod is not run again")
	}
	// A check runs its own command again (exec.CheckStep, check_step_test.go):
	// a step around it would run it again from the top, where the interval
	// gate would find a check that just ended and run nothing.
	if repeatsInterruptions(t, factory.CheckStep(check, exec.StepMetadata{}, db.ContainerMetadata{}, jobBuild)) {
		t.Error("a check is wrapped in a step that runs it again from the top")
	}
	if turnsRepeatsOff(t, factory.CheckStep(check, exec.StepMetadata{}, db.ContainerMetadata{}, jobBuild)) {
		t.Error("a check of a job's build is told not to run its command again")
	}
	if !repeatsInterruptions(t, factory.PutStep(put, exec.StepMetadata{}, db.ContainerMetadata{}, jobBuild)) {
		t.Error("a put interrupted by the loss of its pod is not run again")
	}

	// A Run's build: nothing of it is run again in place.
	if repeatsInterruptions(t, factory.TaskStep(task, exec.StepMetadata{}, db.ContainerMetadata{}, runBuild)) {
		t.Error("a task of a Run's build would be run again in place")
	}
	if repeatsInterruptions(t, factory.GetStep(get, exec.StepMetadata{}, db.ContainerMetadata{}, runBuild)) {
		t.Error("a get of a Run's build would be run again in place")
	}
	if !turnsRepeatsOff(t, factory.CheckStep(check, exec.StepMetadata{}, db.ContainerMetadata{}, runBuild)) {
		t.Error("a check of a Run's build would be run again in place")
	}
	if repeatsInterruptions(t, factory.PutStep(put, exec.StepMetadata{}, db.ContainerMetadata{}, runBuild)) {
		t.Error("a put of a Run's build would be run again in place")
	}

	// A task that declares itself a Run task, whatever build carries it.
	for name, plan := range map[string]atc.TaskPlan{
		"a task id":    {Name: "unit", TaskID: "t1"},
		"a run result": {Name: "unit", RunResult: &atc.RunResult{}},
		"a run input":  {Name: "unit", RunInputs: []atc.RunInput{{}}},
	} {
		runTask := atc.Plan{ID: "task", Task: &plan}
		if repeatsInterruptions(t, factory.TaskStep(runTask, exec.StepMetadata{}, db.ContainerMetadata{}, jobBuild)) {
			t.Errorf("a task with %s would be run again in place", name)
		}
	}
}

// A job that says `repeat_on_node_loss: false` has that carried on each task,
// get and put of its build's plan. Those steps are made so that an
// interruption ends them, and ends any step they run inside themselves.
func TestAJobThatTurnedRepeatsOffHasNoStepRunAgain(t *testing.T) {
	factory := &coreStepFactory{}
	jobBuild := DelegateFactory{build: repeatTestBuild{}}

	task := atc.Plan{ID: "task", Task: &atc.TaskPlan{Name: "unit", NoRepeatOnNodeLoss: true}}
	get := atc.Plan{ID: "get", Get: &atc.GetPlan{Name: "repo", NoRepeatOnNodeLoss: true}}
	put := atc.Plan{ID: "put", Put: &atc.PutPlan{Name: "image", NoRepeatOnNodeLoss: true}}

	for name, step := range map[string]exec.Step{
		"task": factory.TaskStep(task, exec.StepMetadata{}, db.ContainerMetadata{}, jobBuild),
		"get":  factory.GetStep(get, exec.StepMetadata{}, db.ContainerMetadata{}, jobBuild),
		"put":  factory.PutStep(put, exec.StepMetadata{}, db.ContainerMetadata{}, jobBuild),
	} {
		if !turnsRepeatsOff(t, step) {
			t.Errorf("a %s of a job with repeat_on_node_loss: false would be run again in place", name)
		}
	}

	on := atc.Plan{ID: "task", Task: &atc.TaskPlan{Name: "unit"}}
	if turnsRepeatsOff(t, factory.TaskStep(on, exec.StepMetadata{}, db.ContainerMetadata{}, jobBuild)) {
		t.Error("a task of a job that did not turn repeats off is not run again")
	}
}
