package skycmd

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("OIDC group overage transport", func() {
	// tokenResponse is a token endpoint's answer carrying an identity token
	// with the given claims. Its signature is never read here.
	tokenResponse := func(claims map[string]any) string {
		GinkgoHelper()
		payload, err := json.Marshal(claims)
		Expect(err).NotTo(HaveOccurred())
		idToken := "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".c2ln"
		response, err := json.Marshal(map[string]string{"access_token": "some-access-token", "id_token": idToken})
		Expect(err).NotTo(HaveOccurred())
		return string(response)
	}

	// through sends one request through the transport to a provider that
	// answers with body.
	through := func(method, body string) (*http.Response, error) {
		GinkgoHelper()
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, body)
		}))
		DeferCleanup(provider.Close)

		req, err := http.NewRequest(method, provider.URL+"/token", nil)
		Expect(err).NotTo(HaveOccurred())
		return (&groupOverageTransport{next: http.DefaultTransport}).RoundTrip(req)
	}

	DescribeTable("refuses a token response whose identity token reports overage",
		func(claims map[string]any) {
			_, err := through(http.MethodPost, tokenResponse(claims))
			Expect(err).To(MatchError(ErrOIDCGroupOverage))
		},
		Entry("groups named as held elsewhere", map[string]any{"sub": "u", "_claim_names": map[string]string{"groups": "src1"}}),
		Entry("hasgroups", map[string]any{"sub": "u", "hasgroups": true}),
		Entry("hasgroups as a string", map[string]any{"sub": "u", "hasgroups": "true"}),
	)

	DescribeTable("passes on, whole, a response that does not",
		func(method, body string) {
			resp, err := through(method, body)
			Expect(err).NotTo(HaveOccurred())
			defer resp.Body.Close()
			Expect(io.ReadAll(resp.Body)).To(BeEquivalentTo(body))
		},
		Entry("a token with its groups", http.MethodPost, tokenResponse(map[string]any{"sub": "u", "groups": []string{"a"}})),
		Entry("a token with another claim held elsewhere", http.MethodPost, tokenResponse(map[string]any{"sub": "u", "_claim_names": map[string]string{"roles": "src1"}})),
		Entry("a token saying it has no groups", http.MethodPost, tokenResponse(map[string]any{"sub": "u", "hasgroups": false})),
		Entry("a response with no identity token", http.MethodPost, `{"access_token":"some-access-token"}`),
		Entry("a response that is not JSON", http.MethodPost, "not json"),
		Entry("a response too large to be a token response", http.MethodPost, strings.Repeat("x", maxTokenResponse+10)),
		Entry("an overage token that is not a token response", http.MethodGet, tokenResponse(map[string]any{"hasgroups": true})),
	)
})
