package concourse

import (
	"io"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/go-concourse/concourse/internal"
)

type Team interface {
	Name() string
	ID() int
	Auth() atc.TeamAuth
	ATCTeam() atc.Team

	CreateOrUpdate(team atc.Team) (atc.Team, bool, bool, []ConfigWarning, error)
	RenameTeam(teamName, name string) (bool, []ConfigWarning, error)
	DestroyTeam(teamName string) error

	Pipeline(pipelineRef atc.PipelineRef) (atc.Pipeline, bool, error)
	PipelineBuilds(pipelineRef atc.PipelineRef, page Page) ([]atc.Build, Pagination, bool, error)
	DeletePipeline(pipelineRef atc.PipelineRef) (bool, error)
	// DeletePipelineAndRunHistory destroys a pipeline and, if it is a
	// template, every one of its Runs with their durable history. It reports
	// how many Runs went. A refusal the server phrases (a Run still active,
	// say) is an APIRefusalError.
	DeletePipelineAndRunHistory(pipelineRef atc.PipelineRef) (found bool, purgedRuns int, err error)
	PausePipeline(pipelineRef atc.PipelineRef) (bool, error)
	ArchivePipeline(pipelineRef atc.PipelineRef) (bool, error)
	UnpausePipeline(pipelineRef atc.PipelineRef) (bool, error)
	ExposePipeline(pipelineRef atc.PipelineRef) (bool, error)
	HidePipeline(pipelineRef atc.PipelineRef) (bool, error)
	RenamePipeline(oldName, newName string) (bool, []ConfigWarning, error)
	ListPipelines() ([]atc.Pipeline, error)
	PipelineConfig(pipelineRef atc.PipelineRef) (atc.Config, string, bool, error)
	CreateOrUpdatePipelineConfig(pipelineRef atc.PipelineRef, configVersion string, passedConfig []byte, checkCredentials bool) (bool, bool, []ConfigWarning, error)
	SetPipelineConfigConditional(atc.PipelineRef, string, []byte, bool) (ConfigWriteReceipt, error)
	CreatePipelineRun(pipelineName string, request atc.CreatePipelineRunV2Request) (atc.PipelineRun, error)
	PipelineRuns(pipelineName string, page Page) ([]atc.PipelineRun, Pagination, error)

	SetLandingQueue(queueName string, config []byte) (bool, error)
	SubmitLanding(queueName string, submission atc.LandingSubmission) (bool, error)
	LandingQueue(queueName string) (atc.LandingQueueStatus, bool, error)
	ResumeLandingQueue(queueName string) (bool, error)
	EjectLandingEntry(queueName, entryID, reason string) (atc.LandingEjection, error)
	PipelineRun(pipelineName string, number int) (atc.PipelineRun, bool, error)

	CreatePipelineBuild(pipelineRef atc.PipelineRef, plan atc.Plan) (atc.Build, error)

	BuildInputsForJob(pipelineRef atc.PipelineRef, jobName string) ([]atc.BuildInput, bool, error)

	Job(pipelineRef atc.PipelineRef, jobName string) (atc.Job, bool, error)
	JobBuild(pipelineRef atc.PipelineRef, jobName, buildName string) (atc.Build, bool, error)
	JobBuilds(pipelineRef atc.PipelineRef, jobName string, page Page) ([]atc.Build, Pagination, bool, error)
	CreateJobBuild(pipelineRef atc.PipelineRef, jobName string) (atc.Build, error)
	RerunJobBuild(pipelineRef atc.PipelineRef, jobName string, buildName string) (atc.Build, error)
	SetJobBuildComment(pipelineRef atc.PipelineRef, jobName string, buildName string, comment string) (bool, error)
	ListJobs(pipelineRef atc.PipelineRef) ([]atc.Job, error)
	ScheduleJob(pipelineRef atc.PipelineRef, jobName string) (bool, error)

	PauseJob(pipelineRef atc.PipelineRef, jobName string) (bool, error)
	UnpauseJob(pipelineRef atc.PipelineRef, jobName string) (bool, error)

	ClearTaskCache(pipelineRef atc.PipelineRef, jobName string, stepName string, cachePath string) (int64, error)

	Resource(pipelineRef atc.PipelineRef, resourceName string) (atc.Resource, bool, error)
	ListResources(pipelineRef atc.PipelineRef) ([]atc.Resource, error)
	ListSharedForResource(pipelineRef atc.PipelineRef, resourceName string) (atc.ResourcesAndTypes, bool, error)
	ListSharedForResourceType(pipelineRef atc.PipelineRef, resourceTypeName string) (atc.ResourcesAndTypes, bool, error)
	ResourceTypes(pipelineRef atc.PipelineRef) (atc.ResourceTypes, bool, error)
	ResourceVersions(pipelineRef atc.PipelineRef, resourceName string, page Page, filter atc.Version) ([]atc.ResourceVersion, Pagination, bool, error)
	ClearResourceVersions(pipelineRef atc.PipelineRef, resourceName string) (int64, error)
	ClearResourceTypeVersions(pipelineRef atc.PipelineRef, resourceTypeName string) (int64, error)
	CopyResourceVersions(pipelineRef atc.PipelineRef, resourceName string, fromScopeID int) (int, error)
	ListDeprecatedScopes(pipelineRef atc.PipelineRef, resourceName string) ([]atc.DeprecatedScope, error)
	CheckResource(pipelineRef atc.PipelineRef, resourceName string, version atc.Version, shallow bool) (atc.Build, bool, error)
	CheckResourceType(pipelineRef atc.PipelineRef, resourceTypeName string, version atc.Version, shallow bool) (atc.Build, bool, error)
	DisableResourceVersion(pipelineRef atc.PipelineRef, resourceName string, resourceVersionID int) (bool, error)
	EnableResourceVersion(pipelineRef atc.PipelineRef, resourceName string, resourceVersionID int) (bool, error)
	ClearResourceCache(pipelineRef atc.PipelineRef, ResourceName string, version atc.Version) (int64, error)

	PinResourceVersion(pipelineRef atc.PipelineRef, resourceName string, resourceVersionID int) (bool, error)
	UnpinResource(pipelineRef atc.PipelineRef, resourceName string) (bool, error)
	SetPinComment(pipelineRef atc.PipelineRef, resourceName string, comment string) (bool, error)

	BuildsWithVersionAsInput(pipelineRef atc.PipelineRef, resourceName string, resourceVersionID int) ([]atc.Build, bool, error)
	BuildsWithVersionAsOutput(pipelineRef atc.PipelineRef, resourceName string, resourceVersionID int) ([]atc.Build, bool, error)

	ListContainers(queryList map[string]string) ([]atc.Container, error)
	GetContainer(id string) (atc.Container, error)
	CreateBuild(plan atc.Plan) (atc.Build, error)
	Builds(page Page) ([]atc.Build, Pagination, error)
	OrderingPipelines(pipelineNames []string) error
	OrderingPipelinesWithinGroup(groupName string, instanceVars []atc.InstanceVars) error

	CreateArtifact(io.Reader, string, []string) (atc.WorkerArtifact, error)
	GetArtifact(int) (io.ReadCloser, error)
}

type team struct {
	atcTeam    atc.Team
	connection internal.Connection //Deprecated
	httpAgent  internal.HTTPAgent
}

func (team *team) Name() string {
	return team.atcTeam.Name
}

func (team *team) ID() int {
	return team.atcTeam.ID
}

func (team *team) Auth() atc.TeamAuth {
	return team.atcTeam.Auth
}

func (team *team) ATCTeam() atc.Team {
	return team.atcTeam
}

func (client *client) Team(name string) Team {
	return &team{
		atcTeam:    atc.Team{Name: name},
		connection: client.connection,
		httpAgent:  client.httpAgent,
	}
}
