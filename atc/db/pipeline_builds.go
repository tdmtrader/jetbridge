package db

import (
	"errors"

	sq "github.com/Masterminds/squirrel"

	"github.com/concourse/concourse/atc"
)

func (p *pipeline) GetBuildsWithVersionAsInput(resourceID, resourceConfigVersionID int) ([]Build, error) {
	rows, err := buildsQuery.
		Join("build_resource_config_version_inputs bi ON bi.build_id = b.id").
		Join("resource_config_versions rcv ON (rcv.version_md5 = bi.version_digest OR rcv.version_sha256 = bi.version_digest)").
		Where(sq.Eq{
			"rcv.id":         resourceConfigVersionID,
			"bi.resource_id": resourceID,
		}).
		Where(sq.Expr("rcv.resource_config_scope_id = (SELECT resource_config_scope_id FROM resources WHERE id = ?)", resourceID)).
		RunWith(p.conn).
		Query()
	if err != nil {
		return nil, err
	}
	defer Close(rows)

	builds := []Build{}
	for rows.Next() {
		build := newEmptyBuild(p.conn, p.lockFactory)
		err = scanBuild(build, rows, p.conn.EncryptionStrategy())
		if err != nil {
			return nil, err
		}
		builds = append(builds, build)
	}

	return builds, err
}

func (p *pipeline) GetBuildsWithVersionAsOutput(resourceID, resourceConfigVersionID int) ([]Build, error) {
	rows, err := buildsQuery.
		Join("build_resource_config_version_outputs bo ON bo.build_id = b.id").
		Join("resource_config_versions rcv ON (rcv.version_md5 = bo.version_digest OR rcv.version_sha256 = bo.version_digest)").
		Where(sq.Eq{
			"rcv.id":         resourceConfigVersionID,
			"bo.resource_id": resourceID,
		}).
		Where(sq.Expr("rcv.resource_config_scope_id = (SELECT resource_config_scope_id FROM resources WHERE id = ?)", resourceID)).
		RunWith(p.conn).
		Query()
	if err != nil {
		return nil, err
	}
	defer Close(rows)

	builds := []Build{}
	for rows.Next() {
		build := newEmptyBuild(p.conn, p.lockFactory)
		err = scanBuild(build, rows, p.conn.EncryptionStrategy())
		if err != nil {
			return nil, err
		}

		builds = append(builds, build)
	}

	return builds, err
}

func (p *pipeline) Builds(page Page) ([]BuildForAPI, Pagination, error) {
	return getBuildsWithPagination(
		buildsQuery.Where(sq.Eq{"b.pipeline_id": p.id}), page, p.conn, p.lockFactory, false)
}

// BuildsFiltered uses this exact pipeline authority even when a job filter is
// supplied. Newest build ID ordering includes recent reruns in their real place.
func (p *pipeline) BuildsFiltered(job string, status atc.BuildStatus, page Page) ([]BuildForAPI, Pagination, error) {
	if page.Limit < 1 || page.Limit > 100 {
		return nil, Pagination{}, errors.New("invalid build page limit")
	}
	q := buildsQuery.Where(sq.Eq{"b.pipeline_id": p.id})
	if job != "" {
		q = q.Where(sq.Expr("COALESCE(j.name,b.run_job_name) = ?", job))
	}
	if status != "" {
		q = q.Where(sq.Eq{"b.status": string(status)})
	}
	return getBuildsWithPagination(q, page, p.conn, p.lockFactory, true)
}

func (p *pipeline) BuildsWithTime(page Page) ([]BuildForAPI, Pagination, error) {
	return getBuildsWithDates(
		buildsQuery.Where(sq.Eq{"b.pipeline_id": p.id}), page, p.conn, p.lockFactory)
}
