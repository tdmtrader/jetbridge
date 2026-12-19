package db

import (
	"database/sql"
	"encoding/json"
	"fmt"

	sq "github.com/Masterminds/squirrel"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/util"
)

func (b *build) refreshEventIdSeq(runner sq.Runner) error {
	var currentEventId sql.NullInt64
	err := psql.Select("max(event_id)").
		From(b.eventsTable()).
		Where(sq.Eq{"build_id": b.id}).
		RunWith(runner).
		QueryRow().
		Scan(&currentEventId)
	if err != nil {
		return err
	}

	seqIdInit := 0
	if currentEventId.Valid {
		seqIdInit = int(currentEventId.Int64) + 1
	}
	b.eventIdSeq = util.NewSequenceGenerator(seqIdInit)
	return nil
}

func (b *build) Events(from uint) (EventSource, error) {
	return newBuildEventSource(
		b.id,
		b.eventsTable(),
		b.conn,
		from,
		func(tx Tx, buildID int) (bool, error) {
			completed := false
			err := psql.Select("completed").
				From("builds").
				Where(sq.Eq{"id": buildID}).
				RunWith(tx).
				QueryRow().
				Scan(&completed)
			if err != nil {
				return false, err
			}
			return completed, nil
		},
	)
}

func (b *build) SaveEvent(event atc.Event) error {
	tx, err := b.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	err = b.saveEvent(tx, event)
	if err != nil {
		return err
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	return b.conn.Bus().Notify(buildEventsChannel(b.id))
}

func (b *build) saveEvent(tx Tx, event atc.Event) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}

	if b.eventIdSeq == nil {
		err = b.refreshEventIdSeq(tx)
		if err != nil {
			return err
		}
	}

	_, err = psql.Insert(b.eventsTable()).
		Columns("event_id", "build_id", "type", "version", "payload").
		Values(b.eventIdSeq.Next(), b.id, string(event.EventType()), string(event.Version()), payload).
		RunWith(tx).
		Exec()
	return err
}

func (b *build) eventsTable() string {
	if b.isForCheck() {
		return "check_build_events"
	}
	// A run payload has no pipeline_build_events partition of its own, so any
	// build living in one belongs in the team partition.
	if b.pipelineRunID != 0 || b.payloadPipelineRunID != 0 {
		return fmt.Sprintf("team_build_events_%d", b.teamID)
	}
	if b.pipelineID != 0 {
		return fmt.Sprintf("pipeline_build_events_%d", b.pipelineID)
	}
	return fmt.Sprintf("team_build_events_%d", b.teamID)
}

const buildEventChannelPrefix = "build_events_"

func buildEventsChannel(buildID int) string {
	return fmt.Sprintf("%s%d", buildEventChannelPrefix, buildID)
}
