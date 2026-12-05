package engine

import (
	"testing"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/exec"
)

// Which steps are run again in place after an interruption is decided where
// the steps are made. A task, a get and a check are; a put never is, and
// neither is any step of a Run's build, whose lost exact execution stays
// unresolved for the Run to repeat (ADR-0015, ADR-0006).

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
	if !repeatsInterruptions(t, factory.CheckStep(check, exec.StepMetadata{}, db.ContainerMetadata{}, jobBuild)) {
		t.Error("a check interrupted by the loss of its pod is not run again")
	}
	if repeatsInterruptions(t, factory.PutStep(put, exec.StepMetadata{}, db.ContainerMetadata{}, jobBuild)) {
		t.Error("a put would be run again in place; its side effects must not happen twice")
	}

	// A Run's build: nothing of it is run again in place.
	if repeatsInterruptions(t, factory.TaskStep(task, exec.StepMetadata{}, db.ContainerMetadata{}, runBuild)) {
		t.Error("a task of a Run's build would be run again in place")
	}
	if repeatsInterruptions(t, factory.GetStep(get, exec.StepMetadata{}, db.ContainerMetadata{}, runBuild)) {
		t.Error("a get of a Run's build would be run again in place")
	}
	if repeatsInterruptions(t, factory.CheckStep(check, exec.StepMetadata{}, db.ContainerMetadata{}, runBuild)) {
		t.Error("a check of a Run's build would be run again in place")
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
