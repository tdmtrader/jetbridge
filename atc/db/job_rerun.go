package db

import (
	"maps"
	"math"
	"strconv"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"

	sq "github.com/Masterminds/squirrel"
	"github.com/concourse/concourse/atc/db/lock"
)

func (j *job) RerunBuild(buildToRerun Build, createdBy string) (Build, error) {
	for {
		rerunBuild, err := j.tryRerunBuild(buildToRerun, createdBy)
		if err != nil {
			if pgErr, ok := err.(*pgconn.PgError); ok && pgErr.Code == pgerrcode.UniqueViolation {
				continue
			}

			return nil, err
		}

		return rerunBuild, nil
	}
}

func (j *job) tryRerunBuild(buildToRerun Build, createdBy string) (Build, error) {
	tx, err := j.conn.Begin()
	if err != nil {
		return nil, err
	}

	defer Rollback(tx)

	buildToRerunID := buildToRerun.ID()
	if buildToRerun.RerunOf() != 0 {
		buildToRerunID = buildToRerun.RerunOf()
	}

	rerunBuild, err := createRerunBuild(tx, j.conn, j.lockFactory, j.id, j.pipelineRunID, buildToRerunID, map[string]any{
		"created_by": createdBy,
	})
	if err != nil {
		return nil, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, err
	}

	return rerunBuild, nil
}

// createRerunBuild creates, in tx, a pending rerun of the original build
// originalID of the job, and asks for the job to be scheduled. It is how
// every rerun is made: one a person asks for (RerunBuild) and one made for a
// build lost with its node (FinishInterrupted). The rerun takes the
// original's inputs when it is scheduled (AdoptRerunInputsAndPipes) and
// waits its turn like any pending build of the job.
func createRerunBuild(tx Tx, conn DbConn, lockFactory lock.LockFactory, jobID, pipelineRunID, originalID int, values map[string]any) (*build, error) {
	admission, err := lockJobBuildAdmission(tx, jobID, pipelineRunID)
	if err != nil {
		return nil, err
	}

	rerunBuildName, rerunNumber, err := newRerunBuildName(tx, originalID)
	if err != nil {
		return nil, err
	}

	buildValues := map[string]any{
		"name":         rerunBuildName,
		"status":       BuildStatusPending,
		"rerun_of":     originalID,
		"rerun_number": rerunNumber,
	}
	maps.Copy(buildValues, values)

	rerunBuild := newEmptyBuild(conn, lockFactory)
	_, err = createAdmittedJobBuild(tx, rerunBuild, admission, jobBuildArgs{Values: buildValues})
	if err != nil {
		return nil, err
	}

	latestNonRerunID, err := latestCompletedNonRerunBuild(tx, jobID)
	if err != nil {
		return nil, err
	}

	err = updateNextBuildForJob(tx, jobID, latestNonRerunID)
	if err != nil {
		return nil, err
	}

	err = requestSchedule(tx, jobID)
	if err != nil {
		return nil, err
	}

	return rerunBuild, nil
}

func newRerunBuildName(tx Tx, buildID int) (string, int, error) {
	var rerunNum int
	var buildName string
	var rerunSubquery string
	if buildID > math.MaxInt32 {
		rerunSubquery = "( SELECT COUNT(id) FROM builds WHERE rerun_of = b.id )"
	} else {
		rerunSubquery = "( SELECT COUNT(id) FROM builds WHERE (rerun_of = b.id OR rerun_of_old = b.id) )"
	}
	err := psql.Select("b.name", rerunSubquery).
		From("builds b").
		Where(sq.Eq{
			"b.id": buildID,
		}).
		RunWith(tx).
		QueryRow().
		Scan(&buildName, &rerunNum)
	if err != nil {
		return "", 0, err
	}

	// increment the rerun number
	rerunNum++

	return buildName + "." + strconv.Itoa(rerunNum), rerunNum, err
}
