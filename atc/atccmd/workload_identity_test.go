package atccmd

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	"github.com/concourse/flag/v2"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/concourse/concourse/atc/api/accessor"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/skymarshal/skycmd"
)

type recordedUser struct{ username, connector, sub string }

type recordingUserFactory struct {
	db.UserFactory
	recorded []recordedUser
}

func (f *recordingUserFactory) CreateOrUpdateUser(username, connector, sub string) error {
	f.recorded = append(f.recorded, recordedUser{username, connector, sub})
	return nil
}

// The team flags and the verifier are in packages that cannot import each
// other, so each declares the connector id a workload's subject carries.
func TestTheWorkloadConnectorIDIsOne(t *testing.T) {
	if skycmd.WorkloadConnectorID != accessor.WorkloadConnectorID {
		t.Fatalf("team auth writes %q, the verifier claims %q", skycmd.WorkloadConnectorID, accessor.WorkloadConnectorID)
	}
}

func TestAWorkloadIsRecordedOncePerInterval(t *testing.T) {
	users := &recordingUserFactory{}
	record := recordWorkloads(lagertest.NewTestLogger("test"), users, time.Hour)

	releaser := accessor.WorkloadIdentity{ID: "prod:system:serviceaccount:deploy:releaser", Pod: "releaser-1", PodUID: "uid-1"}
	for range 3 {
		record(releaser)
	}
	record(accessor.WorkloadIdentity{ID: "prod:system:serviceaccount:deploy:other"})

	want := []recordedUser{
		{"prod:system:serviceaccount:deploy:releaser", "workload", "prod:system:serviceaccount:deploy:releaser"},
		{"prod:system:serviceaccount:deploy:other", "workload", "prod:system:serviceaccount:deploy:other"},
	}
	if len(users.recorded) != len(want) {
		t.Fatalf("recorded %v, want %v", users.recorded, want)
	}
	for i := range want {
		if users.recorded[i] != want[i] {
			t.Fatalf("recorded %v, want %v", users.recorded, want)
		}
	}
}

func TestAWorkloadIsRecordedAgainOnceTheIntervalHasPassed(t *testing.T) {
	users := &recordingUserFactory{}
	record := recordWorkloads(lagertest.NewTestLogger("test"), users, time.Nanosecond)

	identity := accessor.WorkloadIdentity{ID: "prod:system:serviceaccount:deploy:releaser"}
	record(identity)
	time.Sleep(time.Millisecond)
	record(identity)

	if len(users.recorded) != 2 {
		t.Fatalf("recorded %d times, want 2", len(users.recorded))
	}
}

// The web's token verifier accepts a configured issuer's token and records
// the workload; with no issuer configured the same token is refused.
func TestTheWebVerifiesAConfiguredIssuersTokens(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	var issuer *httptest.Server
	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]string{"issuer": issuer.URL, "jwks_uri": issuer.URL + "/keys"})
		case "/keys":
			json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
				Key: &key.PublicKey, KeyID: "k1", Algorithm: string(jose.RS256), Use: "sig",
			}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer issuer.Close()

	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
	if err != nil {
		t.Fatal(err)
	}
	token, err := jwt.Signed(signer).Claims(map[string]any{
		"iss": issuer.URL,
		"sub": "system:serviceaccount:deploy:releaser",
		"aud": []string{"jetbridge"},
		"exp": time.Now().Add(time.Hour).Unix(),
	}).Serialize()
	if err != nil {
		t.Fatal(err)
	}

	// The web's own issuer is unreachable, so only a workload issuer can
	// vouch for anything here.
	external, _ := url.Parse("http://127.0.0.1:1")
	cmd := &RunCommand{ExternalURL: flag.URL{URL: external}}
	cmd.Auth.AuthFlags.Clients = map[string]string{}

	verify := func() (map[string]any, []recordedUser, error) {
		users := &recordingUserFactory{}
		req, _ := http.NewRequest(http.MethodGet, "http://ci.example/api/v1/user", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		claims, err := cmd.constructTokenVerifier(lagertest.NewTestLogger("test"), users).Verify(req)
		return claims, users.recorded, err
	}

	config := skycmd.WorkloadIdentity()
	saved := *config
	defer func() { *config = saved }()

	*config = skycmd.WorkloadFlags{}
	if _, _, err := verify(); err == nil {
		t.Fatal("a workload token was accepted with no workload issuer configured")
	}

	*config = skycmd.WorkloadFlags{Issuers: map[string]string{"prod": issuer.URL}, Audience: "jetbridge"}
	claims, recorded, err := verify()
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got := claims["sub"]; got != "prod:system:serviceaccount:deploy:releaser" {
		t.Fatalf("sub = %v", got)
	}
	if len(recorded) != 1 || recorded[0].connector != "workload" {
		t.Fatalf("recorded %v, want the workload once", recorded)
	}

	*config = skycmd.WorkloadFlags{Issuers: map[string]string{"prod": issuer.URL}, Audience: "something-else"}
	if _, _, err := verify(); err == nil {
		t.Fatal("a token for another audience was accepted")
	}
}
