package db

import (
	"context"
	"database/sql"
	"encoding/json"

	sq "github.com/Masterminds/squirrel"
	"github.com/concourse/concourse/tracing"
)

func (j *job) BuildsWithTime(page Page) ([]BuildForAPI, Pagination, error) {
	newBuildsQuery := buildsQuery.Where(sq.Eq{"j.id": j.id})
	return getBuildsWithDates(newBuildsQuery, page, j.conn, j.lockFactory)
}

func (j *job) Builds(page Page) ([]BuildForAPI, Pagination, error) {
	newBuildsQuery := buildsQuery.Where(sq.Eq{"j.id": j.id})
	return getBuildsWithPagination(newBuildsQuery, page, j.conn, j.lockFactory, false)
}

func (j *job) ChronoBuilds(page Page) ([]BuildForAPI, Pagination, error) {
	newBuildsQuery := buildsQuery.Where(sq.Eq{"j.id": j.id})
	return getBuildsWithPagination(newBuildsQuery, page, j.conn, j.lockFactory, true)
}

func (j *job) Build(name string) (Build, bool, error) {
	var query sq.SelectBuilder

	if name == "latest" {
		query = buildsQuery.
			Where(sq.Eq{"b.job_id": j.id}).
			OrderBy("b.id DESC").
			Limit(1)
	} else {
		query = buildsQuery.Where(sq.Eq{
			"b.job_id": j.id,
			"b.name":   name,
		})
	}

	row := query.RunWith(j.conn).QueryRow()

	build := newEmptyBuild(j.conn, j.lockFactory)

	err := scanBuild(build, row, j.conn.EncryptionStrategy())
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, false, nil
		}
		return nil, false, err
	}

	return build, true, nil
}

func (j *job) EnsurePendingBuildExists(ctx context.Context) error {
	defer tracing.FromContext(ctx).End()
	spanContextJSON, err := json.Marshal(NewSpanContext(ctx))
	if err != nil {
		return err
	}

	tx, err := j.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	build := newEmptyBuild(j.conn, j.lockFactory)
	created, err := createJobBuild(tx, build, j.id, jobBuildArgs{
		NextBuildName:   true,
		OnlyIfNoPending: true,
		ObservedRunID:   j.pipelineRunID,
		Values: map[string]any{
			"status": BuildStatusPending, "needs_v6_migration": false, "span_context": string(spanContextJSON),
		},
	})
	if err != nil {
		return err
	}

	if created {
		latestNonRerunID, err := latestCompletedNonRerunBuild(tx, j.id)
		if err != nil {
			return err
		}

		err = updateNextBuildForJob(tx, j.id, latestNonRerunID)
		if err != nil {
			return err
		}

		return tx.Commit()
	}

	return nil
}

func (j *job) GetPendingBuilds() ([]Build, error) {
	builds := []Build{}

	rows, err := buildsQuery.
		Where(sq.Eq{
			"b.job_id": j.id,
			"b.status": BuildStatusPending,
		}).
		OrderBy("COALESCE(b.rerun_of, b.rerun_of_old, b.id) ASC, b.id ASC").
		RunWith(j.conn).
		Query()
	if err != nil {
		return nil, err
	}

	defer Close(rows)

	for rows.Next() {
		build := newEmptyBuild(j.conn, j.lockFactory)
		err = scanBuild(build, rows, j.conn.EncryptionStrategy())
		if err != nil {
			return nil, err
		}

		builds = append(builds, build)
	}

	return builds, nil
}

func (j *job) CreateBuild(createdBy string) (_ Build, err error) {
	_, span := tracing.StartSpan(context.Background(), "db.build.create", tracing.Attrs{
		"db.job_name": j.name,
	})
	defer func() { tracing.End(span, err) }()

	tx, err := j.conn.Begin()
	if err != nil {
		return nil, err
	}

	defer Rollback(tx)

	build := newEmptyBuild(j.conn, j.lockFactory)
	_, err = createJobBuild(tx, build, j.id, jobBuildArgs{
		NextBuildName: true,
		ObservedRunID: j.pipelineRunID,
		Values: map[string]any{
			"status": BuildStatusPending, "manually_triggered": true, "created_by": createdBy,
		},
	})
	if err != nil {
		return nil, err
	}

	latestNonRerunID, err := latestCompletedNonRerunBuild(tx, j.id)
	if err != nil {
		return nil, err
	}

	err = updateNextBuildForJob(tx, j.id, latestNonRerunID)
	if err != nil {
		return nil, err
	}

	err = requestSchedule(tx, j.id)
	if err != nil {
		return nil, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, err
	}

	return build, nil
}
