package db

import (
	"maps"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/google/uuid"
)

type VolumeRepository interface {
	GetTeamVolumes(teamID int) ([]CreatedVolume, error)

	CreateContainerVolume(teamID int, workerName string, container CreatingContainer, mountPath string) (CreatingVolume, error)
	FindContainerVolume(teamID int, workerName string, container CreatingContainer, mountPath string) (CreatingVolume, CreatedVolume, error)

	FindBaseResourceTypeVolume(*UsedWorkerBaseResourceType) (CreatingVolume, CreatedVolume, error)
	CreateBaseResourceTypeVolume(*UsedWorkerBaseResourceType) (CreatingVolume, error)

	FindResourceCacheVolume(workerName string, resourceCache ResourceCache, volumeShouldBeValidBefore time.Time) (CreatedVolume, bool, error)

	FindTaskCacheVolume(teamID int, workerName string, taskCache UsedTaskCache) (CreatedVolume, bool, error)
	CreateTaskCacheVolume(teamID int, uwtc *UsedWorkerTaskCache) (CreatingVolume, error)

	FindResourceCertsVolume(workerName string, uwrc *UsedWorkerResourceCerts) (CreatingVolume, CreatedVolume, error)
	CreateResourceCertsVolume(workerName string, uwrc *UsedWorkerResourceCerts) (CreatingVolume, error)

	FindVolumesForContainer(container CreatedContainer) ([]CreatedVolume, error)
	GetOrphanedVolumes() ([]CreatedVolume, error)

	FindWorkersForResourceCache(resourceCache ResourceCache) ([]string, error)
	FindWorkersForTaskCache(taskCache UsedTaskCache) ([]string, error)

	DestroyFailedVolumes() (count int, err error)

	GetDestroyingVolumes(workerName string) ([]string, error)

	CreateVolume(teamID int, workerName string, volumeType VolumeType) (CreatingVolume, error)
	CreateVolumeWithHandle(handle string, teamID int, workerName string, volumeType VolumeType) (CreatingVolume, error)
	FindVolume(handle string) (CreatedVolume, bool, error)

	RemoveDestroyingVolumes(workerName string, handles []string) (int, error)

	UpdateVolumesMissingSince(workerName string, handles []string) error
	RemoveMissingVolumes(gracePeriod time.Duration) (removed int, err error)

	DestroyUnknownVolumes(workerName string, handles []string) (int, error)
}

const noTeam = 0

type volumeRepository struct {
	conn DbConn
}

func NewVolumeRepository(conn DbConn) VolumeRepository {
	return &volumeRepository{
		conn: conn,
	}
}

func (repository *volumeRepository) queryVolumeHandles(tx Tx, cond sq.Eq) ([]string, error) {
	query, args, err := psql.Select("handle").From("volumes").Where(cond).ToSql()
	if err != nil {
		return nil, err
	}

	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}

	defer Close(rows)

	var handles []string

	for rows.Next() {
		var handle string
		columns := []any{&handle}

		err = rows.Scan(columns...)
		if err != nil {
			return nil, err
		}
		handles = append(handles, handle)
	}

	return handles, nil
}

func (repository *volumeRepository) GetTeamVolumes(teamID int) ([]CreatedVolume, error) {
	query, args, err := psql.Select(volumeColumns...).
		From("volumes v").
		LeftJoin("workers w ON v.worker_name = w.name").
		LeftJoin("containers c ON v.container_id = c.id").
		LeftJoin("volumes pv ON v.parent_id = pv.id").
		LeftJoin("worker_resource_caches wrc ON wrc.id = v.worker_resource_cache_id").
		LeftJoin("worker_resource_certs  certs ON certs.id = v.worker_resource_certs_id").
		Where(sq.Or{
			sq.Eq{
				"v.team_id": teamID,
			},
			sq.Eq{
				"v.team_id": nil,
			},
		}).
		Where(sq.Eq{
			"v.state": VolumeStateCreated,
		}).ToSql()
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

		createdVolumes = append(createdVolumes, createdVolume)
	}

	return createdVolumes, nil
}

func (repository *volumeRepository) CreateBaseResourceTypeVolume(uwbrt *UsedWorkerBaseResourceType) (CreatingVolume, error) {
	volume, err := repository.createVolume(
		noTeam,
		uwbrt.WorkerName,
		map[string]any{
			"worker_base_resource_type_id": uwbrt.ID,
		},
		VolumeTypeResourceType,
	)
	if err != nil {
		return nil, err
	}

	volume.workerBaseResourceTypeID = uwbrt.ID
	return volume, nil
}

func (repository *volumeRepository) CreateVolume(teamID int, workerName string, volumeType VolumeType) (CreatingVolume, error) {
	volume, err := repository.createVolume(
		teamID,
		workerName,
		map[string]any{},
		volumeType,
	)
	if err != nil {
		return nil, err
	}

	return volume, nil
}

func (repository *volumeRepository) CreateVolumeWithHandle(handle string, teamID int, workerName string, volumeType VolumeType) (CreatingVolume, error) {
	volume, err := repository.createVolumeWithHandle(
		handle,
		teamID,
		workerName,
		map[string]any{},
		volumeType,
	)
	if err != nil {
		return nil, err
	}

	return volume, nil
}

func (repository *volumeRepository) CreateContainerVolume(teamID int, workerName string, container CreatingContainer, mountPath string) (CreatingVolume, error) {
	volume, err := repository.createVolume(
		teamID,
		workerName,
		map[string]any{
			"container_id": container.ID(),
			"path":         mountPath,
		},
		VolumeTypeContainer,
	)
	if err != nil {
		return nil, err
	}

	volume.path = mountPath
	volume.containerHandle = container.Handle()
	return volume, nil
}

func (repository *volumeRepository) FindVolumesForContainer(container CreatedContainer) ([]CreatedVolume, error) {
	query, args, err := psql.Select(volumeColumns...).
		From("volumes v").
		LeftJoin("workers w ON v.worker_name = w.name").
		LeftJoin("containers c ON v.container_id = c.id").
		LeftJoin("volumes pv ON v.parent_id = pv.id").
		LeftJoin("worker_resource_caches wrc ON wrc.id = v.worker_resource_cache_id").
		Where(sq.Eq{
			"v.state":        VolumeStateCreated,
			"v.container_id": container.ID(),
		}).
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

		createdVolumes = append(createdVolumes, createdVolume)
	}

	return createdVolumes, nil
}

func (repository *volumeRepository) FindContainerVolume(teamID int, workerName string, container CreatingContainer, mountPath string) (CreatingVolume, CreatedVolume, error) {
	return repository.findVolume(teamID, workerName, map[string]any{
		"v.container_id": container.ID(),
		"v.path":         mountPath,
	})
}

func (repository *volumeRepository) FindBaseResourceTypeVolume(uwbrt *UsedWorkerBaseResourceType) (CreatingVolume, CreatedVolume, error) {
	return repository.findVolume(0, uwbrt.WorkerName, map[string]any{
		"v.worker_base_resource_type_id": uwbrt.ID,
	})
}

func (repository *volumeRepository) FindTaskCacheVolume(teamID int, workerName string, taskCache UsedTaskCache) (CreatedVolume, bool, error) {
	usedWorkerTaskCache, found, err := WorkerTaskCache{
		WorkerName: workerName,
		TaskCache:  taskCache,
	}.find(repository.conn)

	if err != nil {
		return nil, false, err
	}

	if !found {
		return nil, false, nil
	}

	_, createdVolume, err := repository.findVolume(teamID, workerName, map[string]any{
		"v.worker_task_cache_id": usedWorkerTaskCache.ID,
	})
	if err != nil {
		return nil, false, err
	}

	if createdVolume == nil {
		return nil, false, nil
	}

	return createdVolume, true, nil
}

func (repository *volumeRepository) CreateTaskCacheVolume(teamID int, uwtc *UsedWorkerTaskCache) (CreatingVolume, error) {
	volume, err := repository.createVolume(
		teamID,
		uwtc.WorkerName,
		map[string]any{
			"worker_task_cache_id": uwtc.ID,
		},
		VolumeTypeTaskCache,
	)
	if err != nil {
		return nil, err
	}

	volume.workerTaskCacheID = uwtc.ID
	return volume, nil
}

func (repository *volumeRepository) FindResourceCertsVolume(workerName string, uwrc *UsedWorkerResourceCerts) (CreatingVolume, CreatedVolume, error) {
	return repository.findVolume(0, workerName, map[string]any{
		"v.worker_resource_certs_id": uwrc.ID,
	})
}

func (repository *volumeRepository) CreateResourceCertsVolume(workerName string, uwrc *UsedWorkerResourceCerts) (CreatingVolume, error) {
	volume, err := repository.createVolume(
		noTeam,
		workerName,
		map[string]any{
			"worker_resource_certs_id": uwrc.ID,
		},
		VolumeTypeResourceCerts,
	)
	if err != nil {
		return nil, err
	}

	return volume, nil
}

// FindResourceCacheVolume returns a volume for specified resource cache on specified worker.
// If the worker resource cache has been invalided before volumeShouldBeValidBefore (usually
// equal to a build start time), then the corresponding volume should no longer be used.
func (repository *volumeRepository) FindResourceCacheVolume(workerName string, resourceCache ResourceCache, volumeShouldBeValidBefore time.Time) (CreatedVolume, bool, error) {
	workerResourceCache, found, err := WorkerResourceCache{
		WorkerName:    workerName,
		ResourceCache: resourceCache,
	}.Find(repository.conn, volumeShouldBeValidBefore)
	if err != nil {
		return nil, false, err
	}

	if !found {
		return nil, false, nil
	}

	_, createdVolume, err := repository.findVolume(0, workerName, map[string]any{
		"v.worker_resource_cache_id": workerResourceCache.ID,
	})
	if err != nil {
		return nil, false, err
	}

	if createdVolume == nil {
		return nil, false, nil
	}

	return createdVolume, true, nil
}

func (repository *volumeRepository) FindWorkersForResourceCache(resourceCache ResourceCache) ([]string, error) {
	rows, err := psql.Select("distinct(c.worker_name)").
		From("worker_resource_caches c").
		LeftJoin("workers w on c.worker_name = w.name").
		Where(sq.Eq{
			"c.resource_cache_id": resourceCache.ID(),
			"w.state":             "running",
		}).
		RunWith(repository.conn).
		Query()
	if err != nil {
		return nil, err
	}

	var workers []string
	for rows.Next() {
		var workerName string
		err := rows.Scan(&workerName)
		if err != nil {
			return nil, err
		}
		workers = append(workers, workerName)
	}
	return workers, nil
}

func (repository *volumeRepository) FindWorkersForTaskCache(taskCache UsedTaskCache) ([]string, error) {
	rows, err := psql.Select("distinct(c.worker_name)").
		From("worker_task_caches c").
		LeftJoin("workers w on c.worker_name = w.name").
		Where(sq.Eq{
			"c.task_cache_id": taskCache.ID(),
			"w.state":         "running",
		}).
		RunWith(repository.conn).
		Query()
	if err != nil {
		return nil, err
	}

	var workers []string
	for rows.Next() {
		var workerName string
		err := rows.Scan(&workerName)
		if err != nil {
			return nil, err
		}
		workers = append(workers, workerName)
	}
	return workers, nil
}

func (repository *volumeRepository) FindVolume(handle string) (CreatedVolume, bool, error) {
	_, createdVolume, err := getVolume(repository.conn, map[string]any{
		"v.handle": handle,
	})
	if err != nil {
		return nil, false, err
	}

	if createdVolume == nil {
		return nil, false, nil
	}

	return createdVolume, true, nil
}

func (repository *volumeRepository) createVolume(
	teamID int,
	workerName string,
	columns map[string]any,
	volumeType VolumeType,
) (*creatingVolume, error) {
	handle, err := uuid.NewRandom()
	if err != nil {
		return nil, err
	}
	return repository.createVolumeWithHandle(handle.String(), teamID, workerName, columns, volumeType)
}

func (repository *volumeRepository) createVolumeWithHandle(
	handle string,
	teamID int,
	workerName string,
	columns map[string]any,
	volumeType VolumeType,
) (*creatingVolume, error) {
	var volumeID int
	values := map[string]any{
		"worker_name": workerName,
		"handle":      handle,
	}
	maps.Copy(values, columns)

	if teamID != 0 {
		values["team_id"] = teamID
	}

	err := psql.Insert("volumes").
		SetMap(values).
		Suffix("RETURNING id").
		RunWith(repository.conn).
		QueryRow().
		Scan(&volumeID)
	if err != nil {
		return nil, err
	}

	return &creatingVolume{
		workerName: workerName,

		id:     volumeID,
		handle: handle,
		typ:    volumeType,
		teamID: teamID,

		conn: repository.conn,
	}, nil
}

func (repository *volumeRepository) findVolume(teamID int, workerName string, columns map[string]any) (CreatingVolume, CreatedVolume, error) {
	whereClause := sq.Eq{}
	if teamID != 0 {
		whereClause["v.team_id"] = teamID
	}
	if workerName != "" {
		whereClause["v.worker_name"] = workerName
	}

	maps.Copy(whereClause, columns)

	return getVolume(repository.conn, whereClause)
}
