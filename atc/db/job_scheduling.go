package db

import (
	"database/sql"

	"code.cloudfoundry.org/lager/v3"
	sq "github.com/Masterminds/squirrel"
	"github.com/concourse/concourse/atc/db/lock"
)

func (j *job) ScheduleBuild(build Build) (bool, error) {
	if build.IsScheduled() {
		return true, nil
	}

	tx, err := j.conn.Begin()
	if err != nil {
		return false, err
	}

	defer tx.Rollback()

	paused, err := j.isPipelineOrJobPaused(tx)
	if err != nil {
		return false, err
	}

	if paused {
		return false, nil
	}

	reached, err := j.isMaxInFlightReached(tx, build.ID())
	if err != nil {
		return false, err
	}

	result, err := psql.Update("jobs").
		Set("max_in_flight_reached", reached).
		Where(sq.Eq{
			"id": j.id,
		}).
		RunWith(tx).
		Exec()
	if err != nil {
		return false, err
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}

	if rowsAffected != 1 {
		return false, NonOneRowAffectedError{rowsAffected}
	}

	var scheduled bool
	if !reached {
		result, err = psql.Update("builds").
			Set("scheduled", true).
			Where(sq.Eq{"id": build.ID()}).
			RunWith(tx).
			Exec()
		if err != nil {
			return false, err
		}

		rowsAffected, err := result.RowsAffected()
		if err != nil {
			return false, err
		}

		if rowsAffected != 1 {
			return false, NonOneRowAffectedError{rowsAffected}
		}

		scheduled = true
	}

	err = tx.Commit()
	if err != nil {
		return false, err
	}

	return scheduled, nil
}

func (j *job) AcquireSchedulingLock(logger lager.Logger) (lock.Lock, bool, error) {
	return j.lockFactory.Acquire(
		logger.Session("lock", lager.Data{
			"job":      j.name,
			"pipeline": j.pipelineName,
		}),
		lock.NewJobSchedulingLockID(j.id),
	)
}

func (j *job) isMaxInFlightReached(tx Tx, buildID int) (bool, error) {
	if j.maxInFlight == 0 {
		return false, nil
	}

	serialGroups, err := j.getSerialGroups(tx)
	if err != nil {
		return false, err
	}

	builds, err := j.getRunningBuildsBySerialGroup(tx, serialGroups)
	if err != nil {
		return false, err
	}

	if len(builds) >= j.maxInFlight {
		return true, nil
	}

	nextMostPendingBuild, found, err := j.getNextPendingBuildBySerialGroup(tx, serialGroups)
	if err != nil {
		return false, err
	}

	if !found {
		return true, nil
	}

	if nextMostPendingBuild.ID() != buildID {
		return true, nil
	}

	return false, nil
}

func (j *job) getSerialGroups(tx Tx) ([]string, error) {
	rows, err := psql.Select("serial_group").
		From("jobs_serial_groups").
		Where(sq.Eq{
			"job_id": j.id,
		}).
		RunWith(tx).
		Query()
	if err != nil {
		return nil, err
	}

	var serialGroups []string
	for rows.Next() {
		var serialGroup string
		err = rows.Scan(&serialGroup)
		if err != nil {
			return nil, err
		}

		serialGroups = append(serialGroups, serialGroup)
	}

	return serialGroups, nil
}

func (j *job) RequestSchedule() error {
	tx, err := j.conn.Begin()
	if err != nil {
		return err
	}

	defer tx.Rollback()

	err = requestSchedule(tx, j.id)
	if err != nil {
		return err
	}

	return tx.Commit()
}

func (j *job) getRunningBuildsBySerialGroup(tx Tx, serialGroups []string) ([]Build, error) {
	rows, err := buildsQuery.Options(`DISTINCT ON (b.id)`).
		Join(`jobs_serial_groups jsg ON j.id = jsg.job_id`).
		Where(sq.Eq{
			"jsg.serial_group": serialGroups,
			"j.pipeline_id":    j.pipelineID,
		}).
		Where(sq.Eq{"b.completed": false, "b.scheduled": true}).
		RunWith(tx).
		Query()
	if err != nil {
		return nil, err
	}

	defer Close(rows)

	bs := []Build{}

	for rows.Next() {
		build := newEmptyBuild(j.conn, j.lockFactory)
		err = scanBuild(build, rows, j.conn.EncryptionStrategy())
		if err != nil {
			return nil, err
		}

		bs = append(bs, build)
	}

	return bs, nil
}

func (j *job) getNextPendingBuildBySerialGroup(tx Tx, serialGroups []string) (Build, bool, error) {
	subQuery, params, err := buildsQuery.Options(`DISTINCT ON (b.id)`).
		Join(`jobs_serial_groups jsg ON j.id = jsg.job_id`).
		Where(sq.Eq{
			"jsg.serial_group":    serialGroups,
			"b.status":            BuildStatusPending,
			"j.paused":            false,
			"j.inputs_determined": true,
			"j.pipeline_id":       j.pipelineID}).
		ToSql()
	if err != nil {
		return nil, false, err
	}

	row := tx.QueryRow(`
			SELECT * FROM (`+subQuery+`) j
			ORDER BY COALESCE(rerun_of, id) ASC, id ASC
			LIMIT 1`, params...)

	build := newEmptyBuild(j.conn, j.lockFactory)
	err = scanBuild(build, row, j.conn.EncryptionStrategy())
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, false, nil
		}
		return nil, false, err
	}

	return build, true, nil
}

func requestSchedule(tx Tx, jobID int) error {
	return requestScheduleJobs(tx, []int{jobID}, true)
}

// The SELECT query orders the jobs for updating to prevent deadlocking.
// Updating multiple rows using a SELECT subquery does not preserve the same
// order for the updates, which can lead to deadlocking.
func requestScheduleOnDownstreamJobs(tx Tx, jobID int) error {
	rows, err := psql.Select("DISTINCT job_id").
		From("job_inputs").
		Where(sq.Eq{
			"passed_job_id": jobID,
		}).
		OrderBy("job_id DESC").
		RunWith(tx).
		Query()
	if err != nil {
		return err
	}
	defer Close(rows)

	var jobIDs []int
	for rows.Next() {
		var id int
		err = rows.Scan(&id)
		if err != nil {
			return err
		}

		jobIDs = append(jobIDs, id)
	}

	if err := rows.Err(); err != nil {
		Close(rows)
		return err
	}
	Close(rows)
	return requestScheduleJobs(tx, jobIDs, false)
}
