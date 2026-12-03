package dexserver_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"code.cloudfoundry.org/lager/v3"
	"github.com/concourse/concourse/skymarshal/dexserver"
	"github.com/concourse/concourse/skymarshal/skycmd"
	store "github.com/concourse/concourse/skymarshal/storage"
	"github.com/concourse/dex/server"
	"github.com/concourse/dex/storage"
	"github.com/concourse/flag/v2"
	"golang.org/x/crypto/bcrypt"
)

var _ = Describe("Dex Server", func() {
	var config *dexserver.DexConfig
	var serverConfig server.Config
	var storage storage.Storage
	var logger lager.Logger
	var err error
	var expectErr bool

	BeforeEach(func() {
		logger = lager.NewLogger("dex")

		storage, err = store.NewPostgresStorage(logger, flag.PostgresConfig{
			Host:     "127.0.0.1",
			Port:     uint16(postgresRunner.Port),
			User:     "postgres",
			SSLMode:  "disable",
			Database: postgresRunner.DBName(),
		})
		Expect(err).ToNot(HaveOccurred())

		config = &dexserver.DexConfig{
			Logger:            logger,
			Storage:           storage,
			PasswordConnector: "local",
		}

		expectErr = false
	})

	AfterEach(func() {
		storage.Close()
	})

	JustBeforeEach(func() {
		serverConfig, err = dexserver.NewDexServerConfig(config)
		if expectErr {
			Expect(err).To(HaveOccurred())
		} else {
			Expect(err).ToNot(HaveOccurred())
		}
	})

	Describe("Configuration", func() {

		Context("static configuration", func() {
			BeforeEach(func() {
				config.IssuerURL = "http://example.com/"
			})

			It("configures expected values", func() {
				Expect(serverConfig.PasswordConnector).To(Equal("local"))
				Expect(serverConfig.SupportedResponseTypes).To(ConsistOf("code", "token", "id_token"))
				Expect(serverConfig.SkipApprovalScreen).To(BeTrue())
				Expect(serverConfig.Issuer).To(Equal(config.IssuerURL))
				Expect(serverConfig.Logger).NotTo(BeNil())
			})
		})

		Context("when local users are configured", func() {
			ConfiguresUsersCorrectly := func() {
				It("should configure local connector", func() {
					connectors, err := storage.ListConnectors(context.TODO())
					Expect(err).NotTo(HaveOccurred())

					Expect(connectors[0].ID).To(Equal("local"))
					Expect(connectors[0].Type).To(Equal("local"))
					Expect(connectors[0].Name).To(Equal("Username/Password"))
				})

				It("should configure local users", func() {
					passwords, err := storage.ListPasswords(context.TODO())
					Expect(err).NotTo(HaveOccurred())

					// we're adding users from a map, which is unordered
					sort.Slice(passwords, func(i, j int) bool {
						return passwords[i].Username < passwords[j].Username
					})

					Expect(passwords[0].UserID).To(Equal("some-user-0"))
					Expect(passwords[0].Username).To(Equal("some-user-0"))
					Expect(passwords[0].Email).To(Equal("some-user-0"))
					Expect(bcrypt.CompareHashAndPassword(passwords[0].Hash, []byte("some-password-0"))).NotTo(HaveOccurred())

					Expect(passwords[1].UserID).To(Equal("some-user-1"))
					Expect(passwords[1].Username).To(Equal("some-user-1"))
					Expect(passwords[1].Email).To(Equal("some-user-1"))
					Expect(bcrypt.CompareHashAndPassword(passwords[1].Hash, []byte("some-password-1"))).NotTo(HaveOccurred())
				})
			}

			Context("when the user's password is provided as a bcrypt hash", func() {
				BeforeEach(func() {
					config.Users = map[string]string{
						"some-user-0": "$2a$10$3veRX245rLrpOKrgu7jIyOEKF5Km5tY86bZql6/oTMssgPO/6XJju",
						"some-user-1": "$2a$10$31qaZYMqx7mplkLoMrpPHeF3xf5eN37Zyv3e/QdPUs6S6IqrDA9Du",
					}
				})

				ConfiguresUsersCorrectly()
			})

			Context("when the user's password is provided in plaintext", func() {
				BeforeEach(func() {
					config.Users = map[string]string{
						"some-user-0": "some-password-0",
						"some-user-1": "some-password-1",
					}
				})

				ConfiguresUsersCorrectly()

				Context("when a user's password is changed", func() {
					BeforeEach(func() {
						// First create the first config based on the parent Context
						serverConfig, err = dexserver.NewDexServerConfig(config)
						Expect(err).ToNot(HaveOccurred())

						// The final config will be created in the JustBeforeEach block
						config.Users = map[string]string{
							"some-user-0": "some-password-0",
							"some-user-1": "some-password-1-changed",
						}
					})

					It("should update the user's password", func() {
						passwords, err := storage.ListPasswords(context.TODO())
						Expect(err).NotTo(HaveOccurred())

						// we're adding users from a map, which is unordered
						sort.Slice(passwords, func(i, j int) bool {
							return passwords[i].Username < passwords[j].Username
						})

						Expect(passwords[0].UserID).To(Equal("some-user-0"))
						Expect(passwords[0].Username).To(Equal("some-user-0"))
						Expect(passwords[0].Email).To(Equal("some-user-0"))
						Expect(bcrypt.CompareHashAndPassword(passwords[0].Hash, []byte("some-password-0"))).NotTo(HaveOccurred())

						Expect(passwords[1].UserID).To(Equal("some-user-1"))
						Expect(passwords[1].Username).To(Equal("some-user-1"))
						Expect(passwords[1].Email).To(Equal("some-user-1"))
						Expect(bcrypt.CompareHashAndPassword(passwords[1].Hash, []byte("some-password-1-changed"))).NotTo(HaveOccurred())
					})
				})

				Context("when a user is then removed", func() {
					BeforeEach(func() {
						// First create the first config based on the parent Context
						serverConfig, err = dexserver.NewDexServerConfig(config)
						Expect(err).ToNot(HaveOccurred())

						// The final config will be created in the JustBeforeEach block
						config.Users = map[string]string{
							"some-user-0": "some-password-0",
						}
					})

					It("should remove the user's password", func() {
						passwords, err := storage.ListPasswords(context.TODO())
						Expect(err).NotTo(HaveOccurred())

						Expect(len(passwords)).To(Equal(1))

						Expect(passwords[0].UserID).To(Equal("some-user-0"))
						Expect(passwords[0].Username).To(Equal("some-user-0"))
						Expect(passwords[0].Email).To(Equal("some-user-0"))
						Expect(bcrypt.CompareHashAndPassword(passwords[0].Hash, []byte("some-password-0"))).NotTo(HaveOccurred())
					})
				})
			})

			Context("when not using local connector", func() {
				BeforeEach(func() {
					config.PasswordConnector = "ldap"
					config.Users = map[string]string{
						"some-user-0": "some-password-0",
					}

					expectErr = true
				})

				It("errors", func() {
					// error check happens in JustBeforeEach
				})
			})
		})

		Context("when clients are configured", func() {
			BeforeEach(func() {
				config.Clients = map[string]string{
					"some-client-id": "some-client-secret",
				}
				config.RedirectURL = "http://example.com"
			})

			It("should contain the configured clients", func() {
				clients, err := storage.ListClients(context.TODO())
				Expect(err).NotTo(HaveOccurred())
				Expect(clients).To(ContainElement(And(HaveField("ID", "some-client-id"), HaveField("Secret", "some-client-secret"), HaveField("RedirectURIs", ContainElement("http://example.com")))))
				Expect(clients).To(ContainElement(And(HaveField("ID", "fly-browser"), HaveField("Public", true), HaveField("RedirectURIs", BeEmpty()))))
			})
		})
	})
})

var _ = Describe("The oidc connector Dex opens", func() {
	It("is JetBridge's, which can leave the prompt parameter off", func() {
		Expect(server.ConnectorsConfig["oidc"]()).To(BeAssignableToTypeOf(&skycmd.OIDCConnectorConfig{}))
	})
})

var _ = Describe("The grants the token endpoint serves", func() {
	var dex http.Handler

	BeforeEach(func() {
		logger := lager.NewLogger("dex")
		storage, err := store.NewPostgresStorage(logger, flag.PostgresConfig{
			Host:     "127.0.0.1",
			Port:     uint16(postgresRunner.Port),
			User:     "postgres",
			SSLMode:  "disable",
			Database: postgresRunner.DBName(),
		})
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(storage.Close)

		signingKey, err := rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).ToNot(HaveOccurred())

		dex, err = dexserver.NewDexServer(&dexserver.DexConfig{
			Logger:            logger,
			Storage:           storage,
			PasswordConnector: "local",
			IssuerURL:         "http://example.com/sky/issuer",
			RedirectURL:       "http://example.com/sky/callback",
			SigningKey:        signingKey,
			Users:             map[string]string{"some-user": "some-password"},
			Clients:           map[string]string{"fly": "Zmx5"},
		})
		Expect(err).ToNot(HaveOccurred())
	})

	token := func(form url.Values) (int, string) {
		GinkgoHelper()
		req := httptest.NewRequest(http.MethodPost, "http://example.com/sky/issuer/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth("fly", "Zmx5")
		rec := httptest.NewRecorder()
		dex.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	It("refuses a token exchange", func() {
		code, body := token(url.Values{
			"grant_type":         {"urn:ietf:params:oauth:grant-type:token-exchange"},
			"connector_id":       {"oidc"},
			"subject_token":      {"some-token"},
			"subject_token_type": {"urn:ietf:params:oauth:token-type:id_token"},
			"scope":              {"openid federated:id groups"},
		})
		Expect(code).To(Equal(http.StatusBadRequest))
		Expect(body).To(ContainSubstring("unsupported_grant_type"))
	})

	It("refuses client credentials, fly's secret being public", func() {
		code, body := token(url.Values{
			"grant_type": {"client_credentials"},
			"scope":      {"openid"},
		})
		Expect(code).To(Equal(http.StatusBadRequest))
		Expect(body).To(ContainSubstring("unsupported_grant_type"))
	})

	It("refuses a device code", func() {
		code, body := token(url.Values{
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
			"device_code": {"some-code"},
		})
		Expect(code).To(Equal(http.StatusBadRequest))
		Expect(body).To(ContainSubstring("unsupported_grant_type"))
	})

	It("still serves fly's password login", func() {
		code, body := token(url.Values{
			"grant_type": {"password"},
			"username":   {"some-user"},
			"password":   {"some-password"},
			"scope":      {"openid profile email federated:id groups"},
		})
		Expect(body).NotTo(ContainSubstring("unsupported_grant_type"))
		Expect(code).To(Equal(http.StatusOK))
		Expect(body).To(ContainSubstring("id_token"))
	})

	It("still reaches the authorization code and refresh grants", func() {
		for _, grant := range []string{"authorization_code", "refresh_token"} {
			_, body := token(url.Values{"grant_type": {grant}, "code": {"nope"}, "refresh_token": {"nope"}})
			Expect(body).NotTo(ContainSubstring("unsupported_grant_type"), grant)
		}
	})
})
