package skycmd_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"

	"github.com/concourse/concourse/skymarshal/skycmd"
	"github.com/concourse/dex/connector"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("OIDC flags", func() {
	const redirectURI = "https://ci.example.com/sky/issuer/callback"

	var provider *httptest.Server

	BeforeEach(func() {
		provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{
				"issuer":                                provider.URL,
				"authorization_endpoint":                provider.URL + "/auth",
				"token_endpoint":                        provider.URL + "/token",
				"jwks_uri":                              provider.URL + "/keys",
				"userinfo_endpoint":                     provider.URL + "/userinfo",
				"id_token_signing_alg_values_supported": []string{"RS256"},
			})
		}))
		DeferCleanup(provider.Close)
	})

	// loginQuery is the query of the login URL the connector Dex would open
	// from these flags sends a browser to.
	loginQuery := func(promptType string, offline bool) url.Values {
		GinkgoHelper()

		flags := skycmd.OIDCFlags{
			Issuer:       provider.URL,
			ClientID:     "client",
			ClientSecret: "secret",
			UserNameKey:  "preferred_username",
			GroupsKey:    "groups",
			PromptType:   promptType,
		}
		stored, err := flags.Serialize(redirectURI)
		Expect(err).NotTo(HaveOccurred())

		var config skycmd.OIDCConnectorConfig
		Expect(json.Unmarshal(stored, &config)).To(Succeed())
		Expect(config.Issuer).To(Equal(provider.URL))
		Expect(config.ClaimMapping.PreferredUsernameKey).To(Equal("preferred_username"))

		conn, err := config.Open("oidc", slog.New(slog.DiscardHandler))
		Expect(err).NotTo(HaveOccurred())

		// Dex needs all three of the oidc connector, wrapped or not.
		_, refreshes := conn.(connector.RefreshConnector)
		Expect(refreshes).To(BeTrue())
		_, exchanges := conn.(connector.TokenIdentityConnector)
		Expect(exchanges).To(BeTrue())

		loginURL, err := conn.(connector.CallbackConnector).LoginURL(connector.Scopes{OfflineAccess: offline}, redirectURI, "some-state")
		Expect(err).NotTo(HaveOccurred())

		u, err := url.Parse(loginURL)
		Expect(err).NotTo(HaveOccurred())
		Expect(u.Path).To(Equal("/auth"))
		return u.Query()
	}

	It("asks for consent when the prompt type is unset, as it always has", func() {
		Expect(loginQuery("", true)["prompt"]).To(Equal([]string{"consent"}))
		Expect(loginQuery("consent", true)["prompt"]).To(Equal([]string{"consent"}))
	})

	It("sends the prompt type it is given", func() {
		Expect(loginQuery("select_account", true)["prompt"]).To(Equal([]string{"select_account"}))
	})

	It("sends no prompt parameter for omit, and keeps the rest of the login", func() {
		query := loginQuery(skycmd.OIDCPromptOmit, true)
		Expect(query).NotTo(HaveKey("prompt"))
		Expect(query.Get("access_type")).To(Equal("offline"))
		Expect(query.Get("state")).To(Equal("some-state"))
		Expect(query.Get("client_id")).To(Equal("client"))
		Expect(query.Get("redirect_uri")).To(Equal(redirectURI))
		Expect(query.Get("scope")).To(ContainSubstring("openid"))
	})

	It("sends no prompt parameter to a login that asks for no renewable session", func() {
		Expect(loginQuery("", false)).NotTo(HaveKey("prompt"))
		Expect(loginQuery(skycmd.OIDCPromptOmit, false)).NotTo(HaveKey("prompt"))
	})
})
