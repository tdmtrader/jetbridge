package db

import (
	sq "github.com/Masterminds/squirrel"
)

type TaskCacheLifecycle interface {
	CleanUpInvalidTaskCaches() ([]int, error)
}

type taskCacheLifecycle struct {
	conn DbConn
}

func NewTaskCacheLifecycle(conn DbConn) TaskCacheLifecycle {
	return &taskCacheLifecycle{
		conn: conn,
	}
}

// CleanUpInvalidTaskCaches deletes the task caches of archived pipelines.
//
// A paused pipeline or job keeps its rows. On JetBridge a task cache's node
// directory is keyed on its row's id (jetbridge stableCacheKey), so deleting
// the row of a paused job would empty its cache when it is unpaused and
// leave the old directory on every node, with nothing to reclaim it.
func (f *taskCacheLifecycle) CleanUpInvalidTaskCaches() ([]int, error) {
	rows, err := psql.Delete("task_caches tc").
		Where(sq.Expr(`tc.id IN (
            SELECT tc.id
            FROM task_caches tc
            JOIN jobs j ON j.id = tc.job_id
            JOIN pipelines p ON p.id = j.pipeline_id
            WHERE p.archived
        )`)).
		Suffix("RETURNING id").
		RunWith(f.conn).
		Query()
	if err != nil {
		return nil, err
	}

	defer Close(rows)

	var deletedCacheIDs []int
	for rows.Next() {
		var cacheID int
		err = rows.Scan(&cacheID)
		if err != nil {
			return nil, err
		}

		deletedCacheIDs = append(deletedCacheIDs, cacheID)
	}

	return deletedCacheIDs, nil
}
