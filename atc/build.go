package atc

type BuildStatus string

const (
	StatusStarted   BuildStatus = "started"
	StatusPending   BuildStatus = "pending"
	StatusSucceeded BuildStatus = "succeeded"
	StatusFailed    BuildStatus = "failed"
	StatusErrored   BuildStatus = "errored"
	StatusAborted   BuildStatus = "aborted"
)

func (status BuildStatus) String() string {
	return string(status)
}

type Build struct {
	ID                   int           `json:"id"`
	TeamName             string        `json:"team_name"`
	Name                 string        `json:"name"`
	Status               BuildStatus   `json:"status"`
	APIURL               string        `json:"api_url"`
	Comment              string        `json:"comment,omitempty"`
	JobName              string        `json:"job_name,omitempty"`
	ResourceName         string        `json:"resource_name,omitempty"`
	PipelineID           int           `json:"pipeline_id,omitempty"`
	PipelineName         string        `json:"pipeline_name,omitempty"`
	PipelineInstanceVars InstanceVars  `json:"pipeline_instance_vars,omitempty"`
	StartTime            int64         `json:"start_time,omitempty"`
	EndTime              int64         `json:"end_time,omitempty"`
	ReapTime             int64         `json:"reap_time,omitempty"`
	RerunNumber          int           `json:"rerun_number,omitempty"`
	RerunOf              *RerunOfBuild `json:"rerun_of,omitempty"`
	CreatedBy            *string       `json:"created_by,omitempty"`
	// Interruption is set on a build that ended errored because a step's
	// pod was lost with its node, and says what was lost.
	Interruption *BuildInterruption `json:"interruption,omitempty"`
	// AutomaticRerun is true for a rerun that was created because the build
	// it reruns ended by an interruption, and not by a person.
	AutomaticRerun bool `json:"automatic_rerun,omitempty"`
}

// BuildInterruption is the loss of a step's pod that ended a build: the
// interruption its error event carries, kept on the build.
type BuildInterruption struct {
	// Reason is pod_deleted, evicted, node_lost or preempted.
	Reason string `json:"reason"`
	Pod    string `json:"pod,omitempty"`
	Node   string `json:"node,omitempty"`
	// CommandStarted is false only when nothing of the step's command ran.
	CommandStarted bool `json:"command_started"`
	// LostRunMayBeAlive is true when a lost run of one of the build's steps
	// was not shown to have ended: its pod neither ended nor left the API,
	// or a pod the build was given by a web before this one is not known
	// dead.
	// Nothing is run beside such a build: no automatic rerun of it, and no
	// Run admitted again in place of its Run.
	//
	// It is always written, true or false. A record without it was written
	// by a web that did not say, and is read as one that may be alive.
	LostRunMayBeAlive bool `json:"lost_run_may_be_alive"`
	// EarlierPodsUnanswered is true when the build was run before and its
	// pods could not be asked about as it ended. That is no answer, and is
	// not LostRunMayBeAlive: a job's build is not rerun automatically on it,
	// and nothing else follows from it.
	EarlierPodsUnanswered bool `json:"earlier_pods_unanswered,omitempty"`
	// StoppedChildRunNotSeenToEnd is true when a waited run_pipeline step
	// of the build asked its child run to stop and the build did not see
	// that run end before it finished. A job's build is not rerun
	// automatically on it: the rerun's step would admit another run beside
	// that one. It is not the build's LostRunMayBeAlive, and its Run reads
	// it as one: nothing is admitted in the place of a Run with such a
	// build.
	StoppedChildRunNotSeenToEnd bool `json:"stopped_child_run_not_seen_to_end,omitempty"`
	// RepeatOff is true when the build's job says `repeat_on_node_loss:
	// false`, or its config could not be read to tell: the job is gone, or
	// its config does not parse.
	RepeatOff bool `json:"repeat_off,omitempty"`
}

type RerunOfBuild struct {
	ID   int    `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

func (b Build) IsRunning() bool {
	switch BuildStatus(b.Status) {
	case StatusPending, StatusStarted:
		return true
	default:
		return false
	}
}

func (b Build) Abortable() bool {
	return b.IsRunning()
}

func (b Build) OneOff() bool {
	return b.JobName == ""
}

type BuildPreparationStatus string

const (
	BuildPreparationStatusBlocking    BuildPreparationStatus = "blocking"
	BuildPreparationStatusNotBlocking BuildPreparationStatus = "not_blocking"
)

type MissingInputReasons map[string]string

type BuildPreparation struct {
	BuildID             int                               `json:"build_id"`
	PausedPipeline      BuildPreparationStatus            `json:"paused_pipeline"`
	PausedJob           BuildPreparationStatus            `json:"paused_job"`
	MaxRunningBuilds    BuildPreparationStatus            `json:"max_running_builds"`
	Inputs              map[string]BuildPreparationStatus `json:"inputs"`
	InputsSatisfied     BuildPreparationStatus            `json:"inputs_satisfied"`
	MissingInputReasons MissingInputReasons               `json:"missing_input_reasons"`
}
