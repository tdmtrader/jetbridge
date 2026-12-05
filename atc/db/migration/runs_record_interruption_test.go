package migration_test

import (
	"database/sql"

	"github.com/concourse/concourse/atc/db/migration"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const runsRecordInterruptionVersion = 1789793173

// An interrupted Run records what it was lost with, and a landing queue's
// gate counts the Runs it admitted in place of interrupted ones (ADR-0017).
var _ = Describe("1789793173 lets a Run record its interruption", func() {
	var database *sql.DB

	BeforeEach(func() {
		database = postgresRunner.OpenDBAtVersion(runsRecordInterruptionVersion - 1)
		DeferCleanup(func() { Expect(database.Close()).To(Succeed()) })

		seedBypassingConstraints(database, `
			INSERT INTO pipeline_runs (id, template_pipeline_id, number, params, config_hash, status, created_by, completed_at, result_manifest)
				VALUES (1, 1, 1, '{}', 'hash', 'errored', 'someone', now(), '{}');
			INSERT INTO landing_gates (id, compose_run_id, ordinal, template, wait_seconds, attempts, no_verdicts)
				VALUES (1, 1, 0, 'gate-tests', 60, 2, 1);
		`)

		Expect(migration.NewMigrator(testLogger, database, nil).Up(nil, nil)).To(Succeed())
	})

	It("leaves every existing Run with no interruption", func() {
		var unset int
		Expect(database.QueryRow(`SELECT COUNT(*) FROM pipeline_runs WHERE interruption IS NULL`).Scan(&unset)).To(Succeed())
		Expect(unset).To(Equal(1))
	})

	It("leaves every existing gate with no interruption counted and its no-verdict count as it was", func() {
		var interruptions, noVerdicts int
		Expect(database.QueryRow(`SELECT interruptions, no_verdicts FROM landing_gates WHERE id = 1`).Scan(&interruptions, &noVerdicts)).To(Succeed())
		Expect(interruptions).To(BeZero())
		Expect(noVerdicts).To(Equal(1))
	})
})
