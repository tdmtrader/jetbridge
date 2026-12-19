package db

import (
	"database/sql"
	"encoding/json"
	"strconv"

	sq "github.com/Masterminds/squirrel"
	"github.com/concourse/concourse/atc"
)

func (j *job) GetFullNextBuildInputs() ([]BuildInput, bool, error) {
	tx, err := j.conn.Begin()
	if err != nil {
		return nil, false, err
	}

	defer tx.Rollback()

	var inputsDetermined bool
	err = psql.Select("inputs_determined").
		From("jobs").
		Where(sq.Eq{
			"id": j.id,
		}).
		RunWith(tx).
		QueryRow().
		Scan(&inputsDetermined)
	if err != nil {
		return nil, false, err
	}

	if !inputsDetermined {
		return nil, false, nil
	}

	buildInputs, err := j.getNextBuildInputs(tx)
	if err != nil {
		return nil, false, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, false, err
	}

	return buildInputs, true, nil
}

func (j *job) GetNextBuildInputs() ([]BuildInput, error) {
	tx, err := j.conn.Begin()
	if err != nil {
		return nil, err
	}

	defer tx.Rollback()

	buildInputs, err := j.getNextBuildInputs(tx)
	if err != nil {
		return nil, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, err
	}

	return buildInputs, nil
}

func (j *job) SaveNextInputMapping(inputMapping InputMapping, inputsDetermined bool) error {
	tx, err := j.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	_, err = psql.Update("jobs").
		Set("inputs_determined", inputsDetermined).
		Where(sq.Eq{"id": j.id}).
		RunWith(tx).
		Exec()
	if err != nil {
		return err
	}

	_, err = psql.Delete("next_build_inputs").
		Where(sq.Eq{"job_id": j.id}).
		RunWith(tx).Exec()
	if err != nil {
		return err
	}

	builder := psql.Insert("next_build_inputs").
		Columns("input_name", "job_id", "version_digest", "resource_id", "first_occurrence", "resolve_error")

	for inputName, inputResult := range inputMapping {
		var resolveError sql.NullString
		var firstOccurrence sql.NullBool
		var versionSHA256 sql.NullString
		var resourceID sql.NullInt64

		if inputResult.ResolveError != "" {
			resolveError = sql.NullString{String: string(inputResult.ResolveError), Valid: true}
		} else {
			if inputResult.Input == nil {
				return inputVersionEmptyError{inputName}
			}

			firstOccurrence = sql.NullBool{Bool: inputResult.Input.FirstOccurrence, Valid: true}
			resourceID = sql.NullInt64{Int64: int64(inputResult.Input.ResourceID), Valid: true}
			versionSHA256 = sql.NullString{String: string(inputResult.Input.Version), Valid: true}
		}

		builder = builder.Values(inputName, j.id, versionSHA256, resourceID, firstOccurrence, resolveError)
	}

	if len(inputMapping) != 0 {
		_, err = builder.RunWith(tx).Exec()
		if err != nil {
			return err
		}
	}

	_, err = psql.Delete("next_build_pipes").
		Where(sq.Eq{"to_job_id": j.id}).
		RunWith(tx).Exec()
	if err != nil {
		return err
	}

	pipesBuilder := psql.Insert("next_build_pipes").
		Columns("to_job_id", "from_build_id")

	insertPipes := false
	for _, inputVersion := range inputMapping {
		for _, buildID := range inputVersion.PassedBuildIDs {
			pipesBuilder = pipesBuilder.Values(j.ID(), buildID)
			insertPipes = true
		}
	}

	if insertPipes {
		_, err = pipesBuilder.Suffix("ON CONFLICT DO NOTHING").RunWith(tx).Exec()
		if err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (j *job) getNextBuildInputs(tx Tx) ([]BuildInput, error) {
	rows, err := psql.Select("i.input_name, i.first_occurrence, i.resource_id, v.version, i.resolve_error, v.span_context").
		From("next_build_inputs i").
		LeftJoin("resources r ON r.id = i.resource_id").
		LeftJoin("resource_config_versions v ON (v.version_md5 = i.version_digest OR v.version_sha256 = i.version_digest) AND r.resource_config_scope_id = v.resource_config_scope_id").
		Where(sq.Eq{
			"i.job_id": j.id,
		}).
		RunWith(tx).
		Query()
	if err != nil {
		return nil, err
	}
	defer Close(rows)

	buildInputs := []BuildInput{}
	for rows.Next() {
		var (
			inputName       string
			firstOcc        sql.NullBool
			versionBlob     sql.NullString
			resID           sql.NullString
			resolveErr      sql.NullString
			spanContextJSON sql.NullString
		)

		err := rows.Scan(&inputName, &firstOcc, &resID, &versionBlob, &resolveErr, &spanContextJSON)
		if err != nil {
			return nil, err
		}

		var version atc.Version
		if versionBlob.Valid {
			err = json.Unmarshal([]byte(versionBlob.String), &version)
			if err != nil {
				return nil, err
			}
		}

		var firstOccurrence bool
		if firstOcc.Valid {
			firstOccurrence = firstOcc.Bool
		}

		var resourceID int
		if resID.Valid {
			resourceID, err = strconv.Atoi(resID.String)
			if err != nil {
				return nil, err
			}
		}

		var resolveError string
		if resolveErr.Valid {
			resolveError = resolveErr.String
		}

		var spanContext SpanContext
		if spanContextJSON.Valid {
			err = json.Unmarshal([]byte(spanContextJSON.String), &spanContext)
			if err != nil {
				return nil, err
			}
		}

		buildInputs = append(buildInputs, BuildInput{
			Name:            inputName,
			ResourceID:      resourceID,
			Version:         version,
			FirstOccurrence: firstOccurrence,
			ResolveError:    resolveError,
			Context:         spanContext,
		})
	}

	return buildInputs, err
}
