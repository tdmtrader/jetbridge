package migration_test

import (
	"database/sql"
	"encoding/json"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	"github.com/concourse/concourse/atc/db/migration"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	signingKeyNonceVersion = 1789793169
	signingKeyJWK          = `{"kty":"oct","kid":"k1","k":"c2lnbmluZy1rZXktc2VjcmV0"}`
)

var _ = Describe("idtoken signing key encryption", func() {
	var conn *sql.DB

	BeforeEach(func() {
		var err error
		conn, err = sql.Open("pgx", postgresRunner.DataSourceName())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(conn.Close)
	})

	stored := func(kid string) (string, *string) {
		GinkgoHelper()
		var (
			jwk   string
			nonce *string
		)
		Expect(conn.QueryRow(`SELECT jwk, nonce FROM signing_keys WHERE kid = $1`, kid).Scan(&jwk, &nonce)).To(Succeed())
		return jwk, nonce
	}

	It("adds a nullable nonce, so a web that predates it still inserts and reads keys", func() {
		Expect(migration.NewMigrator(testLogger, conn, nil).Up(nil, nil)).To(Succeed())

		_, err := conn.Exec(`INSERT INTO signing_keys (kid, kty, jwk) VALUES ('k1', 'RSA', $1)`, signingKeyJWK)
		Expect(err).NotTo(HaveOccurred())

		var raw []byte
		Expect(conn.QueryRow(`SELECT jwk FROM signing_keys WHERE kid = 'k1'`).Scan(&raw)).To(Succeed())
		Expect(raw).To(MatchJSON(signingKeyJWK))
		_, nonce := stored("k1")
		Expect(nonce).To(BeNil())
	})

	// A 0.4.4 web keeps running through the rolling upgrade. pgx caches its
	// statements as prepared statements per connection, and Postgres refuses
	// a cached plan whose result type the migration changed.
	It("keeps a running web's cached signing key statements working across the upgrade", func() {
		previous := postgresRunner.OpenDBAtVersion(signingKeyNonceVersion - 1)
		DeferCleanup(previous.Close)
		previous.SetMaxIdleConns(1)

		// The statements signing_key_factory.go and signing_key.go issued
		// before the nonce, verbatim.
		insert := `INSERT INTO signing_keys (kid,kty,jwk) VALUES ($1,$2,$3)`
		all := `SELECT jwk, created_at FROM signing_keys ORDER BY created_at ASC`
		newest := `SELECT jwk, created_at FROM signing_keys WHERE kty = $1 ORDER BY created_at DESC LIMIT 1`
		remove := `DELETE FROM signing_keys WHERE kid = $1`
		exercise := func(kid string) {
			GinkgoHelper()
			_, err := previous.Exec(insert, kid, "RSA", signingKeyJWK)
			Expect(err).NotTo(HaveOccurred())
			var (
				raw       []byte
				createdAt time.Time
			)
			rows, err := previous.Query(all)
			Expect(err).NotTo(HaveOccurred())
			for rows.Next() {
				Expect(rows.Scan(&raw, &createdAt)).To(Succeed())
				Expect(raw).To(MatchJSON(signingKeyJWK))
			}
			Expect(rows.Err()).NotTo(HaveOccurred())
			Expect(rows.Close()).To(Succeed())
			Expect(previous.QueryRow(newest, "RSA").Scan(&raw, &createdAt)).To(Succeed())
			Expect(raw).To(MatchJSON(signingKeyJWK))
			_, err = previous.Exec(remove, kid)
			Expect(err).NotTo(HaveOccurred())
		}

		exercise("before")
		Expect(migration.NewMigrator(testLogger, conn, nil).Up(nil, nil)).To(Succeed())
		exercise("after")
	})

	It("rotates an encrypted signing key with the rest of the database, and decrypts it when the key is removed", func() {
		migrator := migration.NewMigrator(testLogger, conn, nil)
		Expect(migrator.Up(nil, nil)).To(Succeed())
		first := createKey("AES256Key-32Characters1234567890")
		second := createKey("AES256Key-32Characters0987654321")

		ciphertext, nonce, err := first.Encrypt([]byte(signingKeyJWK))
		Expect(err).NotTo(HaveOccurred())
		_, err = conn.Exec(`INSERT INTO signing_keys (kid, kty, jwk, nonce) VALUES ('k1', 'RSA', $1, $2)`, storedCiphertext(ciphertext), nonce)
		Expect(err).NotTo(HaveOccurred())

		Expect(migrator.Up(second, first)).To(Succeed())
		jwk, nonce := stored("k1")
		Expect(nonce).NotTo(BeNil())
		Expect(jwk).NotTo(ContainSubstring("c2lnbmluZy1rZXktc2VjcmV0"))
		plaintext, err := second.Decrypt(ciphertextOf(jwk), nonce)
		Expect(err).NotTo(HaveOccurred())
		Expect(plaintext).To(MatchJSON(signingKeyJWK))

		Expect(migrator.Up(nil, second)).To(Succeed())
		jwk, nonce = stored("k1")
		Expect(nonce).To(BeNil())
		Expect(jwk).To(MatchJSON(signingKeyJWK))
	})

	// A web one release back (0.4.5 on) decrypts a signing key, so the
	// start-up pass encrypts the plaintext ones a database was upgraded with.
	It("encrypts a plaintext signing key on start when a key is configured, keeping the key", func() {
		migrator := migration.NewMigrator(testLogger, conn, nil)
		Expect(migrator.Up(nil, nil)).To(Succeed())
		_, err := conn.Exec(`INSERT INTO signing_keys (kid, kty, jwk) VALUES ('k1', 'RSA', $1)`, signingKeyJWK)
		Expect(err).NotTo(HaveOccurred())
		key := createKey("AES256Key-32Characters1234567890")

		Expect(migrator.Up(key, nil)).To(Succeed())

		jwk, nonce := stored("k1")
		Expect(nonce).NotTo(BeNil())
		Expect(jwk).NotTo(ContainSubstring("c2lnbmluZy1rZXktc2VjcmV0"))
		plaintext, err := key.Decrypt(ciphertextOf(jwk), nonce)
		Expect(err).NotTo(HaveOccurred())
		Expect(plaintext).To(MatchJSON(signingKeyJWK))

		By("leaving it as it is on the next start")
		Expect(migrator.Up(key, nil)).To(Succeed())
		again, nonceAgain := stored("k1")
		Expect(again).To(Equal(jwk))
		Expect(nonceAgain).To(Equal(nonce))
	})

	It("leaves a plaintext signing key in plaintext without a key", func() {
		migrator := migration.NewMigrator(testLogger, conn, nil)
		Expect(migrator.Up(nil, nil)).To(Succeed())
		_, err := conn.Exec(`INSERT INTO signing_keys (kid, kty, jwk) VALUES ('k1', 'RSA', $1)`, signingKeyJWK)
		Expect(err).NotTo(HaveOccurred())

		Expect(migrator.Up(nil, nil)).To(Succeed())

		jwk, nonce := stored("k1")
		Expect(nonce).To(BeNil())
		Expect(jwk).To(MatchJSON(signingKeyJWK))
	})

	It("encrypts a still-plaintext signing key under the new key in the start that rotates", func() {
		migrator := migration.NewMigrator(testLogger, conn, nil)
		Expect(migrator.Up(nil, nil)).To(Succeed())
		first := createKey("AES256Key-32Characters1234567890")
		second := createKey("AES256Key-32Characters0987654321")
		_, err := conn.Exec(`INSERT INTO signing_keys (kid, kty, jwk) VALUES ('k1', 'RSA', $1)`, signingKeyJWK)
		Expect(err).NotTo(HaveOccurred())

		Expect(migrator.Up(second, first)).To(Succeed())

		jwk, nonce := stored("k1")
		Expect(nonce).NotTo(BeNil())
		plaintext, err := second.Decrypt(ciphertextOf(jwk), nonce)
		Expect(err).NotTo(HaveOccurred())
		Expect(plaintext).To(MatchJSON(signingKeyJWK))
	})

	It("logs no key material while encrypting, rotating, refusing an unknown key or decrypting", func() {
		logger := lagertest.NewTestLogger("signing-key-pass")
		migrator := migration.NewMigrator(logger, conn, nil)
		Expect(migrator.Up(nil, nil)).To(Succeed())
		first := createKey("AES256Key-32Characters1234567890")
		second := createKey("AES256Key-32Characters0987654321")
		_, err := conn.Exec(`INSERT INTO signing_keys (kid, kty, jwk) VALUES ('k1', 'RSA', $1)`, signingKeyJWK)
		Expect(err).NotTo(HaveOccurred())

		var ciphertexts []string
		Expect(migrator.Up(first, nil)).To(Succeed())
		jwk, _ := stored("k1")
		ciphertexts = append(ciphertexts, ciphertextOf(jwk))
		Expect(migrator.Up(second, first)).To(Succeed())
		jwk, _ = stored("k1")
		ciphertexts = append(ciphertexts, ciphertextOf(jwk))
		Expect(migrator.Up(createKey("AES256Key-32Characters5555555555"), first)).To(MatchError(ContainSubstring("neither old nor new key")))
		Expect(migrator.Up(nil, second)).To(Succeed())

		logs := string(logger.Buffer().Contents())
		Expect(logs).To(ContainSubstring("signing_keys"), "the passes logged what they did to the table")
		Expect(logs).NotTo(ContainSubstring("c2lnbmluZy1rZXktc2VjcmV0"))
		for _, ciphertext := range ciphertexts {
			Expect(logs).NotTo(ContainSubstring(ciphertext))
		}
	})

	It("rotates a database whose schema predates the nonce", func() {
		database := postgresRunner.OpenDBAtVersion(signingKeyNonceVersion - 1)
		DeferCleanup(database.Close)
		first := createKey("AES256Key-32Characters1234567890")
		second := createKey("AES256Key-32Characters0987654321")
		migrator := migration.NewMigrator(testLogger, database, nil)

		Expect(migrator.Migrate(first, nil, signingKeyNonceVersion-1)).To(Succeed())
		Expect(migrator.Migrate(second, first, signingKeyNonceVersion-1)).To(Succeed())
		Expect(migrator.Migrate(nil, second, signingKeyNonceVersion-1)).To(Succeed())
	})
})

// storedCiphertext is ciphertext as a JSON string, the form jwk keeps it in.
func storedCiphertext(ciphertext string) string {
	GinkgoHelper()
	encoded, err := json.Marshal(ciphertext)
	Expect(err).NotTo(HaveOccurred())
	return string(encoded)
}

func ciphertextOf(stored string) string {
	GinkgoHelper()
	var ciphertext string
	Expect(json.Unmarshal([]byte(stored), &ciphertext)).To(Succeed(), "an encrypted jwk is a JSON string")
	return ciphertext
}
