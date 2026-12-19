package db

import (
	"database/sql"
	"math"
	"strconv"

	sq "github.com/Masterminds/squirrel"
)

func latestCompletedNonRerunBuild(tx Tx, jobID int) (int, error) {
	var latestNonRerunId int
	err := latestCompletedBuildQuery.
		Where(sq.Eq{"job_id": jobID}).
		Where(sq.And{
			sq.Eq{"rerun_of": nil},
			sq.Eq{"rerun_of_old": nil},
		}).
		RunWith(tx).
		QueryRow().
		Scan(&latestNonRerunId)
	if err != nil && err == sql.ErrNoRows {
		return 0, nil
	}

	return latestNonRerunId, nil
}

func updateNextBuildForJob(tx Tx, jobID int, latestNonRerunId int) error {
	_, err := tx.Exec(`
		UPDATE jobs AS j
		SET next_build_id = (
			SELECT min(b.id)
			FROM builds b
			INNER JOIN jobs j ON j.id = b.job_id
			WHERE b.job_id = $1
			AND b.status IN ('pending', 'started')
			AND (
				(b.rerun_of IS NULL AND b.rerun_of_old IS NULL) OR
				(b.rerun_of = $2 OR b.rerun_of_old = $2)
			)
		)
		WHERE j.id = $1
	`, jobID, latestNonRerunId)
	if err != nil {
		return err
	}
	return nil
}

func updateLatestCompletedBuildForJob(tx Tx, jobID int, latestNonRerunId int) error {
	if latestNonRerunId == 0 {
		// Only reruns have completed: a rerun can finish while the build it
		// reruns is still settling, as an aborted Run build does under its
		// build closure. The latest completed build is then the latest
		// completed rerun, ordered as a rerun sorts next to its original.
		_, err := tx.Exec(`
			UPDATE jobs AS j
			SET latest_completed_build_id = (
				SELECT b.id FROM builds b
				WHERE b.job_id = $1 AND b.status NOT IN ('pending', 'started')
				ORDER BY COALESCE(b.rerun_of, b.rerun_of_old, b.id) DESC, b.id DESC
				LIMIT 1
			)
			WHERE j.id = $1
		`, jobID)
		return err
	}

	var latestRerunId sql.NullString

	var rerunOfCheck any
	if latestNonRerunId > math.MaxInt32 {
		rerunOfCheck = sq.Eq{"rerun_of": latestNonRerunId}
	} else {
		rerunOfCheck = sq.Or{
			sq.Eq{"rerun_of": latestNonRerunId},
			sq.Eq{"rerun_of_old": latestNonRerunId},
		}
	}

	err := latestCompletedBuildQuery.
		Where(sq.Eq{"job_id": jobID}).
		Where(rerunOfCheck).
		RunWith(tx).
		QueryRow().
		Scan(&latestRerunId)
	if err != nil {
		return err
	}

	var id int
	if latestRerunId.Valid {
		id, err = strconv.Atoi(latestRerunId.String)
		if err != nil {
			return err
		}
	} else {
		id = latestNonRerunId
	}

	_, err = tx.Exec(`
		UPDATE jobs AS j
		SET latest_completed_build_id = $1
		WHERE j.id = $2
	`, id, jobID)
	if err != nil {
		return err
	}

	return nil
}

func updateTransitionBuildForJob(tx Tx, jobID int, buildID int, buildStatus BuildStatus, rerunID int) error {
	var shouldUpdateTransition bool

	var latestID int
	var latestStatus BuildStatus
	err := psql.Select("b.id", "b.status").
		From("builds b").
		JoinClause("INNER JOIN jobs j ON j.latest_completed_build_id = b.id").
		Where(sq.Eq{"j.id": jobID}).
		RunWith(tx).
		QueryRow().
		Scan(&latestID, &latestStatus)
	if err != nil {
		if err == sql.ErrNoRows {
			// this is the first completed build; initiate transition
			shouldUpdateTransition = true
		} else {
			return err
		}
	}

	if buildID < latestID {
		// latest completed build is actually after this one, so this build
		// has no influence on the job's overall state
		//
		// this can happen when multiple builds are running at a time and the
		// later-queued ones finish earlier
		return nil
	}

	if latestStatus != buildStatus && (isNotRerunBuild(rerunID) || rerunID == latestID) {
		// status has changed; transitioned!
		shouldUpdateTransition = true
	}

	if shouldUpdateTransition {
		_, err := psql.Update("jobs").
			Set("transition_build_id", buildID).
			Where(sq.Eq{"id": jobID}).
			RunWith(tx).
			Exec()
		if err != nil {
			return err
		}
	}

	return nil
}

func isNotRerunBuild(rerunID int) bool {
	return rerunID == 0
}
