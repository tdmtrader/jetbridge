package migration_test

import (
	"database/sql"

	"github.com/concourse/concourse/atc/db/migration"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const runExecutionsCloseLostVersion = 1789793174

// An exact execution may be closed as lost, and a landing entry counts the
// compose Runs admitted in place of interrupted ones (ADR-0017).
var _ = Describe("1789793174 lets a Run execution be closed as lost", func() {
	var database *sql.DB

	BeforeEach(func() {
		database = postgresRunner.OpenDBAtVersion(runExecutionsCloseLostVersion - 1)
		DeferCleanup(func() { Expect(database.Close()).To(Succeed()) })

		seedBypassingConstraints(database, `
			INSERT INTO landing_entries (id, queue_id, entry_id, commit) VALUES (1, 1, 'change-1', 'abc');
			INSERT INTO pipeline_run_execution_closures (execution_id, execution_fence, classification, observation)
				VALUES ('7b0e0c7e-0000-4000-8000-000000000001', 1, 'authoritative_finish', '{}');
		`)

		Expect(migration.NewMigrator(testLogger, database, nil).Up(nil, nil)).To(Succeed())
	})

	It("leaves every existing closure as it was and every existing entry with no compose interruption counted", func() {
		var classification string
		Expect(database.QueryRow(`SELECT classification FROM pipeline_run_execution_closures`).Scan(&classification)).To(Succeed())
		Expect(classification).To(Equal("authoritative_finish"))
		var interruptions int
		Expect(database.QueryRow(`SELECT compose_interruptions FROM landing_entries WHERE id = 1`).Scan(&interruptions)).To(Succeed())
		Expect(interruptions).To(BeZero())
	})

	It("still refuses a closure of a classification it does not know", func() {
		_, err := database.Exec(`SET session_replication_role = replica`)
		Expect(err).NotTo(HaveOccurred())
		_, err = database.Exec(`INSERT INTO pipeline_run_execution_closures (execution_id, execution_fence, classification, observation)
			VALUES ('7b0e0c7e-0000-4000-8000-000000000002', 1, 'unresolved', '{}')`)
		Expect(err).To(MatchError(ContainSubstring("pipeline_run_execution_closures_classification_check")))
		_, err = database.Exec(`INSERT INTO pipeline_run_execution_closures (execution_id, execution_fence, classification, observation)
			VALUES ('7b0e0c7e-0000-4000-8000-000000000003', 1, 'lost', '{}')`)
		Expect(err).NotTo(HaveOccurred())
	})
})
