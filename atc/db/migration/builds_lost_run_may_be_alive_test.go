package migration_test

import (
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

	It("keeps the word once a build says it", func() {
		_, err := database.Exec(`UPDATE builds SET lost_run_may_be_alive = true WHERE id = 1`)
		Expect(err).NotTo(HaveOccurred())
		var alive bool
		Expect(database.QueryRow(`SELECT lost_run_may_be_alive FROM builds WHERE id = 1`).Scan(&alive)).To(Succeed())
		Expect(alive).To(BeTrue())
	})
})
