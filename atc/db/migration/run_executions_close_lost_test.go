package migration_test

import (
	"context"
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
		// One connection: the setting is the session's, and a pool may hand
		// the next statement another.
		conn, err := database.Conn(context.Background())
		Expect(err).NotTo(HaveOccurred())
		defer conn.Close()
		_, err = conn.ExecContext(context.Background(), `SET session_replication_role = replica`)
		Expect(err).NotTo(HaveOccurred())
		_, err = conn.ExecContext(context.Background(), `INSERT INTO pipeline_run_execution_closures (execution_id, execution_fence, classification, observation)
			VALUES ('7b0e0c7e-0000-4000-8000-000000000002', 1, 'unresolved', '{}')`)
		Expect(err).To(MatchError(ContainSubstring("pipeline_run_execution_closures_classification_check")))
		_, err = conn.ExecContext(context.Background(), `INSERT INTO pipeline_run_execution_closures (execution_id, execution_fence, classification, observation)
			VALUES ('7b0e0c7e-0000-4000-8000-000000000003', 1, 'lost', '{}')`)
		Expect(err).NotTo(HaveOccurred())
	})
})

// Every closure there is satisfied the narrower check 1789793174 replaces, in
// the transaction that replaces it, so none needs to be read: the check is
// added unvalidated, and the table is not scanned while it is locked against
// everything. 1789793176 validates it under a lock that readers and writers
// pass.
var _ = Describe("1789793176 validates the check on a Run execution's closure", func() {
	It("finds it unvalidated, and leaves it validated", func() {
		database := postgresRunner.OpenDBAtVersion(runExecutionsCloseLostVersion)
		DeferCleanup(func() { Expect(database.Close()).To(Succeed()) })
		validated := func() bool {
			GinkgoHelper()
			var valid bool
			Expect(database.QueryRow(`SELECT convalidated FROM pg_constraint
				WHERE conname = 'pipeline_run_execution_closures_classification_check'`).Scan(&valid)).To(Succeed())
			return valid
		}
		Expect(validated()).To(BeFalse(), "the migration that replaces the check validated it, scanning the table under its exclusive lock")

		Expect(migration.NewMigrator(testLogger, database, nil).Up(nil, nil)).To(Succeed())
		Expect(validated()).To(BeTrue())
	})
})
