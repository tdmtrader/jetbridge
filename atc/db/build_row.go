package db

import (
	"database/sql"
	"encoding/json"
	"maps"

	sq "github.com/Masterminds/squirrel"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db/encryption"
	"github.com/concourse/concourse/atc/event"
)

func newNullInt64(i int) sql.NullInt64 {
	return sql.NullInt64{
		Valid: true,
		Int64: int64(i),
	}
}

func scanBuild(b *build, row scannable, encryptionStrategy encryption.Strategy) error {
	var (
		jobID, resourceID, resourceTypeID, pipelineID, rerunOf, rerunNumber               sql.NullInt64
		schema, privatePlan, jobName, resourceName, pipelineName, publicPlan, rerunOfName sql.NullString
		createTime, startTime, endTime, reapTime                                          sql.NullTime
		nonce, spanContext, createdBy                                                     sql.NullString
		aborted, completed                                                                bool
		status                                                                            string
		pipelineInstanceVars, comment, templatePipelineName, runJobName, runJobKey        sql.NullString
		templateCacheScope                                                                sql.NullString
		templatePipelineID, buildPipelineRunID, payloadPipelineRunID                      sql.NullInt64
		interruption                                                                      sql.NullString
		interruptedBuildID                                                                sql.NullInt64
	)

	err := row.Scan(
		&b.id,
		&b.name,
		&jobID,
		&resourceID,
		&resourceTypeID,
		&b.teamID,
		&status,
		&b.isManuallyTriggered,
		&createdBy,
		&b.scheduled,
		&schema,
		&privatePlan,
		&publicPlan,
		&createTime,
		&startTime,
		&endTime,
		&reapTime,
		&jobName,
		&resourceName,
		&pipelineID,
		&pipelineName,
		&pipelineInstanceVars,
		&templatePipelineID,
		&templatePipelineName,
		&templateCacheScope,
		&buildPipelineRunID,
		&payloadPipelineRunID,
		&runJobName,
		&runJobKey,
		&b.teamName,
		&nonce,
		&aborted,
		&completed,
		&b.inputsReady,
		&rerunOf,
		&rerunOfName,
		&rerunNumber,
		&spanContext,
		&comment,
		&interruption,
		&interruptedBuildID,
	)
	if err != nil {
		return err
	}

	b.interruption = nil
	if interruption.Valid {
		b.interruption = new(atc.BuildInterruption)
		if err = json.Unmarshal([]byte(interruption.String), b.interruption); err != nil {
			return err
		}
	}
	b.interruptedBuildID = int(interruptedBuildID.Int64)

	b.status = BuildStatus(status)
	b.jobID = int(jobID.Int64)
	b.jobName = jobName.String
	b.resourceID = int(resourceID.Int64)
	b.resourceName = resourceName.String
	b.resourceTypeID = int(resourceTypeID.Int64)
	b.pipelineID = int(pipelineID.Int64)
	b.pipelineName = pipelineName.String
	b.pipelineRunID = 0
	b.templateID = int(templatePipelineID.Int64)
	b.templateName = templatePipelineName.String
	b.templateCacheScope = templateCacheScope.String
	if buildPipelineRunID.Valid {
		b.pipelineRunID = int(buildPipelineRunID.Int64)
	}
	b.payloadPipelineRunID = int(payloadPipelineRunID.Int64)
	b.runJobName = runJobName.String
	b.runJobKey = runJobKey.String
	b.schema = schema.String
	b.createTime = createTime.Time
	b.startTime = startTime.Time
	b.endTime = endTime.Time
	b.reapTime = reapTime.Time
	b.aborted = aborted
	b.completed = completed
	b.rerunOf = int(rerunOf.Int64)
	b.rerunOfName = rerunOfName.String
	b.rerunNumber = int(rerunNumber.Int64)
	b.comment = comment.String

	var (
		noncense      *string
		decryptedPlan []byte
	)

	if nonce.Valid {
		noncense = &nonce.String
		decryptedPlan, err = encryptionStrategy.Decrypt(string(privatePlan.String), noncense)
		if err != nil {
			return err
		}
	} else {
		decryptedPlan = []byte(privatePlan.String)
	}

	if len(decryptedPlan) > 0 {
		err = json.Unmarshal(decryptedPlan, &b.privatePlan)
		if err != nil {
			return err
		}
	}

	if publicPlan.Valid {
		err = json.Unmarshal([]byte(publicPlan.String), &b.publicPlan)
		if err != nil {
			return err
		}
	}

	if spanContext.Valid {
		err = json.Unmarshal([]byte(spanContext.String), &b.spanContext)
		if err != nil {
			return err
		}
	}

	if pipelineInstanceVars.Valid {
		err = json.Unmarshal([]byte(pipelineInstanceVars.String), &b.pipelineInstanceVars)
		if err != nil {
			return err
		}
	}

	if createdBy.Valid {
		b.createdBy = &createdBy.String
	}

	return nil
}

func createBuild(tx Tx, build *build, vals map[string]any) error {
	var buildID int

	err := psql.Insert("builds").
		SetMap(vals).
		Suffix("RETURNING id").
		RunWith(tx).
		QueryRow().
		Scan(&buildID)
	if err != nil {
		return err
	}

	return scanBuild(build, buildsQuery.
		Where(sq.Eq{"b.id": buildID}).
		RunWith(tx).
		QueryRow(),
		build.conn.EncryptionStrategy(),
	)
}

type startedBuildArgs struct {
	Name              string
	PipelineID        int
	TeamID            int
	Plan              atc.Plan
	ManuallyTriggered bool
	SpanContext       SpanContext
	ExtraValues       map[string]any
}

func createStartedBuild(tx Tx, build *build, args startedBuildArgs) error {
	runID, err := admitRunCheck(tx, args.PipelineID)
	if err != nil {
		return err
	}

	spanContext, err := json.Marshal(args.SpanContext)
	if err != nil {
		return err
	}

	plan, err := json.Marshal(args.Plan)
	if err != nil {
		return err
	}

	encryptedPlan, nonce, err := build.conn.EncryptionStrategy().Encrypt(plan)
	if err != nil {
		return err
	}

	buildVals := make(map[string]any)
	buildVals["name"] = args.Name
	buildVals["pipeline_id"] = args.PipelineID
	if runID != 0 {
		buildVals["pipeline_run_id"] = runID
	}
	buildVals["team_id"] = args.TeamID
	buildVals["manually_triggered"] = args.ManuallyTriggered
	buildVals["private_plan"] = encryptedPlan
	buildVals["public_plan"] = args.Plan.Public()
	buildVals["nonce"] = nonce
	buildVals["span_context"] = string(spanContext)

	buildVals["status"] = BuildStatusStarted
	buildVals["start_time"] = sq.Expr("now()")
	buildVals["schema"] = schema
	buildVals["needs_v6_migration"] = false

	maps.Copy(buildVals, args.ExtraValues)

	err = createBuild(tx, build, buildVals)
	if err != nil {
		return err
	}

	return build.saveEvent(tx, event.Status{
		Status: atc.StatusStarted,
		Time:   build.StartTime().Unix(),
	})
}
