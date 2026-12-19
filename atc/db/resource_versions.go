package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	sq "github.com/Masterminds/squirrel"

	"github.com/concourse/concourse/atc"
)

// ErrResourceVersionNotFound is returned for a version row id that names no
// version of the resource's own history.
var ErrResourceVersionNotFound = errors.New("resource version not found")

// ErrVersionHistoryNotFound is returned for a source scope that is gone, or
// that is not a history of the resource's own team.
var ErrVersionHistoryNotFound = errors.New("source version history not found")

// ErrCopyIntoSharedScope refuses a copy into a version history that other
// resources share, from a history that is not theirs.
var ErrCopyIntoSharedScope = errors.New("the resource's current version history is shared with other resources or resource types of the team, and the source scope's history is not one of the same resource config or of another version of the same type image (same type source and params); copying it would write into their history")

// CopyVersionsFromScope copies the given source scope's versions into this
// resource's current scope, merged into its order as copyVersionsIntoScopeTx
// describes. Returns count of versions copied.
//
// A current scope that belongs to this resource alone (a base type with a
// unique version history) takes any history, and so does a shared one no
// other active resource points at and no active resource type of the team is
// on the config of (the predicate the history carry uses): there is nobody
// else reading it to protect. A teammate that attaches to it later reads the
// copied versions, as it reads everything that history's checks found
// before it arrived. A current scope other active resources or types share
// takes only a history of the same resource config or of another version of
// the same type image: anything else could write versions their own checks
// never found into their history (ErrCopyIntoSharedScope).
//
// Both scopes are the resource's team's (ADR-0012): the current one by the
// store's trigger, the source checked here, so a copy never reads or writes
// another team's history. A source that is gone (collected since it was
// listed) or of another team is ErrVersionHistoryNotFound.
//
// The resource row is locked first, as a move locks it, so the resource
// cannot move off the scope mid-copy, and then both scopes, before anything
// about either is read. The config collector deletes the source only through
// its scope row, which waits for this lock, so a source read here survives
// the copy.
func (r *resource) CopyVersionsFromScope(fromScopeID int) (int, error) {
	tx, err := r.conn.Begin()
	if err != nil {
		return 0, err
	}

	defer Rollback(tx)

	// The resource row is locked alone, and its scope read in a statement of
	// its own: locking it through a join with the scope would, when a move
	// commits while this waits, recheck the moved row against the old scope
	// row, find no match, and return no row at all.
	var currentScopeID sql.NullInt64
	err = tx.QueryRow(`
		SELECT resource_config_scope_id FROM resources WHERE id = $1 FOR NO KEY UPDATE
	`, r.id).Scan(&currentScopeID)
	if err != nil {
		return 0, err
	}

	if !currentScopeID.Valid {
		return 0, errors.New("resource does not have a current scope")
	}

	var scopeID, configID int
	var scopeResourceID sql.NullInt64
	err = tx.QueryRow(`
		SELECT id, resource_id, resource_config_id FROM resource_config_scopes WHERE id = $1
	`, currentScopeID.Int64).Scan(&scopeID, &scopeResourceID, &configID)
	if err != nil {
		return 0, err
	}

	err = lockScopes(tx, scopeID, fromScopeID)
	if err != nil {
		return 0, err
	}

	var fromConfigID int
	err = tx.QueryRow(`
		SELECT s.resource_config_id FROM resource_config_scopes s
		JOIN resources r ON r.id = $2
		JOIN pipelines p ON p.id = r.pipeline_id
		WHERE s.id = $1 AND s.team_id = p.team_id
	`, fromScopeID, r.id).Scan(&fromConfigID)
	if err != nil {
		if err == sql.ErrNoRows {
			return 0, ErrVersionHistoryNotFound
		}
		return 0, err
	}

	if !scopeResourceID.Valid || int(scopeResourceID.Int64) != r.id {
		if fromConfigID != configID {
			sameImage, err := onlyTypeImageVersionDiffers(tx, fromConfigID, configID)
			if err != nil {
				return 0, err
			}

			if !sameImage {
				soleUser, err := soleActiveUserOfScope(tx, r.id, scopeID, configID)
				if err != nil {
					return 0, err
				}

				if !soleUser {
					return 0, ErrCopyIntoSharedScope
				}
			}
		}
	}

	copied, err := copyVersionsIntoScopeTx(tx, scopeID, fromScopeID)
	if err != nil {
		return 0, err
	}

	err = tx.Commit()
	if err != nil {
		return 0, err
	}

	return copied, nil
}

// soleActiveUserOfScope says whether a resource is the only active user of a
// shared scope: no other active resource points at it, and no active
// resource type of the scope's team is on its config. It is the predicate the
// history carry deprecates a scope by. The caller holds the scope FOR UPDATE,
// so no resource can attach to it before the caller commits.
func soleActiveUserOfScope(tx Tx, resourceID, scopeID, configID int) (bool, error) {
	var sole bool
	err := tx.QueryRow(`
		SELECT NOT EXISTS (
			SELECT 1 FROM resources r
			WHERE r.resource_config_scope_id = $1 AND r.active AND r.id <> $2
		)
		AND NOT EXISTS (
			SELECT 1 FROM resource_types rt
			JOIN pipelines p ON p.id = rt.pipeline_id
			JOIN resource_config_scopes s ON s.id = $1
			WHERE rt.resource_config_id = $3 AND rt.active
			AND p.team_id = s.team_id
		)
	`, scopeID, resourceID, configID).Scan(&sole)
	return sole, err
}

func (r *resource) ClearVersions() (int64, error) {
	results, err := psql.Delete("resource_config_versions").
		Where(sq.Eq{
			"resource_config_scope_id": r.resourceConfigScopeID,
		}).
		RunWith(r.conn).
		Exec()
	if err != nil {
		return 0, err
	}
	rowsDeleted, err := results.RowsAffected()
	if err != nil {
		return 0, err
	}

	return rowsDeleted, err
}

func (r *resource) Versions(page Page, versionFilter atc.Version) ([]atc.ResourceVersion, Pagination, bool, error) {
	tx, err := r.conn.Begin()
	if err != nil {
		return nil, Pagination{}, false, err
	}

	defer Rollback(tx)

	query := `
		SELECT v.id, v.version, v.metadata, v.check_order,
			NOT EXISTS (
				SELECT 1
				FROM resource_disabled_versions d
				WHERE d.version_digest IN (v.version_md5, v.version_sha256)
				AND r.resource_config_scope_id = v.resource_config_scope_id
				AND r.id = d.resource_id
			)
		FROM resource_config_versions v, resources r
		WHERE r.id = $1 AND r.resource_config_scope_id = v.resource_config_scope_id
	`

	filterJSON := "{}"
	if len(versionFilter) != 0 {
		filterBytes, err := json.Marshal(versionFilter)
		if err != nil {
			return nil, Pagination{}, false, err
		}

		filterJSON = string(filterBytes)
	}

	var rows *sql.Rows
	if page.From != nil {
		rows, err = tx.Query(fmt.Sprintf(`
			SELECT sub.*
				FROM (
						%s
					AND version @> $4
					AND v.check_order >= (SELECT check_order FROM resource_config_versions WHERE id = $2 AND resource_config_scope_id = r.resource_config_scope_id)
				ORDER BY v.check_order ASC
				LIMIT $3
			) sub
			ORDER BY sub.check_order DESC
		`, query), r.id, *page.From, page.Limit, filterJSON)
		if err != nil {
			return nil, Pagination{}, false, err
		}
	} else if page.To != nil {
		rows, err = tx.Query(fmt.Sprintf(`
			%s
				AND version @> $4
				AND v.check_order <= (SELECT check_order FROM resource_config_versions WHERE id = $2 AND resource_config_scope_id = r.resource_config_scope_id)
			ORDER BY v.check_order DESC
			LIMIT $3
		`, query), r.id, *page.To, page.Limit, filterJSON)
		if err != nil {
			return nil, Pagination{}, false, err
		}
	} else {
		rows, err = tx.Query(fmt.Sprintf(`
			%s
			AND version @> $3
			ORDER BY v.check_order DESC
			LIMIT $2
		`, query), r.id, page.Limit, filterJSON)
		if err != nil {
			return nil, Pagination{}, false, err
		}
	}

	defer Close(rows)

	type rcvCheckOrder struct {
		ResourceConfigVersionID int
		CheckOrder              int
	}

	rvs := make([]atc.ResourceVersion, 0)
	checkOrderRVs := make([]rcvCheckOrder, 0)
	for rows.Next() {
		var (
			metadataBytes sql.NullString
			versionBytes  string
			checkOrder    int
		)

		rv := atc.ResourceVersion{}
		err := rows.Scan(&rv.ID, &versionBytes, &metadataBytes, &checkOrder, &rv.Enabled)
		if err != nil {
			return nil, Pagination{}, false, err
		}

		err = json.Unmarshal([]byte(versionBytes), &rv.Version)
		if err != nil {
			return nil, Pagination{}, false, err
		}

		if metadataBytes.Valid {
			err = json.Unmarshal([]byte(metadataBytes.String), &rv.Metadata)
			if err != nil {
				return nil, Pagination{}, false, err
			}
		}

		checkOrderRV := rcvCheckOrder{
			ResourceConfigVersionID: rv.ID,
			CheckOrder:              checkOrder,
		}

		rvs = append(rvs, rv)
		checkOrderRVs = append(checkOrderRVs, checkOrderRV)
	}

	if len(rvs) == 0 {
		return nil, Pagination{}, true, nil
	}

	newestRCVCheckOrder := checkOrderRVs[0]
	oldestRCVCheckOrder := checkOrderRVs[len(checkOrderRVs)-1]

	var pagination Pagination

	var olderRCVId int
	err = tx.QueryRow(`
		SELECT v.id
		FROM resource_config_versions v, resources r
		WHERE v.check_order < $2 AND r.id = $1 AND v.resource_config_scope_id = r.resource_config_scope_id
		ORDER BY v.check_order DESC
		LIMIT 1
	`, r.id, oldestRCVCheckOrder.CheckOrder).Scan(&olderRCVId)
	if err != nil && err != sql.ErrNoRows {
		return nil, Pagination{}, false, err
	}
	if err == nil {
		pagination.Older = &Page{
			To:    &olderRCVId,
			Limit: page.Limit,
		}
	}

	var newerRCVId int
	err = tx.QueryRow(`
		SELECT v.id
		FROM resource_config_versions v, resources r
		WHERE v.check_order > $2 AND r.id = $1 AND v.resource_config_scope_id = r.resource_config_scope_id
		ORDER BY v.check_order ASC
		LIMIT 1
	`, r.id, newestRCVCheckOrder.CheckOrder).Scan(&newerRCVId)
	if err != nil && err != sql.ErrNoRows {
		return nil, Pagination{}, false, err
	}
	if err == nil {
		pagination.Newer = &Page{
			From:  &newerRCVId,
			Limit: page.Limit,
		}
	}

	err = tx.Commit()
	if err != nil {
		return nil, Pagination{}, false, nil
	}

	return rvs, pagination, true, nil
}

func (r *resource) EnableVersion(rcvID int) error {
	return r.toggleVersion(rcvID, true)
}

func (r *resource) DisableVersion(rcvID int) error {
	return r.toggleVersion(rcvID, false)
}

func (r *resource) PinVersion(rcvID int) (bool, error) {
	tx, err := r.conn.Begin()
	if err != nil {
		return false, err
	}
	defer Rollback(tx)
	var pinnedThroughConfig bool
	err = tx.QueryRow(`
		SELECT EXISTS (
			SELECT 1
			FROM resource_pins
			WHERE resource_id = $1
			AND config
		)`, r.id).Scan(&pinnedThroughConfig)
	if err != nil {
		return false, err
	}

	if pinnedThroughConfig {
		return false, ErrPinnedThroughConfig
	}

	// A version row id reaches only a version of the resource's own history.
	results, err := tx.Exec(`
	    INSERT INTO resource_pins(resource_id, version, comment_text, config)
			SELECT $1, rcv.version, '', false
			FROM resource_config_versions rcv
			WHERE rcv.id = $2
			AND rcv.resource_config_scope_id = (SELECT resource_config_scope_id FROM resources WHERE id = $1)
			ON CONFLICT (resource_id) DO UPDATE SET version=EXCLUDED.version`, r.id, rcvID)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}

	rowsAffected, err := results.RowsAffected()
	if err != nil {
		return false, err
	}

	if rowsAffected != 1 {
		return false, nil
	}

	err = requestScheduleForJobsUsingResource(tx, r.id)
	if err != nil {
		return false, err
	}

	err = tx.Commit()
	if err != nil {
		return false, err
	}

	r.conn.Bus().Notify(atc.ComponentLidarScanner)

	return true, nil
}

func (r *resource) UnpinVersion() error {
	tx, err := r.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	results, err := psql.Delete("resource_pins").
		Where(sq.Eq{"resource_pins.resource_id": r.id}).
		RunWith(tx).
		Exec()
	if err != nil {
		return err
	}

	rowsAffected, err := results.RowsAffected()
	if err != nil {
		return err
	}

	if rowsAffected != 1 {
		return NonOneRowAffectedError{rowsAffected}
	}

	err = requestScheduleForJobsUsingResource(tx, r.id)
	if err != nil {
		return err
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	r.conn.Bus().Notify(atc.ComponentLidarScanner)

	return nil
}

func (r *resource) toggleVersion(rcvID int, enable bool) error {
	tx, err := r.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	// A version row id reaches only a version of the resource's own history.
	var digest string
	err = tx.QueryRow(`
		SELECT COALESCE(rcv.version_md5, rcv.version_sha256)
		FROM resource_config_versions rcv
		WHERE rcv.id = $2
		AND rcv.resource_config_scope_id = (SELECT resource_config_scope_id FROM resources WHERE id = $1)
	`, r.id, rcvID).Scan(&digest)
	if err != nil {
		if err == sql.ErrNoRows {
			return ErrResourceVersionNotFound
		}
		return err
	}

	var results sql.Result
	if enable {
		results, err = tx.Exec(`
			DELETE FROM resource_disabled_versions
			WHERE resource_id = $1
			AND version_digest = $2
			`, r.id, digest)
	} else {
		results, err = tx.Exec(`
			INSERT INTO resource_disabled_versions (resource_id, version_digest)
			VALUES ($1, $2)
			`, r.id, digest)
	}
	if err != nil {
		return err
	}

	rowsAffected, err := results.RowsAffected()
	if err != nil {
		return err
	}

	if rowsAffected != 1 {
		return NonOneRowAffectedError{rowsAffected}
	}

	err = requestScheduleForJobsUsingResource(tx, r.id)
	if err != nil {
		return err
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	r.conn.Bus().Notify(atc.ComponentLidarScanner)

	return nil
}
