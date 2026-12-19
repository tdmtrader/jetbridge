package db

import (
	"database/sql"
	"encoding/json"
	"path"

	sq "github.com/Masterminds/squirrel"
	"github.com/gobwas/glob"

	"github.com/concourse/concourse/atc"
)

func saveJob(tx Tx, job atc.JobConfig, pipelineID int, groups []string, runMetadata *runJobMetadata) (int, error) {
	configPayload, err := json.Marshal(job)
	if err != nil {
		return 0, err
	}

	es := tx.EncryptionStrategy()
	encryptedPayload, nonce, err := es.Encrypt(configPayload)
	if err != nil {
		return 0, err
	}

	columns := []string{"name", "pipeline_id", "config", "public", "max_in_flight", "disable_manual_trigger", "interruptible", "active", "nonce", "tags"}
	values := []any{job.Name, pipelineID, encryptedPayload, job.Public, job.MaxInFlight(), job.DisableManualTrigger, job.Interruptible, true, nonce, groups}
	if runMetadata != nil {
		columns = append(columns, "run_expected", "run_job_key")
		values = append(values, runMetadata.expected, runMetadata.runJobKey)
	}
	query := psql.Insert("jobs").Columns(columns...).Values(values...)
	var jobID int
	err = query.Suffix("ON CONFLICT (name, pipeline_id) DO UPDATE SET config = EXCLUDED.config, public = EXCLUDED.public, max_in_flight = EXCLUDED.max_in_flight, disable_manual_trigger = EXCLUDED.disable_manual_trigger, interruptible = EXCLUDED.interruptible, active = EXCLUDED.active, nonce = EXCLUDED.nonce, tags = EXCLUDED.tags").
		Suffix("RETURNING id").RunWith(tx).QueryRow().Scan(&jobID)
	if err != nil {
		return 0, err
	}

	return jobID, nil
}

func registerSerialGroup(tx Tx, serialGroup string, jobID int) error {
	_, err := psql.Insert("jobs_serial_groups").
		Columns("serial_group", "job_id").
		Values(serialGroup, jobID).
		RunWith(tx).
		Exec()
	return err
}

func saveJobsAndSerialGroups(tx Tx, jobs atc.JobConfigs, groups atc.GroupConfigs, pipelineID int, runJobs map[string]runJobMetadata) (map[string]int, error) {
	jobGroups := make(map[string][]string)
	for _, group := range groups {
		for _, jobGlob := range group.Jobs {
			for _, job := range jobs {
				if g, err := glob.Compile(jobGlob); err == nil && g.Match(job.Name) {
					jobGroups[job.Name] = append(jobGroups[job.Name], group.Name)
				}
			}
		}
	}

	jobNameToID := make(map[string]int)
	for _, job := range jobs {
		metadata, hasMetadata := runJobs[job.Name]
		if !hasMetadata {
			metadata = runJobMetadata{}
		}
		var metadataPtr *runJobMetadata
		if hasMetadata {
			metadataPtr = &metadata
		}
		jobID, err := saveJob(tx, job, pipelineID, jobGroups[job.Name], metadataPtr)
		if err != nil {
			return nil, err
		}

		jobNameToID[job.Name] = jobID

		if len(job.SerialGroups) != 0 {
			for _, sg := range job.SerialGroups {
				err = registerSerialGroup(tx, sg, jobID)
				if err != nil {
					return nil, err
				}
			}
		} else {
			if job.Serial || job.RawMaxInFlight > 0 {
				err = registerSerialGroup(tx, job.Name, jobID)
				if err != nil {
					return nil, err
				}
			}
		}
	}

	return jobNameToID, nil
}

func insertJobPipes(tx Tx, jobConfigs atc.JobConfigs, resourceNameToID map[string]int, jobNameToID map[string]int, pipelineID int) error {
	_, err := psql.Delete("job_inputs").
		Where(sq.Expr(`job_id in (
        SELECT j.id
        FROM jobs j
        WHERE j.pipeline_id = $1
      )`, pipelineID)).
		RunWith(tx).
		Exec()
	if err != nil {
		return err
	}

	_, err = psql.Delete("job_outputs").
		Where(sq.Expr(`job_id in (
        SELECT j.id
        FROM jobs j
        WHERE j.pipeline_id = $1
      )`, pipelineID)).
		RunWith(tx).
		Exec()
	if err != nil {
		return err
	}

	for _, jobConfig := range jobConfigs {
		err := jobConfig.StepConfig().Visit(atc.StepRecursor{
			OnGet: func(step *atc.GetStep) error {
				return insertJobInput(tx, step, jobConfig.Name, resourceNameToID, jobNameToID)
			},
			OnPut: func(step *atc.PutStep) error {
				return insertJobOutput(tx, step, jobConfig.Name, resourceNameToID, jobNameToID)
			},
		})
		if err != nil {
			return err
		}
	}

	return nil
}

func insertJobInput(tx Tx, step *atc.GetStep, jobName string, resourceNameToID map[string]int, jobNameToID map[string]int) error {
	if len(step.Passed) != 0 {
		for _, passedJobGlob := range step.Passed {
			for job, jobID := range jobNameToID {
				matched, _ := path.Match(passedJobGlob, job)

				if !matched {
					continue
				}
				var version sql.NullString
				if step.Version != nil {
					versionJSON, err := step.Version.MarshalJSON()
					if err != nil {
						return err
					}

					version = sql.NullString{Valid: true, String: string(versionJSON)}
				}

				_, err := psql.Insert("job_inputs").
					Columns("name", "job_id", "resource_id", "passed_job_id", "trigger", "version").
					Values(step.Name, jobNameToID[jobName], resourceNameToID[step.ResourceName()], jobID, step.Trigger, version).
					RunWith(tx).
					Exec()
				if err != nil {
					return err
				}
			}
		}
	} else {
		var version sql.NullString
		if step.Version != nil {
			versionJSON, err := step.Version.MarshalJSON()
			if err != nil {
				return err
			}

			version = sql.NullString{Valid: true, String: string(versionJSON)}
		}

		_, err := psql.Insert("job_inputs").
			Columns("name", "job_id", "resource_id", "trigger", "version").
			Values(step.Name, jobNameToID[jobName], resourceNameToID[step.ResourceName()], step.Trigger, version).
			RunWith(tx).
			Exec()
		if err != nil {
			return err
		}
	}

	return nil
}

func insertJobOutput(tx Tx, step *atc.PutStep, jobName string, resourceNameToID map[string]int, jobNameToID map[string]int) error {
	_, err := psql.Insert("job_outputs").
		Columns("name", "job_id", "resource_id").
		Values(step.Name, jobNameToID[jobName], resourceNameToID[step.ResourceName()]).
		RunWith(tx).
		Exec()
	if err != nil {
		return err
	}

	return nil
}
