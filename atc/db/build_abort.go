package db

import (
	sq "github.com/Masterminds/squirrel"
)

// MarkAsAborted sets the build's aborted flag and sends a notification on the
// build abort channel. The aborted flag ensures that AbortSignal listeners
// detect the abort even if they miss the initial notification.
// Setting aborted also makes Start() return false if the build hasn't started yet.
func (b *build) MarkAsAborted() error {
	tx, err := b.conn.Begin()
	if err != nil {
		return err
	}

	defer Rollback(tx)

	var cancelling bool
	if b.pipelineRunID != 0 {
		run, err := lockPipelineRun(tx, b.pipelineRunID)
		if err != nil {
			return err
		}
		cancelling = run.CancellationRequested()
	}

	_, err = psql.Update("builds").
		Set("aborted", true).
		Where(sq.Eq{"id": b.id}).
		RunWith(tx).
		Exec()
	if err != nil {
		return err
	}

	if b.status == BuildStatusPending && !cancelling {
		err = requestSchedule(tx, b.jobID)
		if err != nil {
			return err
		}
	}

	err = tx.Commit()
	if err != nil {
		return err
	}

	return b.conn.Bus().Notify(buildAbortChannel(b.id))
}

// IsAbortedInDB reads the build's aborted flag straight from the database.
//
// It is the read a signal watcher wants: unlike Reload it writes nothing back
// to the build, so it is safe to call repeatedly while another goroutine is
// reading the same build, and unlike IsAborted it does not answer from a row
// loaded before the abort happened.
func (b *build) IsAbortedInDB() (bool, error) {
	var aborted bool
	err := psql.Select("aborted").
		From("builds").
		Where(sq.Eq{"id": b.id}).
		RunWith(b.conn).
		QueryRow().
		Scan(&aborted)
	if err != nil {
		return false, err
	}

	return aborted, nil
}

// AbortSignal returns a NotifySignal that fires when the build is marked as
// aborted. The caller should check IsAbortedInDB() after each signal to
// confirm the abort, since signals may be spurious, and once before waiting,
// since the signal only carries aborts that arrive after it was registered.
// The returned unlisten function must be called when done to clean up the
// listener.
func (b *build) AbortSignal() (*NotifySignal, func(), error) {
	channel := buildAbortChannel(b.id)
	signal, err := b.conn.Bus().ListenSignal(channel)
	if err != nil {
		return nil, nil, err
	}
	unlisten := func() {
		_ = b.conn.Bus().UnlistenSignal(channel, signal)
	}
	return signal, unlisten, nil
}
