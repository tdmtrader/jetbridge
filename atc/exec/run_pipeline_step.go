package exec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/creds"
	"github.com/concourse/concourse/atc/runs"
	"github.com/concourse/concourse/tracing"
)

// RunPipelineObserveInterval is how long a waited run_pipeline step sleeps
// between two observations of its child run. A variable so specs can shorten
// it.
var RunPipelineObserveInterval = 10 * time.Second

// runPipelineCancelTimeout bounds the cancellation a step asks for on its way
// out of an ended context, which it makes under a context of its own.
const runPipelineCancelTimeout = 10 * time.Second

// RunPipelineStep admits one run of a template pipeline on the build's own
// team and, when the plan says wait, follows it to the end.
//
// Without wait the step's whole job is to make the admission happen and to
// say, in the build's event stream, which run it got. With wait it then polls
// the child run's status until it is terminal, and succeeds only if the child
// succeeded. A child that was interrupted (atc.RunInterruption) is not the
// call's last word: another run is admitted in its place, at most
// atc.InterruptedRunReadmissions times, and the step ends with the last one
// (ADR-0017). Between polls it holds nothing: no container, no worker
// placement, no database connection -- each observation is one short call on
// the port. If the build's context ends while it waits (abort, `timeout:`,
// fail_fast) it asks for the child to be cancelled on its way out.
//
// A waited call stores the child's run id as this plan's result, which is how
// a later call's inputs name it: `inputs: {x: {from: <step>, result: r}}` is
// resolved by the planner to this plan's id, and read back here from state.
//
// Everything it needs about the calling build comes from StepMetadata, which
// the engine already filled in: the step reads no database of its own, and the
// principal it presents is assembled from those fields alone.
type RunPipelineStep struct {
	planID          atc.PlanID
	plan            atc.RunPipelinePlan
	metadata        StepMetadata
	delegateFactory RunPipelineStepDelegateFactory
	admitter        ChildRunAdmitter
}

func NewRunPipelineStep(
	planID atc.PlanID,
	plan atc.RunPipelinePlan,
	metadata StepMetadata,
	delegateFactory RunPipelineStepDelegateFactory,
	admitter ChildRunAdmitter,
) Step {
	return &RunPipelineStep{
		planID:          planID,
		plan:            plan,
		metadata:        metadata,
		delegateFactory: delegateFactory,
		admitter:        admitter,
	}
}

func (step *RunPipelineStep) Run(ctx context.Context, state RunState) (bool, error) {
	delegate := step.delegateFactory.RunPipelineStepDelegate(state)
	ctx, span := delegate.StartSpan(ctx, "run_pipeline", tracing.Attrs{
		"name": step.plan.Name,
	})

	ok, err := step.run(ctx, state, delegate)
	tracing.End(span, err)

	return ok, err
}

func (step *RunPipelineStep) run(ctx context.Context, state RunState, delegate RunPipelineStepDelegate) (bool, error) {
	logger := lagerctx.FromContext(ctx)
	logger = logger.Session("run-pipeline-step", lager.Data{
		"step-name": step.plan.Name,
		"job-id":    step.metadata.JobID,
	})

	delegate.Initializing(logger)

	// The params are resolved before anything else, and in particular before
	// the digest is taken: everything downstream -- the digest, the policy
	// check, the run header the port stores -- must see one and the same
	// statement of the call.
	//
	// Only the build's own local vars (`((.:name))`) are interpolated. Every
	// other reference travels verbatim, because the params are persisted on
	// the run header and served to anyone who can view the team: see
	// creds.RunPipelinePlan for why, and atc.RunConfig for the substitution
	// that lets `((vault/x))` resolve in the payload at build time instead.
	resolvedPlan, err := creds.NewRunPipelinePlan(state, step.plan).Evaluate()
	if err != nil {
		return false, err
	}

	stdout := delegate.Stdout()
	stderr := delegate.Stderr()

	delegate.Starting(logger)

	digest, err := runPipelineInputDigest(step.metadata.TeamName, resolvedPlan)
	if err != nil {
		return false, err
	}

	inputs, err := runPipelineInputs(state, resolvedPlan.Inputs)
	if err != nil {
		return false, err
	}

	// The build acting for itself. It is authorized for its own team and no
	// other, which is the rule set_pipeline already applies to a build
	// mutating configs, and every field of it is metadata the engine handed
	// this step.
	principal := runs.Principal{
		Build: &runs.BuildPrincipal{
			TeamName:     step.metadata.TeamName,
			PipelineName: step.metadata.PipelineName,
			JobName:      step.metadata.JobName,
			BuildName:    step.metadata.BuildName,
			BuildID:      step.metadata.BuildID,
		},
	}

	// A waited call whose child run was interrupted -- it errored because
	// step pods were lost with their nodes, and for no other reason -- admits
	// another run in its place, and waits for that one: readmission counts
	// them. Each is the same call, asked again under the next readmission,
	// and only once the run before it has been observed terminal, so one
	// child of the call runs at a time. A web that restarted runs the step
	// from the top and re-attaches to each run in turn, by the same count.
	//
	// Under `attempts:` each attempt is a call of its own, counted from zero;
	// how many runs may be admitted in place of interrupted ones is counted
	// across the attempts, for this step alone (childReadmissions).
	//
	// That count limits what the step admits, never what it is attached to
	// again. A step that would admit no further run still looks for the one
	// a web before it admitted (ChildRunRequest.ReattachOnly) and follows it:
	// a run of the call is never left unwatched because this web counted
	// otherwise. spentAll is what the step says when it finds none.
	shared := childReadmissionsOf(ctx)
	var (
		spentAll func()
		followed string
		// inPlace counts and says, once the port has answered with a run,
		// that it is one admitted in place of an interrupted one.
		inPlace func()
		// earlierSpent is what the port's record says the earlier attempts
		// of the step admitted in place of interrupted ones. The shared
		// count is this web's memory, and holds fewer when an earlier
		// attempt was cut short before it followed its runs again (a web
		// that restarted, and a step beside it that failed fast): the
		// budget is kept by whichever says more.
		earlierSpent int
	)
	// Only a call that waits is ordered among the attempts of its step: it
	// is held for an earlier attempt's child and gives way to a later one's.
	// A call that does not wait admits its child and returns, as it always
	// did, and names no other attempt's call.
	var after, before []atc.PlanID
	if step.plan.Wait {
		after, before = shared.earlier(step.planID), shared.later(step.planID)
	}
	for readmission := 0; ; readmission++ {
		admitted, err := step.admitter.AdmitChildRun(ctx, ChildRunRequest{
			BuildID: step.metadata.BuildID,
			PlanID:  step.planID,

			Template: runs.TemplateRef{
				Team:     step.metadata.TeamName,
				Pipeline: atc.PipelineRef{Name: resolvedPlan.Name},
			},
			Params:    resolvedPlan.Params,
			Inputs:    inputs,
			Principal: principal,

			InputDigest: digest,

			Readmission:  readmission,
			ReattachOnly: spentAll != nil,
			After:        after,
			Before:       before,
		})
		if err == nil && admitted.Superseded {
			// A later attempt of the step already has its run: this attempt
			// is over, and is being run again by a web that restarted.
			// Nothing is admitted for it beside that run. The step fails,
			// so that the later attempt is come to and attaches to its
			// own. `attempts:` does not always come to it: it makes no
			// further attempt when the build already says a lost run may
			// be alive, or when the pods of this attempt are not known
			// dead, and the later attempt's run is then followed by no
			// step (ADR-0017 records it as not closed).
			fmt.Fprintf(stderr, "a later attempt of this step already has its run; no run is admitted for this attempt\n")
			delegate.Finished(logger, false)

			return false, nil
		}
		if err == nil && admitted.Earlier != nil {
			// The step made this call before, in an earlier attempt, and
			// that call's run stands in the way: nothing was admitted.
			earlier := *admitted.Earlier
			if !earlier.Terminal() {
				// It is stopping: its attempt's wait was cut short. One
				// child of the step runs at a time, so this attempt waits
				// for it, for as long as the attempt itself may run, and
				// asks again.
				fmt.Fprintf(stdout, "waiting for run #%d, of an earlier attempt, to end\n", earlier.Number)
				if err := step.waitForEarlierChildRun(ctx, earlier, principal); err != nil {
					return false, err
				}
				readmission--
				continue
			}
			// It ended saying a lost run of it may be alive. Nothing is
			// admitted beside that, and the build is told.
			NoteLostRunMayBeAlive(ctx)
			why := "a lost run of it may still be running its command"
			if earlier.Interruption != nil && earlier.Interruption.NotRepeated != "" {
				why = earlier.Interruption.NotRepeated
			}
			fmt.Fprintf(stderr, "run #%d, of an earlier attempt, %s; no run is admitted beside it: %s\n",
				earlier.Number, earlier.Status, why)
			delegate.Finished(logger, false)

			return false, nil
		}
		if err == nil && spentAll != nil {
			if admitted.Absent {
				spentAll()
				delegate.Finished(logger, false)

				return false, nil
			}
			spentAll = nil
			shared.admitted(step.planID)
			fmt.Fprint(stdout, followed)
		}
		if err != nil {
			// A refusal is a fact about this pipeline's config or about the
			// template's state: the team is not the caller's, the template does
			// not exist or is not a template, it is paused or archived, the params
			// do not satisfy its declared schema, or a re-attach presented inputs
			// that have moved since the call was recorded. Retrying changes none
			// of it and the pipeline's author is the one who can, so the message
			// goes to stderr where they read it and the step fails.
			//
			// runs.IsRefusal owns that set, rather than a list here: the step
			// cannot name composition's refusal at all, and a second copy of the
			// vocabulary would go stale on the first one the port adds.
			if runs.IsRefusal(err) {
				fmt.Fprintf(stderr, "%s\n", err)
				delegate.Finished(logger, false)

				return false, nil
			}

			// Everything else is a fault, and the step errors rather than fails.
			// That is what puts it in front of exec.LogError, and what lets an
			// aborted build read as aborted: the engine's finish path tests
			// errors.Is(err, context.Canceled), which a swallowed error defeats. It is deliberately not written to stderr -- the engine
			// reports an errored step itself, and a build log is anonymously
			// readable on a public pipeline, which is no place for a driver's
			// message.
			return false, err
		}

		earlierSpent = max(earlierSpent, admitted.EarlierReadmissions)

		if inPlace != nil {
			inPlace()
			inPlace = nil
		}

		verb := "admitted"
		if admitted.Replayed {
			// A rerun of this build, or a second web node tracking it, arrives
			// here. Saying so is the difference between a log that looks like two
			// runs were started and one that shows the same run twice.
			verb = "re-attached to"
		}

		fmt.Fprintf(stdout, "%s run #%d of %s/%s\n",
			verb, admitted.Number, step.metadata.TeamName, resolvedPlan.Name)

		url := runPipelineRunURL(step.metadata, resolvedPlan.Name, admitted.Number)
		if url != "" {
			fmt.Fprintf(stdout, "%s\n", url)
		}

		if !step.plan.Wait {
			delegate.Finished(logger, true)

			return true, nil
		}

		// Stored before waiting, and on a re-attach as much as on an admission:
		// a replayed build starts with empty state, and a later call bound to
		// this one reads the run id from here. A run admitted in place of an
		// interrupted one takes the interrupted one's place here too.
		state.StoreResult(step.planID, admitted.RunID)

		child, err := step.waitForChildRun(ctx, admitted, principal, stdout, stderr)
		if err != nil {
			if runs.IsRefusal(err) {
				fmt.Fprintf(stderr, "%s\n", err)
				delegate.Finished(logger, false)

				return false, nil
			}

			return false, err
		}

		if child.Status == atc.RunStatusSucceeded {
			// A child can succeed past a step that left a lost run that may
			// be alive (a `try`, an attempt gone past, a hook). The step
			// succeeds and the build is told all the same: it is what keeps
			// the build's own Run from being admitted again beside that
			// command when another of its jobs is interrupted.
			if child.Interruption.MayBeAlive() {
				NoteLostRunMayBeAlive(ctx)
			}
			fmt.Fprintf(stdout, "run #%d succeeded\n", admitted.Number)
			delegate.Finished(logger, true)

			return true, nil
		}

		lost := child.Interruption
		switch {
		case lost.MayBeAlive():
			// A lost run of the child may still be running its command,
			// whatever ended the child. Nothing is admitted in its place,
			// and the build is told (LostRuns): the step ends failed with no
			// error to carry the word, and `attempts:` would otherwise make
			// its next attempt, a call of its own with a child of its own,
			// beside that command.
			NoteLostRunMayBeAlive(ctx)
			if lost.Interrupted() {
				fmt.Fprintf(stderr, "run #%d %s: it was lost with %s; no run is admitted in its place: %s\n",
					admitted.Number, child.Status, runLostWith(*lost), lost.NotRepeated)
			} else {
				fmt.Fprintf(stderr, "run #%d %s; no run is admitted in its place: %s\n",
					admitted.Number, child.Status, lost.NotRepeated)
			}
		case lost.Interrupted() && child.Status == atc.RunStatusErrored:
			spent := max(shared.spent(step.planID, readmission), earlierSpent+readmission)
			why := step.notReadmitted(*lost)
			if why == "" && spent < atc.InterruptedRunReadmissions {
				// Counted and said once the port has admitted it, or found
				// it: the port may hold the call for an earlier attempt's
				// run, or admit nothing because a later attempt has its own.
				number, runID, with := admitted.Number, admitted.RunID, runLostWith(*lost)
				inPlace = func() {
					shared.admitted(step.planID)
					fmt.Fprintf(stdout, "run #%d was lost with %s; admitting another run in its place (%d of %d)\n",
						number, with, spent+1, atc.InterruptedRunReadmissions)
					logger.Info("readmitting-interrupted-child-run", lager.Data{
						"run": runID, "interruption": lost, "readmission": spent + 1,
					})
				}
				continue
			}
			if why == "" {
				// The step admits no further run. One a web before this one
				// admitted in this run's place is the call's all the same,
				// and is looked for before the step ends.
				why = fmt.Sprintf("%d runs were already admitted in place of interrupted ones", spent)
				number, status, with := admitted.Number, child.Status, runLostWith(*lost)
				followed = fmt.Sprintf("run #%d was lost with %s; %s, and the run already admitted in its place is followed\n",
					number, with, why)
				spentAll = func() {
					fmt.Fprintf(stderr, "run #%d %s: it was lost with %s; no run is admitted in its place: %s\n",
						number, status, with, why)
					if url != "" {
						fmt.Fprintf(stderr, "%s\n", url)
					}
				}
				continue
			}

			// Nothing is admitted in its place, and the step is what it is
			// for any child that did not succeed: failed.
			fmt.Fprintf(stderr, "run #%d %s: it was lost with %s; no run is admitted in its place: %s\n",
				admitted.Number, child.Status, runLostWith(*lost), why)
		default:
			// The child ran and did not succeed. That is this step failing, not
			// erroring: the run's own log says why, and the URL leads to it.
			fmt.Fprintf(stderr, "run #%d %s\n", admitted.Number, child.Status)
		}
		if url != "" {
			fmt.Fprintf(stderr, "%s\n", url)
		}
		delegate.Finished(logger, false)

		return false, nil
	}
}

// notReadmitted says why no run is admitted in place of an interrupted child
// run, whatever the step has admitted so far; it is empty when nothing but
// the count of those (atc.InterruptedRunReadmissions) could keep one from
// being.
//
// None is admitted beside a lost run that may still be running its command,
// or when the child's template turned repeats off: the run says either
// itself. None is admitted by a step of a job that says
// `repeat_on_node_loss: false`.
func (step *RunPipelineStep) notReadmitted(lost atc.RunInterruption) string {
	switch {
	case lost.NotRepeated != "":
		return lost.NotRepeated
	case step.plan.NoRepeatOnNodeLoss:
		return "this build's job says repeat_on_node_loss: false"
	}
	return ""
}

// runLostWith says what a run was lost with: "node spot-1 (preempted)".
func runLostWith(lost atc.RunInterruption) string {
	what := "its pod"
	switch {
	case lost.Node != "":
		what = "node " + lost.Node
	case lost.Pod != "":
		what = "its pod " + lost.Pod
	}
	if lost.Reason == "" {
		return what
	}
	return what + " (" + lost.Reason + ")"
}

// waitForChildRun polls the child run until it is terminal and returns it as
// last observed. Each observation is one call on the port, and nothing is held
// between them.
//
// When the build's context ends first, it asks for the child to be cancelled
// and returns the context's error, which is what lets the engine read an
// aborted build as aborted.
func (step *RunPipelineStep) waitForChildRun(
	ctx context.Context,
	child ChildRun,
	principal runs.Principal,
	stdout, stderr io.Writer,
) (ChildRunStatus, error) {
	ticker := time.NewTicker(RunPipelineObserveInterval)
	defer ticker.Stop()

	for {
		status, err := step.admitter.ObserveChildRun(ctx, ChildRunObservation{
			RunID:     child.RunID,
			Principal: principal,
		})
		if err != nil {
			if ctx.Err() != nil {
				return ChildRunStatus{}, step.cancelChildRun(ctx, child, principal, stdout, stderr)
			}

			return ChildRunStatus{}, err
		}

		if status.Terminal() {
			return status, nil
		}

		select {
		case <-ctx.Done():
			return ChildRunStatus{}, step.cancelChildRun(ctx, child, principal, stdout, stderr)
		case <-ticker.C:
		}
	}
}

// waitForEarlierChildRun waits for the run of an earlier attempt's call to
// end. It returns the context's error when the attempt's own time runs out
// or its build is aborted first: nothing was admitted, and nothing is asked
// to stop, the run having been asked already.
func (step *RunPipelineStep) waitForEarlierChildRun(ctx context.Context, earlier ChildRunStatus, principal runs.Principal) error {
	ticker := time.NewTicker(RunPipelineObserveInterval)
	defer ticker.Stop()

	for {
		status, err := step.admitter.ObserveChildRun(ctx, ChildRunObservation{RunID: earlier.RunID, Principal: principal})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if status.Terminal() {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// cancelChildRun asks for the child run to stop, because the build that is
// waiting for it has been told to, and returns the build's context error.
//
// The request is made under a context of its own, since the build's has
// already ended, and bounded so a port that does not answer cannot hold the
// build open. A child that was already stopping or had already finished
// answers nil, which is as good as accepted. A failed request is written to
// stderr and does not change what the step returns: the build was aborted
// either way.
func (step *RunPipelineStep) cancelChildRun(
	ctx context.Context,
	child ChildRun,
	principal runs.Principal,
	stdout, stderr io.Writer,
) error {
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runPipelineCancelTimeout)
	defer cancel()

	fmt.Fprintf(stdout, "cancelling run #%d\n", child.Number)

	err := step.admitter.CancelChildRun(cancelCtx, ChildRunCancellation{
		RunID:     child.RunID,
		Principal: principal,
		Reason:    "parent build aborted",
	})
	if err != nil {
		// The fault goes to the web log: a build log can be read by anyone a
		// public pipeline admits, and a driver error is not theirs to see.
		lagerctx.FromContext(ctx).Error("cancel-child-run", err, lager.Data{"run": child.RunID})
		fmt.Fprintf(stderr, "failed to cancel run #%d\n", child.Number)
	}

	// The run is stopping, and nobody watches it to its end from here. It
	// is not a lost run and the build is told nothing of it; the build asks
	// after it before it finishes, for what it says of itself when it ends
	// (LostRuns.StoppedChildRuns), and a later attempt of the step waits
	// for it before it admits a run of its own (ChildRunRequest.After).
	admitter := step.admitter
	NoteStoppedChildRun(ctx, StoppedChildRun{
		RunID:  child.RunID,
		Number: child.Number,
		Observe: func(ctx context.Context) (ChildRunStatus, error) {
			return admitter.ObserveChildRun(ctx, ChildRunObservation{RunID: child.RunID, Principal: principal})
		},
	})

	return ctx.Err()
}

// runPipelineInputs binds each of the plan's inputs to the child run its
// `from` call admitted, which that call stored as its result. The planner
// only lets `from` name an earlier waited call, so a missing result means
// that guarantee broke, and the step errors rather than admit a child with an
// input silently missing.
func runPipelineInputs(state RunState, plans map[string]atc.RunPipelineInputPlan) (map[string]atc.RunInputSource, error) {
	if len(plans) == 0 {
		return nil, nil
	}

	inputs := make(map[string]atc.RunInputSource, len(plans))
	for name, input := range plans {
		var runID int
		if !state.Result(input.From, &runID) {
			return nil, fmt.Errorf("run_pipeline input %q: no run recorded for plan %s", name, input.From)
		}

		inputs[name] = atc.RunInputSource{RunID: runID, Result: input.Result}
	}

	return inputs, nil
}

// runPipelineCallDigestDomain separates this digest's inputs from any other
// use of sha256 in the tree, and versions them. A change to what the digest
// covers is a change to this string, so an old recorded digest can never
// silently compare equal to a new one computed differently.
const runPipelineCallDigestDomain = "run-pipeline-call/v1\x00"

// runPipelineDigestInputs is the sealed shape of a call, and the field order
// here is the canonical order: encoding/json emits struct fields in
// declaration order, so this struct *is* the canonicalization for the
// top-level values.
//
// Params needs no such treatment, because encoding/json sorts map keys when it
// marshals a map. That is what makes the digest independent of the order the
// author wrote the params in, or of the order the YAML decoder happened to
// hand them over in, without this file sorting anything itself.
type runPipelineDigestInputs struct {
	Team     string        `json:"team"`
	Pipeline string        `json:"pipeline"`
	Params   atc.RunParams `json:"params"`

	// Inputs are the plan's bindings -- the call each input is from, by plan
	// id, and the result it names -- not the run ids they resolve to, which
	// core's replay compares on its own. Omitted when empty, so a call
	// without inputs digests exactly as it did before inputs existed and
	// needs no new domain.
	Inputs map[string]atc.RunPipelineInputPlan `json:"inputs,omitempty"`
}

// runPipelineInputDigest computes the digest recorded with the call.
//
// It is taken over the params as the run will record them: the references the
// author wrote, plus whatever the build's own local vars resolved to. That is
// what "seals what was asked for" means here. Two builds of the same job whose
// `((.:name))` values differ are two different calls, and a re-attach that
// finds a different digest is refused rather than answered with the earlier
// run.
//
// A credential rotation does not change the digest, because it does not change
// what was asked for: `((vault/x))` is still `((vault/x))`, resolved afresh by
// the payload on every build. That is the same rule a pipeline's config hash
// already follows -- rotating a secret does not make a pipeline's config
// different -- and it is what keeps a rerun of a build re-attaching to its own
// run instead of being refused for a change nobody made.
func runPipelineInputDigest(team string, plan atc.RunPipelinePlan) (string, error) {
	canonical, err := json.Marshal(runPipelineDigestInputs{
		Team:     team,
		Pipeline: plan.Name,
		Params:   plan.Params,
		Inputs:   plan.Inputs,
	})
	if err != nil {
		return "", err
	}

	sum := sha256.Sum256(append([]byte(runPipelineCallDigestDomain), canonical...))

	return hex.EncodeToString(sum[:]), nil
}

// runPipelineRunURL addresses the admitted run the way the web does: a run
// lives at runs/<number> under its template's team-and-pipeline path, which is
// the form web/elm/src/Routes.elm builds and the form the run API mirrors. The
// build URL in StepMetadata.Env is assembled the same way, from the same
// external URL, and like it this leaves the segments unescaped -- team and
// pipeline names are validated identifiers.
//
// An ATC with no external URL configured has nothing to point at, and an empty
// string tells the caller to print no line rather than half of one.
func runPipelineRunURL(metadata StepMetadata, pipeline string, number int) string {
	if metadata.ExternalURL == "" {
		return ""
	}

	return fmt.Sprintf("%s/teams/%s/pipelines/%s/runs/%d",
		metadata.ExternalURL, metadata.TeamName, pipeline, number)
}
