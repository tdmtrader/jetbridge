package db

import (
	"database/sql"
	"encoding/json"
	"sort"

	"github.com/jackc/pgx/v5/pgtype"

	sq "github.com/Masterminds/squirrel"
	"github.com/concourse/concourse/atc"
)

func (j *job) Config() (atc.JobConfig, error) {
	if j.config != nil {
		return *j.config, nil
	}

	es := j.conn.EncryptionStrategy()

	if j.rawConfig == nil {
		return atc.JobConfig{}, nil
	}

	decryptedConfig, err := es.Decrypt(*j.rawConfig, j.nonce)
	if err != nil {
		return atc.JobConfig{}, err
	}

	var config atc.JobConfig
	err = json.Unmarshal(decryptedConfig, &config)
	if err != nil {
		return atc.JobConfig{}, err
	}

	j.config = &config
	return config, nil
}

func (j *job) AlgorithmInputs() (InputConfigs, error) {
	rows, err := psql.Select("ji.name", "ji.resource_id", "array_remove(array_agg(ji.passed_job_id), NULL)", "ji.version", "rp.version", "ji.trigger").
		From("job_inputs ji").
		LeftJoin("resource_pins rp ON rp.resource_id = ji.resource_id").
		Where(sq.Eq{
			"ji.job_id": j.id,
		}).
		GroupBy("ji.name, ji.job_id, ji.resource_id, ji.version, rp.version, ji.trigger").
		RunWith(j.conn).
		Query()
	if err != nil {
		return nil, err
	}

	var inputs InputConfigs
	m := pgtype.NewMap()
	for rows.Next() {
		var passedJobs []int64
		var configVersionString, pinnedVersionString sql.NullString
		var inputName string
		var resourceID int
		var trigger bool

		err = rows.Scan(&inputName, &resourceID, m.SQLScanner(&passedJobs), &configVersionString, &pinnedVersionString, &trigger)
		if err != nil {
			return nil, err
		}

		inputConfig := InputConfig{
			Name:       inputName,
			ResourceID: resourceID,
			JobID:      j.id,
			Trigger:    trigger,
		}

		if pinnedVersionString.Valid {
			err = json.Unmarshal([]byte(pinnedVersionString.String), &inputConfig.PinnedVersion)
			if err != nil {
				return nil, err
			}
		}

		var version *atc.VersionConfig
		if configVersionString.Valid {
			version = &atc.VersionConfig{}
			err = version.UnmarshalJSON([]byte(configVersionString.String))
			if err != nil {
				return nil, err
			}

			inputConfig.UseEveryVersion = version.Every

			if version.Pinned != nil {
				inputConfig.PinnedVersion = version.Pinned
			}
		}

		passed := make(JobSet)
		for _, s := range passedJobs {
			passed[int(s)] = true
		}

		if len(passed) > 0 {
			inputConfig.Passed = passed
		}

		inputs = append(inputs, inputConfig)
	}

	return inputs, nil
}

func (j *job) Inputs() ([]atc.JobInput, error) {
	rows, err := psql.Select("ji.name", "r.name", "array_remove(array_agg(p.name ORDER BY p.id), NULL)", "ji.trigger", "ji.version").
		From("job_inputs ji").
		Join("resources r ON r.id = ji.resource_id").
		LeftJoin("jobs p ON p.id = ji.passed_job_id").
		Where(sq.Eq{
			"ji.job_id": j.id,
		}).
		GroupBy("ji.name, ji.job_id, r.name, ji.trigger, ji.version").
		RunWith(j.conn).
		Query()
	if err != nil {
		return nil, err
	}

	var inputs []atc.JobInput
	m := pgtype.NewMap()
	for rows.Next() {
		var passed []string
		var versionString sql.NullString
		var inputName, resourceName string
		var trigger bool

		err = rows.Scan(&inputName, &resourceName, m.SQLScanner(&passed), &trigger, &versionString)
		if err != nil {
			return nil, err
		}

		var version *atc.VersionConfig
		if versionString.Valid {
			version = &atc.VersionConfig{}
			err = version.UnmarshalJSON([]byte(versionString.String))
			if err != nil {
				return nil, err
			}
		}

		if len(passed) == 0 {
			passed = nil
		}

		inputs = append(inputs, atc.JobInput{
			Name:     inputName,
			Resource: resourceName,
			Trigger:  trigger,
			Version:  version,
			Passed:   passed,
		})
	}

	sort.Slice(inputs, func(p, q int) bool {
		return inputs[p].Name < inputs[q].Name
	})

	return inputs, nil
}

func (j *job) Outputs() ([]atc.JobOutput, error) {
	rows, err := psql.Select("jo.name", "r.name").
		From("job_outputs jo").
		Join("resources r ON r.id = jo.resource_id").
		Where(sq.Eq{
			"jo.job_id": j.id,
		}).
		RunWith(j.conn).
		Query()
	if err != nil {
		return nil, err
	}

	var outputs []atc.JobOutput
	for rows.Next() {
		var output atc.JobOutput
		err = rows.Scan(&output.Name, &output.Resource)
		if err != nil {
			return nil, err
		}

		outputs = append(outputs, output)
	}

	sort.Slice(outputs, func(p, q int) bool {
		return outputs[p].Name < outputs[q].Name
	})

	return outputs, nil
}
