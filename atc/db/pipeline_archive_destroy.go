package db

import (
	"context"

	sq "github.com/Masterminds/squirrel"

	"github.com/concourse/concourse/atc"
)

func (p *pipeline) Archive() error {
	tx, err := p.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)
	if err = rejectPipelineRunPayloadMutation(tx, p.id, p.pipelineRunID); err != nil {
		return err
	}
	err = p.archive(tx)
	if err != nil {
		return err
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	p.conn.Bus().Notify(atc.ComponentCollectorPipelines)
	p.conn.Bus().Notify(atc.ComponentCollectorTaskCaches)

	return nil
}

func (p *pipeline) archive(tx Tx) error {
	_, err := psql.Update("pipelines").
		Set("archived", true).
		Set("last_updated", sq.Expr("now()")).
		Set("paused", true).
		Set("paused_by", "automatic-pipeline-archiver").
		Set("paused_at", sq.Expr("now()")).
		Set("version", 0).
		Where(sq.Eq{"id": p.id}).
		RunWith(tx).
		Exec()

	if err != nil {
		return err
	}

	for _, table := range pipelineObjectTables {
		err = clearConfigForPipelineObject(tx, p.id, table)
		if err != nil {
			return err
		}
	}

	return nil
}

func (p *pipeline) Destroy() error {
	_, err := p.destroy(false)
	return err
}

// DestroyWithRunHistory destroys the pipeline as Destroy does, except that a
// template with durable Run history is destroyed together with every one of
// its Runs: their builds and logs, payloads, task caches, input uploads and
// all their Run evidence, releasing the Runs' Hangar claims. It refuses while
// any Run of the template is active (ErrPipelineTemplateHasActiveRun) or an
// unsettled landing queue entry depends on one
// (ErrPipelineTemplateHasPendingLanding), and reports how many Runs it
// purged; a pipeline with no Runs purges none. A settled landing entry keeps
// its outcome but loses its link to the purged Runs.
func (p *pipeline) DestroyWithRunHistory() (int, error) {
	return p.destroy(true)
}

func (p *pipeline) destroy(purgeRunHistory bool) (int, error) {
	tx, err := p.conn.Begin()
	if err != nil {
		return 0, err
	}
	defer Rollback(tx)
	if purgeRunHistory {
		// The team comes first, as on every Run path (team FOR SHARE, then
		// the template, then its Runs). The team stays; SHARE keeps it from
		// being purged under us without excluding the team's other Runs.
		if err = tx.QueryRow(`SELECT id FROM teams WHERE id = $1 FOR SHARE`, p.teamID).Scan(new(int)); err != nil {
			return 0, err
		}
	}
	if err = rejectPipelineRunPayloadMutation(tx, p.id, p.pipelineRunID); err != nil {
		return 0, err
	}
	var template, hasRuns bool
	err = tx.QueryRow(`
		SELECT template, EXISTS (SELECT 1 FROM pipeline_runs WHERE template_pipeline_id = pipelines.id)
		FROM pipelines WHERE id = $1 FOR UPDATE
	`, p.id).Scan(&template, &hasRuns)
	if err != nil {
		return 0, err
	}
	purged := 0
	if template && hasRuns {
		if !purgeRunHistory {
			return 0, ErrPipelineTemplateHasRunHistory
		}
		if purged, err = purgeTemplateRuns(context.Background(), tx, p.id, p.teamID); err != nil {
			return 0, err
		}
	}
	if _, err = psql.Delete("pipelines").Where(sq.Eq{"id": p.id}).RunWith(tx).Exec(); err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}

	p.conn.Bus().Notify(atc.ComponentCollectorPipelines)

	return purged, nil
}

func clearConfigForPipelineObject(tx Tx, pipelineID int, tableName string) error {
	_, err := psql.Update(tableName).
		Set("config", nil).
		Set("nonce", nil).
		Where(sq.Eq{
			"pipeline_id": pipelineID,
		}).
		RunWith(tx).
		Exec()
	return err
}
