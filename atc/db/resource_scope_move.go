package db

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"time"

	"code.cloudfoundry.org/lager/v3"
	sq "github.com/Masterminds/squirrel"

	"github.com/concourse/concourse/atc"
)

func (r *resource) SetResourceConfigScope(scope ResourceConfigScope) error {
	tx, err := r.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	changed, err := setResourceConfigScopeForResource(tx, scope, sq.Eq{"id": r.id})
	if err != nil {
		return err
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	if changed {
		r.conn.Bus().Notify(atc.ComponentLidarScanner)
	}

	return nil
}

func setResourceConfigScopeForResource(tx Tx, scope ResourceConfigScope, pred any, args ...any) (bool, error) {
	// Only a resource that is actually moving is locked: a check points its
	// resource at the scope it already has far more often than at a new one.
	// It is locked FOR NO KEY UPDATE, the strength of the UPDATE below, so a
	// foreign key on the resource (FOR KEY SHARE, as the scheduler's next
	// build inputs take it while holding a job this move then schedules)
	// does not wait for the move.
	var resourceID int
	var oldConfigID, oldScopeID sql.NullInt64
	err := psql.Select("id", "resource_config_id", "resource_config_scope_id").
		From("resources").
		Where(pred, args...).
		Where(sq.Or{
			sq.Eq{"resource_config_id": nil},
			sq.Eq{"resource_config_scope_id": nil},
			sq.NotEq{"resource_config_id": scope.ResourceConfig().ID()},
			sq.NotEq{"resource_config_scope_id": scope.ID()},
		}).
		Suffix("FOR NO KEY UPDATE").
		RunWith(tx).
		QueryRow().
		Scan(&resourceID, &oldConfigID, &oldScopeID)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}

	// Both scopes are locked, in id order, before the resource row points at
	// the new one: that update takes the new scope FOR KEY SHARE through the
	// foreign key, and two resources moving into it together would otherwise
	// each hold that and wait to lock it for the carry. Resources leaving the
	// old scope take turns, so the last one out sees that it is the last.
	moving := oldScopeID.Valid && int(oldScopeID.Int64) != scope.ID()
	if moving {
		err = lockScopes(tx, int(oldScopeID.Int64), scope.ID())
		if err != nil {
			return false, err
		}
	}

	_, err = psql.Update("resources").
		Set("resource_config_id", scope.ResourceConfig().ID()).
		Set("resource_config_scope_id", scope.ID()).
		Where(sq.Eq{"id": resourceID}).
		RunWith(tx).
		Exec()
	if err != nil {
		return false, err
	}

	if moving {
		// The resource leaves its old history: stamp when, and that it was
		// the one, before the carry may deprecate it. The old scope is the
		// resource's team's (the store refuses any other), and so is the new.
		var teamID int
		err = tx.QueryRow(`
			SELECT p.team_id FROM resources r JOIN pipelines p ON p.id = r.pipeline_id WHERE r.id = $1
		`, resourceID).Scan(&teamID)
		if err != nil {
			return false, err
		}

		err = stampLeftHistories(tx, teamID, []leftHistory{{
			resourceID: resourceID,
			configID:   int(oldConfigID.Int64),
			scopeID:    int(oldScopeID.Int64),
		}})
		if err != nil {
			return false, err
		}

		err = carryVersionHistoryForward(tx, resourceID, int(oldScopeID.Int64), scope)
		if err != nil {
			return false, err
		}
	}

	err = requestScheduleForJobsUsingResource(tx, resourceID)
	if err != nil {
		return false, err
	}

	return true, nil
}

// leftHistory is a resource leaving the config and scope it pointed at.
type leftHistory struct {
	resourceID int
	configID   int
	scopeID    int
}

// stampLeftHistories records resources leaving their version histories, all
// of one team. Each old config's last_referenced is set to now, the clock the
// config collector keeps a version history by, and each old live shared
// scope of the team names the resource that left it last
// (deprecated_from_resource_id), without being deprecated: the resource may
// list it and copy its history back (CopyVersionsFromScope), and a resource
// of the team that returns to the config finds it as it is.
//
// Inside the transaction every row is taken FOR NO KEY UPDATE SKIP LOCKED, so
// this never waits. A pipeline save calls it while holding its pipeline's job
// rows, and a mover holds scopes while it schedules those jobs.
//
// A config row someone else holds is not stamped inside the transaction. Its
// holder need not be bumping the clock: a put finding the config
// (SaveOutput) and a get's cache lookup hold it FOR SHARE and leave
// last_referenced as it is, which for a resource only put to, or never
// checked, may be past the history grace. So each config skipped here is
// stamped again once the transaction has committed, by a plain UPDATE that
// waits for the holder with nothing of this transaction held, and whose
// failure is logged, not returned: the leave has committed. The UPDATE waits
// for leftConfigStampTimeout at most, so a holder that never lets go parks
// the leaving call (and its pooled connection) only that long; then the
// stamp is skipped and logged. A collector pass that starts in the instant
// between that commit and that UPDATE, or after a skipped stamp, on a config
// already past the grace, can still delete it.
//
// A scope row someone else holds (a move, a copy, a last-check update; a
// version writer holds it only FOR KEY SHARE, which does not conflict) is
// left unstamped: the history is kept but not listed for this resource. A
// mover already holds both its scopes, so its own stamp is never skipped.
//
// The pointer's foreign key is ON DELETE SET NULL, and it now names live
// shared scopes too, so deleting the resource (a pipeline or team destroy)
// also writes those scopes. Such a delete waits for a move, a copy or a
// last-check update holding one of them, and it can be chosen as the victim of
// a deadlock against a mover holding the same two scopes. Postgres aborts one
// side and nothing hangs.
func stampLeftHistories(tx Tx, teamID int, leaves []leftHistory) error {
	if len(leaves) == 0 {
		return nil
	}

	configIDs := []int{}
	for _, leave := range leaves {
		if leave.configID != 0 {
			configIDs = append(configIDs, leave.configID)
		}
	}
	if len(configIDs) > 0 {
		query, args, err := psql.Select("id").
			From("resource_configs").
			Where(sq.Eq{"id": configIDs}).
			OrderBy("id").
			Suffix("FOR NO KEY UPDATE SKIP LOCKED").
			ToSql()
		if err != nil {
			return err
		}
		rows, err := tx.Query(`
			WITH stamped AS (`+query+`)
			UPDATE resource_configs SET last_referenced = now()
			FROM stamped WHERE resource_configs.id = stamped.id
			RETURNING resource_configs.id
		`, args...)
		if err != nil {
			return err
		}
		stamped := map[int]bool{}
		for rows.Next() {
			var id int
			if err := rows.Scan(&id); err != nil {
				Close(rows)
				return err
			}
			stamped[id] = true
		}
		Close(rows)
		if err := rows.Err(); err != nil {
			return err
		}

		skipped := []int{}
		for _, id := range configIDs {
			if !stamped[id] && !slices.Contains(skipped, id) {
				skipped = append(skipped, id)
			}
		}
		if len(skipped) > 0 {
			tx.afterCommit(func(conn DbConn, logger lager.Logger) {
				stampConfigsAfterCommit(conn, logger, skipped)
			})
		}
	}

	// One resource per scope: several leaving one scope in a pipeline save
	// name the last of them.
	leftBy := map[int]int{}
	for _, leave := range leaves {
		if leave.scopeID != 0 {
			leftBy[leave.scopeID] = leave.resourceID
		}
	}
	for _, scopeID := range slices.Sorted(maps.Keys(leftBy)) {
		_, err := tx.Exec(`
			WITH stamped AS (
				SELECT id FROM resource_config_scopes
				WHERE id = $1
				AND team_id = $3
				AND resource_id IS NULL
				AND deprecated_at IS NULL
				FOR NO KEY UPDATE SKIP LOCKED
			)
			UPDATE resource_config_scopes SET deprecated_from_resource_id = $2
			FROM stamped WHERE resource_config_scopes.id = stamped.id
		`, scopeID, leftBy[scopeID], teamID)
		if err != nil {
			return err
		}
	}

	return nil
}

// leftConfigStampTimeout bounds stampConfigsAfterCommit's wait for a
// config's holder. The leaving call (a save, a check's move, a put) waits that
// long at most, holding one pooled connection.
const leftConfigStampTimeout = 10 * time.Second

// stampConfigsAfterCommit sets the last_referenced of configs a committed
// leave could not stamp (see stampLeftHistories). It waits for whoever holds
// them, holding nothing itself, for leftConfigStampTimeout at most; past that
// the stamp is skipped and logged, like any other failure. A config already
// gone is left gone.
func stampConfigsAfterCommit(conn DbConn, logger lager.Logger, configIDs []int) {
	ctx, cancel := context.WithTimeout(context.Background(), leftConfigStampTimeout)
	defer cancel()

	_, err := psql.Update("resource_configs").
		Set("last_referenced", sq.Expr("now()")).
		Where(sq.Eq{"id": configIDs}).
		RunWith(conn).
		ExecContext(ctx)
	if err != nil && logger != nil {
		logger.Error("failed-to-stamp-left-resource-configs", err, lager.Data{"resource-config-ids": configIDs})
	}
}

// carryVersionHistoryForward keeps a resource's version history when the image
// version of its custom resource type changes. The resource's config is keyed
// on the type's resource cache, so a new image version means a new config and
// a new, empty global scope, though the resource itself is unchanged. The old
// scope's versions are merged into the new scope (see copyVersionsIntoScopeTx),
// and the old scope is deprecated once no active resource or resource type
// still uses it, so it outlives its config's grace period by the
// deprecated-scope grace period. The caller holds the resource and both
// scopes.
//
// The two type images must be versions of the same image: the same type
// config (base type, or parent type image, and source) and the same params.
// Saving the pipeline detaches a resource whose own source or type name
// changed, but not one whose type's source changed, and a type on another
// image is not this resource's history: its checks may have found anything.
// A resolved type is keyed on its image's repository and digest alone
// (PinnedImage), so this is "the same repository": whoever can push to it,
// or select an older digest of it, chooses the destination. Both scopes are
// the resource's team's (a version history belongs to one team, ADR-0012),
// so whatever is carried is written only into that team's history, and the
// old scope's users that keep it live are only that team's.
func carryVersionHistoryForward(tx Tx, resourceID int, oldScopeID int, newScope ResourceConfigScope) error {
	if newScope.ResourceID() != nil {
		return nil
	}

	var oldConfigID int
	err := tx.QueryRow(`
		SELECT resource_config_id FROM resource_config_scopes
		WHERE id = $1 AND resource_id IS NULL
	`, oldScopeID).Scan(&oldConfigID)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}

	sameImage, err := onlyTypeImageVersionDiffers(tx, oldConfigID, newScope.ResourceConfig().ID())
	if err != nil {
		return err
	}

	if !sameImage {
		return nil
	}

	_, err = copyVersionsIntoScopeTx(tx, newScope.ID(), oldScopeID)
	if err != nil {
		return err
	}

	_, err = tx.Exec(`
		UPDATE resource_config_scopes
		SET deprecated_at = now(), deprecated_from_resource_id = $2
		WHERE id = $1
		AND deprecated_at IS NULL
		AND NOT EXISTS (
			SELECT 1 FROM resources r
			WHERE r.resource_config_scope_id = $1 AND r.active
		)
		AND NOT EXISTS (
			SELECT 1 FROM resource_types rt
			JOIN pipelines p ON p.id = rt.pipeline_id
			JOIN resource_config_scopes s ON s.id = $1
			WHERE rt.resource_config_id = $3 AND rt.active
			AND p.team_id = s.team_id
		)
	`, oldScopeID, resourceID, oldConfigID)
	return err
}

// onlyTypeImageVersionDiffers says whether two resource configs are the same
// resource on two versions of one custom type image: different configs with
// the same source, each on a resource cache of the same type-image config
// (base type, or parent type image, and type source) with the same params.
// Only then is one's version history the other's.
func onlyTypeImageVersionDiffers(tx Tx, configID, otherConfigID int) (bool, error) {
	var differs bool
	err := tx.QueryRow(`
		SELECT EXISTS (
			SELECT 1
			FROM resource_configs config
			JOIN resource_configs other_config ON other_config.id = $2
			JOIN resource_caches image ON image.id = config.resource_cache_id
			JOIN resource_caches other_image ON other_image.id = other_config.resource_cache_id
			WHERE config.id = $1
			AND config.id <> other_config.id
			AND config.source_hash = other_config.source_hash
			AND image.resource_config_id = other_image.resource_config_id
			AND image.params_hash = other_image.params_hash
		)
	`, configID, otherConfigID).Scan(&differs)
	return differs, err
}
