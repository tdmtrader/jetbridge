package db

import (
	"fmt"
	"time"

	sq "github.com/Masterminds/squirrel"
)

func (repository *volumeRepository) UpdateVolumesMissingSince(workerName string, reportedHandles []string) error {
	// clear out missing_since for reported volumes
	query, args, err := psql.Update("volumes").
		Set("missing_since", nil).
		Where(sq.And{
			sq.Eq{"handle": reportedHandles},
			sq.NotEq{"missing_since": nil},
		},
		).ToSql()
	if err != nil {
		return err
	}

	tx, err := repository.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	_, err = tx.Exec(query, args...)
	if err != nil {
		return err
	}

	dbHandles, err := repository.queryVolumeHandles(
		tx,
		sq.Eq{
			"worker_name":   workerName,
			"missing_since": nil,
		})
	if err != nil {
		return err
	}

	handles := diff(dbHandles, reportedHandles)

	query, args, err = psql.Update("volumes").
		Set("missing_since", sq.Expr("now()")).
		Where(sq.And{
			sq.Eq{"handle": handles},
			sq.NotEq{"state": VolumeStateCreating},
		}).ToSql()
	if err != nil {
		return err
	}

	_, err = tx.Exec(query, args...)
	if err != nil {
		return err
	}

	return tx.Commit()
}

// Removes any volumes that exist in the database but are missing on the worker
// for over the designated grace time period.
func (repository *volumeRepository) RemoveMissingVolumes(gracePeriod time.Duration) (int, error) {
	tx, err := repository.conn.Begin()
	if err != nil {
		return 0, err
	}

	defer tx.Rollback()

	// Setting the foreign key constraint to deferred, meaning that the foreign
	// key constraint will not be executed until the end of the transaction. This
	// allows the gc query to remove any parent volumes as long as the child
	// volume that references it is also removed within the same transaction.
	_, err = tx.Exec("SET CONSTRAINTS volumes_parent_id_fkey DEFERRED")
	if err != nil {
		return 0, err
	}

	result, err := tx.Exec(`
	WITH RECURSIVE missing(id) AS (
		SELECT id FROM volumes WHERE missing_since IS NOT NULL and NOW() - missing_since > $1 AND state IN ($2, $3)
	UNION ALL
		SELECT v.id FROM missing m, volumes v WHERE v.parent_id = m.id
	)
	DELETE FROM volumes v USING missing m WHERE m.id = v.id`, fmt.Sprintf("%.0f seconds", gracePeriod.Seconds()), VolumeStateCreated, VolumeStateFailed)
	if err != nil {
		return 0, err
	}

	err = tx.Commit()
	if err != nil {
		return 0, err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}

	return int(affected), nil
}

func (repository *volumeRepository) RemoveDestroyingVolumes(workerName string, handles []string) (int, error) {
	rows, err := psql.Delete("volumes").
		Where(
			sq.And{
				sq.Eq{
					"worker_name": workerName,
				},
				sq.NotEq{
					"handle": handles,
				},
				sq.Eq{
					"state": VolumeStateDestroying,
				},
			},
		).RunWith(repository.conn).
		Exec()

	if err != nil {
		return 0, err
	}

	affected, err := rows.RowsAffected()
	if err != nil {
		return 0, err
	}

	return int(affected), nil
}

// GetOrphanedVolumes returns all volumes that not used by Concourse artifacts such as containers and caches and has no child volume.
func (repository *volumeRepository) GetOrphanedVolumes() ([]CreatedVolume, error) {
	query, args, err := psql.Select(volumeColumns...).
		From("volumes v").
		LeftJoin("workers w ON v.worker_name = w.name").
		LeftJoin("containers c ON v.container_id = c.id").
		LeftJoin("volumes pv ON v.parent_id = pv.id").
		LeftJoin("volumes cv ON cv.parent_id = v.id").
		LeftJoin("worker_resource_caches wrc ON wrc.id = v.worker_resource_cache_id").
		Where(
			sq.Eq{
				"cv.id":                          nil,
				"v.worker_resource_cache_id":     nil,
				"v.worker_base_resource_type_id": nil,
				"v.container_id":                 nil,
				"v.worker_task_cache_id":         nil,
				"v.worker_resource_certs_id":     nil,
				"v.worker_artifact_id":           nil,
			},
		).
		Where(sq.Eq{"v.state": string(VolumeStateCreated)}).
		Where(sq.Eq{"w.state": string(WorkerStateRunning)}).
		ToSql()
	if err != nil {
		return nil, err
	}

	rows, err := repository.conn.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer Close(rows)

	var createdVolumes []CreatedVolume

	for rows.Next() {
		_, createdVolume, _, _, err := scanVolume(rows, repository.conn)

		if err != nil {
			return nil, err
		}

		if createdVolume != nil {
			createdVolumes = append(createdVolumes, createdVolume)
		}

	}

	return createdVolumes, nil
}

func (repository *volumeRepository) DestroyFailedVolumes() (int, error) {
	queryId, args, err := psql.Select("v.id").
		From("volumes v").
		LeftJoin("workers w ON v.worker_name = w.name").
		LeftJoin("containers c ON v.container_id = c.id").
		LeftJoin("volumes pv ON v.parent_id = pv.id").
		LeftJoin("worker_resource_caches wrc ON wrc.id = v.worker_resource_cache_id").
		Where(sq.Eq{
			"v.state": string(VolumeStateFailed),
		}).
		ToSql()
	if err != nil {
		return 0, err
	}

	rows, err := sq.Delete("volumes").
		Where("id IN ("+queryId+")", args...).
		RunWith(repository.conn).
		Exec()
	if err != nil {
		return 0, err
	}

	failedVolumeLen, err := rows.RowsAffected()
	if err != nil {
		return 0, err
	}

	return int(failedVolumeLen), nil
}

func (repository *volumeRepository) GetDestroyingVolumes(workerName string) ([]string, error) {
	tx, err := repository.conn.Begin()
	if err != nil {
		return nil, err
	}

	defer Rollback(tx)

	volumes, err := repository.queryVolumeHandles(
		tx,
		sq.Eq{
			"state":       string(VolumeStateDestroying),
			"worker_name": workerName,
		},
	)
	if err != nil {
		return nil, err
	}

	err = tx.Commit()
	if err != nil {
		return nil, err
	}

	return volumes, nil
}

func (repository *volumeRepository) DestroyUnknownVolumes(workerName string, reportedHandles []string) (int, error) {
	tx, err := repository.conn.Begin()
	if err != nil {
		return 0, err
	}

	defer Rollback(tx)
	dbHandles, err := repository.queryVolumeHandles(tx, sq.Eq{
		"worker_name": workerName,
	})
	if err != nil {
		return 0, err
	}

	unknownHandles := diff(reportedHandles, dbHandles)

	if len(unknownHandles) == 0 {
		return 0, nil
	}

	insertBuilder := psql.Insert("volumes").Columns(
		"handle",
		"worker_name",
		"state",
	)

	for _, unknownHandle := range unknownHandles {
		insertBuilder = insertBuilder.Values(
			unknownHandle,
			workerName,
			VolumeStateDestroying,
		)
	}

	_, err = insertBuilder.RunWith(tx).Exec()
	if err != nil {
		return 0, err
	}

	err = tx.Commit()
	if err != nil {
		return 0, err
	}

	return len(unknownHandles), nil
}
