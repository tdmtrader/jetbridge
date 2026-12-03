package accessor_test

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/api/accessor"
	"github.com/concourse/concourse/skymarshal/skycmd"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type refusingVerifier struct{ calls atomic.Int32 }

var errDelegated = errors.New("delegated")

func (v *refusingVerifier) Verify(*http.Request) (map[string]any, error) {
	v.calls.Add(1)
	return nil, errDelegated
}

// fakeIssuer is an OIDC issuer serving a discovery document and its keys.
type fakeIssuer struct {
	*httptest.Server
	key         *rsa.PrivateKey
	discoveries atomic.Int32
	down        atomic.Bool
}

func newFakeIssuer() *fakeIssuer {
	GinkgoHelper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	Expect(err).NotTo(HaveOccurred())

	issuer := &fakeIssuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		issuer.discoveries.Add(1)
		if issuer.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{
			"issuer":   issuer.URL,
			"jwks_uri": issuer.URL + "/keys",
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
			Key: &key.PublicKey, KeyID: "k1", Algorithm: string(jose.RS256), Use: "sig",
		}}})
	})
	issuer.Server = httptest.NewServer(mux)
	DeferCleanup(issuer.Close)
	return issuer
}

func (i *fakeIssuer) sign(key *rsa.PrivateKey, claims map[string]any) string {
	GinkgoHelper()

	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithHeader("kid", "k1"),
	)
	Expect(err).NotTo(HaveOccurred())
	token, err := jwt.Signed(signer).Claims(claims).Serialize()
	Expect(err).NotTo(HaveOccurred())
	return token
}

var _ = Describe("WorkloadTokenVerifier", func() {
	const subject = "system:serviceaccount:deploy:releaser"

	var (
		issuer   *fakeIssuer
		delegate *refusingVerifier
		seen     []accessor.WorkloadIdentity
		verifier accessor.TokenVerifier
		claims   map[string]any
	)

	verify := func(token string) (map[string]any, error) {
		req, _ := http.NewRequest("GET", "http://localhost:8080", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		return verifier.Verify(req)
	}

	BeforeEach(func() {
		issuer = newFakeIssuer()
		delegate = &refusingVerifier{}
		seen = nil
		verifier = accessor.NewWorkloadTokenVerifier(
			[]accessor.WorkloadIssuer{{Name: "prod", URL: issuer.URL}},
			"jetbridge",
			func(identity accessor.WorkloadIdentity) { seen = append(seen, identity) },
			delegate,
		)
		claims = map[string]any{
			"iss": issuer.URL,
			"sub": subject,
			"aud": []string{"jetbridge"},
			"exp": time.Now().Add(time.Hour).Unix(),
		}
	})

	It("identifies the workload by its issuer's name and its subject", func() {
		got, err := verify(issuer.sign(issuer.key, claims))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(map[string]any{
			"sub": "prod:" + subject,
			"federated_claims": map[string]any{
				"connector_id": "workload",
				"user_id":      "prod:" + subject,
			},
		}))
		Expect(delegate.calls.Load()).To(BeZero())
	})

	It("carries nothing else from the token into the claims", func() {
		claims["groups"] = []string{"admins"}
		claims["preferred_username"] = "someone-else"
		claims["federated_claims"] = map[string]any{"connector_id": "github", "user_id": "admin"}

		got, err := verify(issuer.sign(issuer.key, claims))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(HaveLen(2))
		Expect(got["federated_claims"]).To(Equal(map[string]any{
			"connector_id": "workload",
			"user_id":      "prod:" + subject,
		}))
	})

	It("reports the identity and the pod the token is bound to", func() {
		claims["kubernetes.io"] = map[string]any{
			"namespace": "deploy",
			"pod":       map[string]any{"name": "releaser-7d9f", "uid": "pod-uid-1"},
		}

		_, err := verify(issuer.sign(issuer.key, claims))
		Expect(err).NotTo(HaveOccurred())
		Expect(seen).To(Equal([]accessor.WorkloadIdentity{{
			ID: "prod:" + subject, Pod: "releaser-7d9f", PodUID: "pod-uid-1",
		}}))
	})

	It("grants the role a team gives the workload, and names it as the author", func() {
		fixture := useRealTeamFixture()
		_, err := fixture.TeamFactory.CreateTeam(atc.Team{
			Name: "deployers",
			Auth: atc.TeamAuth{"member": {"users": {"workload:prod:" + subject}}},
		})
		Expect(err).NotTo(HaveOccurred())

		generator, err := skycmd.NewSkyDisplayUserIdGenerator(nil)
		Expect(err).NotTo(HaveOccurred())

		req, _ := http.NewRequest("GET", "/", nil)
		req.Header.Set("Authorization", "Bearer "+issuer.sign(issuer.key, claims))
		access, err := accessor.NewAccessFactory(verifier, fixture.TeamFactory, "aud", []string{"concourse-worker"}, generator).
			Create(req, accessor.MemberRole)
		Expect(err).NotTo(HaveOccurred())

		Expect(access.IsAuthenticated()).To(BeTrue())
		Expect(access.IsAuthorized("deployers")).To(BeTrue())
		Expect(access.IsAuthorized("main")).To(BeFalse())
		Expect(access.IsAdmin()).To(BeFalse())
		Expect(access.IsSystem()).To(BeFalse())
		Expect(access.UserInfo().DisplayUserId).To(Equal("prod:" + subject))
	})

	It("grants a role only to the exact subject, not one differing in case", func() {
		fixture := useRealTeamFixture()
		_, err := fixture.TeamFactory.CreateTeam(atc.Team{
			Name: "deployers",
			Auth: atc.TeamAuth{"owner": {"users": {"workload:prod:ReleaseBot"}}},
		})
		Expect(err).NotTo(HaveOccurred())

		generator, err := skycmd.NewSkyDisplayUserIdGenerator(nil)
		Expect(err).NotTo(HaveOccurred())

		authorized := func(sub string) bool {
			GinkgoHelper()
			claims["sub"] = sub
			req, _ := http.NewRequest("GET", "/", nil)
			req.Header.Set("Authorization", "Bearer "+issuer.sign(issuer.key, claims))
			access, err := accessor.NewAccessFactory(verifier, fixture.TeamFactory, "aud", []string{"concourse-worker"}, generator).
				Create(req, accessor.OwnerRole)
			Expect(err).NotTo(HaveOccurred())
			Expect(access.IsAuthenticated()).To(BeTrue())
			return access.IsAuthorized("deployers")
		}

		Expect(authorized("ReleaseBot")).To(BeTrue())
		Expect(authorized("releasebot")).To(BeFalse())
		Expect(authorized("RELEASEBOT")).To(BeFalse())
	})

	DescribeTable("refuses a token of its issuer that",
		func(spoil func()) {
			spoil()
			_, err := verify(issuer.sign(issuer.key, claims))
			Expect(err).To(HaveOccurred())
			Expect(err).NotTo(Equal(errDelegated))
			Expect(delegate.calls.Load()).To(BeZero())
			Expect(seen).To(BeEmpty())
		},
		Entry("is for another audience", func() { claims["aud"] = []string{"some-other-service"} }),
		Entry("has no audience", func() { delete(claims, "aud") }),
		Entry("has no subject", func() { delete(claims, "sub") }),
		Entry("has expired", func() { claims["exp"] = time.Now().Add(-time.Hour).Unix() }),
	)

	It("refuses a token naming its issuer that another key signed", func() {
		forger, err := rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())

		_, err = verify(issuer.sign(forger, claims))
		Expect(err).To(Equal(accessor.ErrVerificationInvalidToken))
		Expect(delegate.calls.Load()).To(BeZero())
	})

	It("leaves a token from any other issuer to the delegate", func() {
		claims["iss"] = "https://somewhere.else"
		_, err := verify(issuer.sign(issuer.key, claims))
		Expect(err).To(Equal(errDelegated))

		_, err = verify("not-a-jwt")
		Expect(err).To(Equal(errDelegated))

		req, _ := http.NewRequest("GET", "http://localhost:8080", nil)
		_, err = verifier.Verify(req)
		Expect(err).To(Equal(errDelegated))
		Expect(seen).To(BeEmpty())
	})

	It("refuses while the issuer cannot be discovered, without asking it on every request", func() {
		issuer.down.Store(true)
		token := issuer.sign(issuer.key, claims)

		for range 3 {
			_, err := verify(token)
			Expect(err).To(Equal(accessor.ErrVerificationInvalidToken))
		}
		Expect(issuer.discoveries.Load()).To(Equal(int32(1)))
	})

	It("discovers the issuer once", func() {
		token := issuer.sign(issuer.key, claims)
		for range 3 {
			_, err := verify(token)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(issuer.discoveries.Load()).To(Equal(int32(1)))
	})

	It("refuses an issuer whose discovery document is for another issuer", func() {
		impostor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]string{"issuer": issuer.URL, "jwks_uri": issuer.URL + "/keys"})
		}))
		DeferCleanup(impostor.Close)

		verifier = accessor.NewWorkloadTokenVerifier(
			[]accessor.WorkloadIssuer{{Name: "prod", URL: impostor.URL}}, "jetbridge", nil, delegate,
		)
		claims["iss"] = impostor.URL

		_, err := verify(issuer.sign(issuer.key, claims))
		Expect(err).To(Equal(accessor.ErrVerificationInvalidToken))
	})
})
