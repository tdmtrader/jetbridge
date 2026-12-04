package accessor_test

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/api/accessor"
	"github.com/concourse/concourse/skymarshal/dexserver"
	"github.com/concourse/concourse/skymarshal/skycmd"
	"github.com/concourse/concourse/skymarshal/storage"
	"github.com/concourse/flag/v2"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	flags "github.com/jessevdk/go-flags"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// oidcProvider is an upstream OIDC identity provider: discovery, an
// authorization endpoint that approves every login at once, a token endpoint,
// keys and userinfo. Its claims are the spec's to set.
type oidcProvider struct {
	*httptest.Server
	key *rsa.PrivateKey

	// idToken are the claims of the ID token, beside iss, aud and exp.
	idToken map[string]any
	// userinfo are the claims the userinfo endpoint answers with.
	userinfo map[string]any

	// authQueries holds the query of each authorization request.
	authQueries []url.Values
	// userinfoCalls counts requests to the userinfo endpoint.
	userinfoCalls int
}

func newOIDCProvider() *oidcProvider {
	GinkgoHelper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	Expect(err).NotTo(HaveOccurred())

	p := &oidcProvider{key: key, idToken: map[string]any{}, userinfo: map[string]any{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                p.URL,
			"authorization_endpoint":                p.URL + "/auth",
			"token_endpoint":                        p.URL + "/token",
			"jwks_uri":                              p.URL + "/keys",
			"userinfo_endpoint":                     p.URL + "/userinfo",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
			Key: &key.PublicKey, KeyID: "k1", Algorithm: string(jose.RS256), Use: "sig",
		}}})
	})
	mux.HandleFunc("/auth", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		p.authQueries = append(p.authQueries, query)
		back, err := url.Parse(query.Get("redirect_uri"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		back.RawQuery = url.Values{"code": {"provider-code"}, "state": {query.Get("state")}}.Encode()
		http.Redirect(w, r, back.String(), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		claims := map[string]any{
			"iss": p.URL,
			"aud": "provider-client",
			"exp": time.Now().Add(time.Hour).Unix(),
		}
		for name, value := range p.idToken {
			claims[name] = value
		}
		signer, err := jose.NewSigner(
			jose.SigningKey{Algorithm: jose.RS256, Key: key},
			(&jose.SignerOptions{}).WithHeader("kid", "k1"),
		)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		idToken, err := jwt.Signed(signer).Claims(claims).Serialize()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "provider-access-token",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"id_token":     idToken,
		})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		p.userinfoCalls++
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(p.userinfo)
	})
	p.Server = httptest.NewServer(mux)
	DeferCleanup(p.Close)
	return p
}

// oidcLogin is a JetBridge whose oidc connector trusts a provider: the real
// Dex server over the spec's database, and the API's own token verifier and
// access factory over the keys Dex publishes.
type oidcLogin struct {
	provider *oidcProvider
	fixture  *realTeamFixture
	web      *httptest.Server
}

// newOIDCLogin starts the web's Dex with the oidc connector configured by
// connectorFlags, as `concourse web` would be given them, beside the
// provider's issuer and client.
func newOIDCLogin(provider *oidcProvider, connectorFlags ...string) *oidcLogin {
	GinkgoHelper()

	// The connectors read their configuration from the flags registered at
	// package init, so a spec sets them as the command line does, and puts
	// them back by parsing nothing. A switch has no default to return to, so
	// each one that was set is cleared by hand.
	parse := func(args ...string) {
		GinkgoHelper()
		var root struct{}
		parser := flags.NewParser(&root, flags.None)
		parser.NamespaceDelimiter = "-"
		group, err := parser.AddGroup("Authentication", "", &struct{}{})
		Expect(err).NotTo(HaveOccurred())
		skycmd.WireConnectors(group)
		_, err = parser.ParseArgs(args)
		Expect(err).NotTo(HaveOccurred())
		if len(args) > 0 {
			return
		}
		off := "false"
		for _, connector := range group.Groups() {
			for _, option := range connector.Options() {
				if on, isSwitch := option.Value().(bool); isSwitch && on {
					Expect(option.Set(&off)).To(Succeed())
				}
			}
		}
	}
	parse(append([]string{
		"--oidc-issuer", provider.URL,
		"--oidc-client-id", "provider-client",
		"--oidc-client-secret", "provider-secret",
	}, connectorFlags...)...)
	DeferCleanup(parse)

	login := &oidcLogin{provider: provider, fixture: useRealTeamFixture()}

	var dex http.Handler
	login.web = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dex.ServeHTTP(w, r)
	}))
	DeferCleanup(login.web.Close)

	logger := lager.NewLogger("oidc-login")
	store, err := storage.NewPostgresStorage(logger, flag.PostgresConfig{
		Host:     "127.0.0.1",
		Port:     uint16(postgresRunner.Port),
		User:     "postgres",
		SSLMode:  "disable",
		Database: postgresRunner.DBName(),
	})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(store.Close)

	signingKey, err := rsa.GenerateKey(rand.Reader, 2048)
	Expect(err).NotTo(HaveOccurred())

	dex, err = dexserver.NewDexServer(&dexserver.DexConfig{
		Logger:            logger,
		Storage:           store,
		PasswordConnector: "local",
		Users:             map[string]string{"some-local-user": "some-password"},
		Clients:           map[string]string{"fly": "Zmx5"},
		Expiration:        time.Hour,
		IssuerURL:         login.web.URL + "/sky/issuer",
		RedirectURL:       login.web.URL + "/sky/callback",
		SigningKey:        signingKey,
	})
	Expect(err).NotTo(HaveOccurred())

	return login
}

// logIn takes a browser through the oidc connector and exchanges the code
// for the session token, as skyserver does. It returns the token, or the
// page the login stopped on.
func (l *oidcLogin) logIn() (string, error) {
	GinkgoHelper()

	callback := l.web.URL + "/sky/callback"
	browser := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if strings.HasPrefix(req.URL.String(), callback) {
			return http.ErrUseLastResponse
		}
		return nil
	}}

	start := l.web.URL + "/sky/issuer/auth/oidc?" + url.Values{
		"client_id":     {"fly"},
		"redirect_uri":  {callback},
		"response_type": {"code"},
		"scope":         {"openid profile email federated:id groups"},
		"state":         {"some-state"},
	}.Encode()
	resp, err := browser.Get(start)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	page, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred())

	if resp.StatusCode != http.StatusFound && resp.StatusCode != http.StatusSeeOther {
		return "", fmt.Errorf("login stopped with %d: %s", resp.StatusCode, page)
	}
	landed, err := resp.Location()
	Expect(err).NotTo(HaveOccurred())
	Expect(landed.Query().Get("state")).To(Equal("some-state"))
	code := landed.Query().Get("code")
	Expect(code).NotTo(BeEmpty(), landed.String())

	req, err := http.NewRequest(http.MethodPost, l.web.URL+"/sky/issuer/token", strings.NewReader(url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {callback},
	}.Encode()))
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("fly", "Zmx5")
	tokenResp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer tokenResp.Body.Close()
	var issued struct {
		IDToken string `json:"id_token"`
	}
	Expect(json.NewDecoder(tokenResp.Body).Decode(&issued)).To(Succeed())
	Expect(issued.IDToken).NotTo(BeEmpty())
	return issued.IDToken, nil
}

// access is what the API makes of a session token.
func (l *oidcLogin) access(token string) accessor.Access {
	GinkgoHelper()

	generator, err := skycmd.NewSkyDisplayUserIdGenerator(nil)
	Expect(err).NotTo(HaveOccurred())

	req, _ := http.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	verifier := accessor.NewJWKSVerifier(l.web.URL+"/sky/issuer/keys", []string{"fly", "fly-browser"})
	access, err := accessor.NewAccessFactory(verifier, l.fixture.TeamFactory, "aud", []string{"concourse-worker"}, generator).
		Create(req, accessor.ViewerRole)
	Expect(err).NotTo(HaveOccurred())
	Expect(access.IsAuthenticated()).To(BeTrue())
	return access
}

// grant gives subjects the role on a new team.
func (l *oidcLogin) grant(team, role, kind string, subjects ...string) {
	GinkgoHelper()
	_, err := l.fixture.TeamFactory.CreateTeam(atc.Team{
		Name: team,
		Auth: atc.TeamAuth{role: {kind: subjects}},
	})
	Expect(err).NotTo(HaveOccurred())
}

var _ = Describe("A login through the oidc connector", func() {
	var provider *oidcProvider

	BeforeEach(func() {
		provider = newOIDCProvider()
		provider.idToken = map[string]any{
			"sub":            "provider-subject",
			"username":       "some.user",
			"email":          "some.user@example.com",
			"email_verified": true,
		}
	})

	It("grants the role a team gives one of the token's groups", func() {
		provider.idToken["groups"] = []string{"platform", "Deployers"}
		login := newOIDCLogin(provider)
		login.grant("deploy", accessor.MemberRole, "groups", "oidc:deployers")
		login.grant("other", accessor.MemberRole, "groups", "oidc:someone-else")

		token, err := login.logIn()
		Expect(err).NotTo(HaveOccurred())

		access := login.access(token)
		Expect(access.TeamRoles()).To(Equal(map[string][]string{"deploy": {accessor.MemberRole}}))
		Expect(access.UserInfo().Connector).To(Equal("oidc"))
		Expect(access.UserInfo().DisplayUserId).To(Equal("some.user"))
		Expect(access.UserInfo().Groups).To(Equal([]string{"platform", "Deployers"}))
	})

	It("grants the role a team gives the user by name", func() {
		login := newOIDCLogin(provider)
		login.grant("deploy", accessor.OwnerRole, "users", "oidc:some.user")

		token, err := login.logIn()
		Expect(err).NotTo(HaveOccurred())
		Expect(login.access(token).TeamRoles()).To(Equal(map[string][]string{"deploy": {accessor.OwnerRole}}))
	})

	It("takes a group that only userinfo reports", func() {
		provider.userinfo = map[string]any{"sub": "provider-subject", "groups": []string{"deployers"}}
		login := newOIDCLogin(provider)
		login.grant("deploy", accessor.MemberRole, "groups", "oidc:deployers")

		token, err := login.logIn()
		Expect(err).NotTo(HaveOccurred())
		Expect(login.access(token).TeamRoles()).To(HaveKey("deploy"))
		Expect(provider.userinfoCalls).To(Equal(1))
	})

	It("refuses a login whose token lacks the user name claim, which defaults to username", func() {
		delete(provider.idToken, "username")
		provider.idToken["preferred_username"] = "some.user"
		login := newOIDCLogin(provider)

		_, err := login.logIn()
		Expect(err).To(MatchError(ContainSubstring("login stopped with 500")))
	})

	Context("against a provider shaped like Entra ID", func() {
		const groupID = "3f2a9c1e-7b4d-4e8a-9f10-2c6d5e7a8b90"

		BeforeEach(func() {
			provider.idToken = map[string]any{
				"sub":                "AAAAAAAAAAAAAAAAAAAAAIkzqFVrSaSaFHy782bbtaQ",
				"preferred_username": "Some.User@example.com",
				"name":               "Some User",
				"email":              "some.user@example.com",
				"groups":             []string{groupID},
			}
		})

		entraFlags := []string{
			"--oidc-user-name-key", "preferred_username",
			"--oidc-skip-email-verified-validation",
			"--oidc-disable-get-user-info",
		}

		It("grants the role a team gives a group's object id, without asking userinfo", func() {
			login := newOIDCLogin(provider, entraFlags...)
			login.grant("deploy", accessor.MemberRole, "groups", "oidc:"+groupID)

			token, err := login.logIn()
			Expect(err).NotTo(HaveOccurred())

			access := login.access(token)
			Expect(access.TeamRoles()).To(Equal(map[string][]string{"deploy": {accessor.MemberRole}}))
			Expect(access.UserInfo().DisplayUserId).To(Equal("Some.User@example.com"))
			Expect(provider.userinfoCalls).To(BeZero())
			Expect(provider.authQueries).To(HaveLen(1))
			Expect(strings.Fields(provider.authQueries[0].Get("scope"))).To(ConsistOf("openid", "profile", "email"))
		})

		It("refuses the login without --oidc-skip-email-verified-validation, as Entra sends no email_verified", func() {
			login := newOIDCLogin(provider, "--oidc-user-name-key", "preferred_username")

			_, err := login.logIn()
			Expect(err).To(MatchError(ContainSubstring("login stopped with 500")))
		})

		It("grants an app role when --oidc-groups-key names the roles claim and the token has no groups", func() {
			delete(provider.idToken, "groups")
			provider.idToken["roles"] = []string{"Deployer"}
			login := newOIDCLogin(provider, append(entraFlags, "--oidc-groups-key", "roles")...)
			login.grant("deploy", accessor.MemberRole, "groups", "oidc:deployer")

			token, err := login.logIn()
			Expect(err).NotTo(HaveOccurred())
			Expect(login.access(token).TeamRoles()).To(HaveKey("deploy"))
		})

		Context("when the user is in more groups than the token may list", func() {
			BeforeEach(func() {
				delete(provider.idToken, "groups")
				provider.idToken["_claim_names"] = map[string]string{"groups": "src1"}
				provider.idToken["_claim_sources"] = map[string]any{
					"src1": map[string]string{"endpoint": "https://graph.example.com/users/some-user/getMemberObjects"},
				}
			})

			It("refuses the login and says the groups were left out, rather than log the user in without them", func() {
				login := newOIDCLogin(provider, entraFlags...)

				_, err := login.logIn()
				Expect(err).To(MatchError(ContainSubstring("login stopped with 500")))
				Expect(err).To(MatchError(ContainSubstring("group overage")))
				Expect(err).To(MatchError(ContainSubstring("--oidc-groups-key=roles")))
			})

			It("refuses it the same without a prompt parameter", func() {
				login := newOIDCLogin(provider, append(entraFlags, "--oidc-prompt-type", "omit")...)

				_, err := login.logIn()
				Expect(err).To(MatchError(ContainSubstring("group overage")))
			})

			It("logs in a user granted by app role, whose groups are not read", func() {
				provider.idToken["roles"] = []string{"Deployer"}
				login := newOIDCLogin(provider, append(entraFlags, "--oidc-groups-key", "roles")...)
				login.grant("deploy", accessor.MemberRole, "groups", "oidc:deployer")

				token, err := login.logIn()
				Expect(err).NotTo(HaveOccurred())
				Expect(login.access(token).TeamRoles()).To(HaveKey("deploy"))
			})

			It("logs in when groups are disabled", func() {
				login := newOIDCLogin(provider, append(entraFlags, "--oidc-disable-groups")...)
				login.grant("deploy", accessor.OwnerRole, "users", "oidc:some.user@example.com")

				token, err := login.logIn()
				Expect(err).NotTo(HaveOccurred())
				Expect(login.access(token).TeamRoles()).To(HaveKey("deploy"))
			})
		})

		Context("when the token carries both groups and app roles", func() {
			BeforeEach(func() {
				provider.idToken["roles"] = []string{"Deployer"}
			})

			It("reads the groups claim despite --oidc-groups-key, as the standard claim wins", func() {
				login := newOIDCLogin(provider, append(entraFlags, "--oidc-groups-key", "roles")...)
				login.grant("deploy", accessor.MemberRole, "groups", "oidc:deployer")

				token, err := login.logIn()
				Expect(err).NotTo(HaveOccurred())

				access := login.access(token)
				Expect(access.TeamRoles()).To(BeEmpty())
				Expect(access.UserInfo().Groups).To(Equal([]string{groupID}))
			})

			It("reads the roles claim with --oidc-override-claim-mapping", func() {
				login := newOIDCLogin(provider, append(entraFlags, "--oidc-groups-key", "roles", "--oidc-override-claim-mapping")...)
				login.grant("deploy", accessor.MemberRole, "groups", "oidc:deployer")

				token, err := login.logIn()
				Expect(err).NotTo(HaveOccurred())

				access := login.access(token)
				Expect(access.TeamRoles()).To(Equal(map[string][]string{"deploy": {accessor.MemberRole}}))
				Expect(access.UserInfo().Groups).To(Equal([]string{"Deployer"}))
				Expect(access.UserInfo().DisplayUserId).To(Equal("Some.User@example.com"))
			})
		})
	})
})
