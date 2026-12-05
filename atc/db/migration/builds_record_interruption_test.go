package migration_test

import (
	"database/sql"
	"errors"

	"github.com/concourse/concourse/atc/db/migration"
	"github.com/jackc/pgx/v5/pgconn"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const buildsRecordInterruptionVersion = 1789793172

// A build lost with its node records the interruption, and the rerun made
// for it automatically names the build it reruns (ADR-0016).
var _ = Describe("1789793172 lets a build record its interruption", func() {
	var database *sql.DB

	BeforeEach(func() {
		database = postgresRunner.OpenDBAtVersion(buildsRecordInterruptionVersion - 1)
		DeferCleanup(func() { Expect(database.Close()).To(Succeed()) })

		seedBypassingConstraints(database, `
			INSERT INTO teams (id, name) VALUES (1, 'main');
			INSERT INTO builds (id, name, status, team_id) VALUES (1, '1', 'errored', 1), (2, '1.1', 'pending', 1), (3, '1.2', 'pending', 1);
		`)

		Expect(migration.NewMigrator(testLogger, database, nil).Up(nil, nil)).To(Succeed())
	})

	It("leaves every existing build with no interruption and no interrupted build", func() {
		var unset int
		Expect(database.QueryRow(`
			SELECT COUNT(*) FROM builds WHERE interruption IS NULL AND interrupted_build_id IS NULL
		`).Scan(&unset)).To(Succeed())
		Expect(unset).To(Equal(3))
	})

	It("stores an interruption as JSON", func() {
		_, err := database.Exec(`UPDATE builds SET interruption = '{"reason":"preempted","node":"spot-1"}' WHERE id = 1`)
		Expect(err).NotTo(HaveOccurred())

		var node string
		Expect(database.QueryRow(`SELECT interruption->>'node' FROM builds WHERE id = 1`).Scan(&node)).To(Succeed())
		Expect(node).To(Equal("spot-1"))
	})

	It("refuses a second automatic rerun of one interrupted build", func() {
		_, err := database.Exec(`UPDATE builds SET interrupted_build_id = 1 WHERE id = 2`)
		Expect(err).NotTo(HaveOccurred())

		_, err = database.Exec(`UPDATE builds SET interrupted_build_id = 1 WHERE id = 3`)
		var pgErr *pgconn.PgError
		Expect(errors.As(err, &pgErr)).To(BeTrue(), "%v", err)
		Expect(pgErr.Code).To(Equal("23505"), pgErr.Message)
	})
})
