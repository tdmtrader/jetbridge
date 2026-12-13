package migration_test

import (
	"context"
	"database/sql"

	"github.com/concourse/concourse/atc/db/migration"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const buildsLostRunMayBeAliveVersion = 1789793175

// A build says, whatever status it ends with, that a lost run of one of its
// steps may be alive (ADR-0017).
var _ = Describe("1789793175 lets any build say a lost run of it may be alive", func() {
	var database *sql.DB

	BeforeEach(func() {
		database = postgresRunner.OpenDBAtVersion(buildsLostRunMayBeAliveVersion - 1)
		DeferCleanup(func() { Expect(database.Close()).To(Succeed()) })

		seedBypassingConstraints(database, `
			INSERT INTO builds (id, name, status, team_id) VALUES (1, '1', 'succeeded', 1);
		`)

		Expect(migration.NewMigrator(testLogger, database, nil).Up(nil, nil)).To(Succeed())
	})

	It("leaves every existing build saying no such thing", func() {
		var alive bool
		Expect(database.QueryRow(`SELECT lost_run_may_be_alive FROM builds WHERE id = 1`).Scan(&alive)).To(Succeed())
		Expect(alive).To(BeFalse())
	})

	// A web that predates the column inserts builds without naming it, and
	// its builds say nothing; and no build can be left saying neither.
	It("gives a build made without the column the default, and refuses one that says neither", func() {
		// One connection: the setting is the session's, and a pool may hand
		// the next statement another.
		conn, err := database.Conn(context.Background())
		Expect(err).NotTo(HaveOccurred())
		defer conn.Close()
		_, err = conn.ExecContext(context.Background(), `SET session_replication_role = replica`)
		Expect(err).NotTo(HaveOccurred())
		_, err = conn.ExecContext(context.Background(), `INSERT INTO builds (id, name, status, team_id) VALUES (2, '2', 'started', 1)`)
		Expect(err).NotTo(HaveOccurred())
		var alive bool
		Expect(conn.QueryRowContext(context.Background(), `SELECT lost_run_may_be_alive FROM builds WHERE id = 2`).Scan(&alive)).To(Succeed())
		Expect(alive).To(BeFalse())

		_, err = conn.ExecContext(context.Background(), `UPDATE builds SET lost_run_may_be_alive = NULL WHERE id = 2`)
		Expect(err).To(MatchError(ContainSubstring("lost_run_may_be_alive")))
	})
})
