package db

import (
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"

	sq "github.com/Masterminds/squirrel"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db/encryption"
)

func saveResources(tx Tx, resources atc.ResourceConfigs, pipelineID int) (map[string]int, error) {
	if len(resources) == 0 {
		return nil, nil
	}
	insertQuery := psql.Insert("resources").
		Columns("name", "pipeline_id", "config", "active", "nonce", "type", "resource_config_id", "resource_config_scope_id").
		Suffix("ON CONFLICT (name, pipeline_id) DO UPDATE SET config = EXCLUDED.config, active = EXCLUDED.active, nonce = EXCLUDED.nonce, type = EXCLUDED.type, resource_config_id = EXCLUDED.resource_config_id, resource_config_scope_id = EXCLUDED.resource_config_scope_id").
		Suffix("RETURNING name, id")
	resourcesToPin := map[string][]byte{}
	detached := map[string]existingResource{}

	existingResources, err := existingResources(tx, pipelineID)
	if err != nil {
		return nil, nil
	}

	for _, resource := range resources {
		configPayload, err := json.Marshal(resource)
		if err != nil {
			return nil, err
		}

		es := tx.EncryptionStrategy()
		encryptedPayload, nonce, err := es.Encrypt(configPayload)
		if err != nil {
			return nil, err
		}
		values := []any{resource.Name, pipelineID, encryptedPayload, true, nonce, resource.Type}

		existing, exists := existingResources[resource.Name]

		if !exists {
			values = append(values, nil, nil)
		} else {
			configsDiffer, err := configsDifferent(resource, encryptedPayload, existing, es)
			if err != nil {
				return nil, err
			}
			if configsDiffer || resource.Type != existing.Type {
				values = append(values, nil, nil)
				detached[resource.Name] = existing
			} else {
				values = append(values, existing.ResourceConfigID, existing.ResourceConfigScopeID)
			}
		}

		if resource.Version != nil {
			version, err := json.Marshal(resource.Version)
			if err != nil {
				return nil, err
			}
			resourcesToPin[resource.Name] = version
		}

		insertQuery = insertQuery.Values(values...)
	}

	resourceNameToID := make(map[string]int)
	resourceIDs := []int{}

	rows, err := insertQuery.RunWith(tx).Query()
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			name string
			id   int
		)
		err = rows.Scan(&name, &id)
		if err != nil {
			return nil, err
		}
		resourceNameToID[name] = id
		resourceIDs = append(resourceIDs, id)
	}

	err = stampDetachedResources(tx, pipelineID, detached, resourceNameToID)
	if err != nil {
		return nil, err
	}

	err = resetResourcePins(tx, resourceIDs, resourcesToPin, resourceNameToID)
	if err != nil {
		return nil, err
	}
	return resourceNameToID, nil
}

// stampDetachedResources records the resources a save detached from their
// version histories (their source or type changed, or their pipeline was
// archived and is set again) as having left them, without waiting on any
// scope or config row (see stampLeftHistories): the save holds its
// pipeline's job rows, and a mover holds scopes while it schedules them.
func stampDetachedResources(tx Tx, pipelineID int, detached map[string]existingResource, resourceNameToID map[string]int) error {
	leaves := []leftHistory{}
	for name, existing := range detached {
		leave := leftHistory{resourceID: resourceNameToID[name]}
		if id, ok := existing.ResourceConfigID.(int64); ok {
			leave.configID = int(id)
		}
		if id, ok := existing.ResourceConfigScopeID.(int64); ok {
			leave.scopeID = int(id)
		}
		if leave.resourceID != 0 && (leave.configID != 0 || leave.scopeID != 0) {
			leaves = append(leaves, leave)
		}
	}
	if len(leaves) == 0 {
		return nil
	}

	var teamID int
	err := tx.QueryRow(`SELECT team_id FROM pipelines WHERE id = $1`, pipelineID).Scan(&teamID)
	if err != nil {
		return err
	}

	return stampLeftHistories(tx, teamID, leaves)
}

type existingResource struct {
	Type                  string
	ConfigBlob            string
	Nonce                 *string
	ResourceConfigID      any
	ResourceConfigScopeID any
}

func existingResources(tx Tx, pipelineID int) (map[string]existingResource, error) {
	rows, err := psql.Select("name", "config", "type", "nonce", "resource_config_id", "resource_config_scope_id").
		From("resources").
		Where(sq.Eq{"pipeline_id": pipelineID}).
		RunWith(tx).
		Query()
	if err != nil {
		return nil, err
	}
	defer Close(rows)

	resources := map[string]existingResource{}

	for rows.Next() {
		var configBlob, nonce sql.NullString
		var rcID, rcScopeID sql.NullInt64
		var name string
		r := &existingResource{}
		err = rows.Scan(&name, &configBlob, &r.Type, &nonce, &rcID, &rcScopeID)
		if err != nil {
			return nil, err
		}

		if nonce.Valid {
			r.Nonce = &nonce.String
		}

		if configBlob.Valid {
			r.ConfigBlob = configBlob.String
		}

		r.ResourceConfigID, _ = rcID.Value()
		r.ResourceConfigScopeID, _ = rcScopeID.Value()
		resources[name] = *r
	}

	return resources, nil
}

func configsDifferent(resourceConfig atc.ResourceConfig, encryptedBlob string, existing existingResource, es encryption.Strategy) (bool, error) {
	if encryptedBlob == existing.ConfigBlob {
		return false, nil
	}

	// Archived pipelines may have a NULL existing config
	if existing.ConfigBlob == "" {
		return true, nil
	}

	decryptedConfig, err := es.Decrypt(existing.ConfigBlob, existing.Nonce)
	if err != nil {
		return false, err
	}

	existingConfig := atc.ResourceConfig{}
	if string(decryptedConfig) != "" {
		err = json.Unmarshal(decryptedConfig, &existingConfig)
		if err != nil {
			return false, err
		}
	}

	return mapHash(resourceConfig.Source) != mapHash(existingConfig.Source), nil
}

func resetResourcePins(tx Tx, resourceIDs []int, resourcesToPin map[string][]byte, resourceNameToID map[string]int) error {
	ids := []string{}
	for _, resourceID := range resourceIDs {
		ids = append(ids, strconv.Itoa(resourceID))
	}
	_, err := psql.Delete("resource_pins").
		Where(sq.Eq{"config": true}).
		Where(sq.Expr(`resource_id IN (` + strings.Join(ids, ",") + `)`)).
		RunWith(tx).
		Exec()
	if err != nil {
		return err
	}
	if len(resourcesToPin) > 0 {
		pinQuery := psql.Insert("resource_pins").
			Columns("resource_id", "version", "comment_text", "config").
			Suffix("ON CONFLICT (resource_id) DO UPDATE SET version = EXCLUDED.version, comment_text = EXCLUDED.comment_text, config = true")

		for resource, version := range resourcesToPin {
			pinQuery = pinQuery.Values(resourceNameToID[resource], version, "", true)
		}

		_, err = pinQuery.RunWith(tx).Exec()
		return err
	}
	return nil
}
