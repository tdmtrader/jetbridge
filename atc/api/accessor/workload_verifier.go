package accessor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// WorkloadConnectorID qualifies a workload's subject in team auth, as a
// connector id qualifies a user's: `workload:<issuer name>:<sub>`.
const WorkloadConnectorID = "workload"

// WorkloadIssuer is an external token issuer whose tokens the API accepts
// directly as a workload's identity, with no login and no session.
type WorkloadIssuer struct {
	// Name is the operator's short name for the issuer. It prefixes every
	// subject the issuer vouches for, so the same service account name in two
	// clusters is two identities.
	Name string
	// URL is the token's `iss`, and where the issuer's discovery document
	// lives.
	URL string
}

// WorkloadIdentity is a workload a trusted issuer vouched for on one request.
type WorkloadIdentity struct {
	// ID is `<issuer name>:<sub>`: what team auth names and what a build
	// records as its author.
	ID string
	// Pod and PodUID are the Kubernetes pod the token is bound to, when the
	// token says.
	Pod    string
	PodUID string
}

// NewWorkloadTokenVerifier accepts a bearer token whose `iss` is one of
// issuers, when the issuer signed it for audience and it has a `sub`. Any
// other token goes to delegate. A token naming a trusted issuer never falls
// through: it is that issuer's or it is refused.
//
// The claims it returns are built here, never copied from the token, so a
// workload's token cannot carry a group, a system claim or another
// connector's identity into authorization.
//
// seen is called with each identity verified, before the request proceeds.
func NewWorkloadTokenVerifier(
	issuers []WorkloadIssuer,
	audience string,
	seen func(WorkloadIdentity),
	delegate TokenVerifier,
) TokenVerifier {
	v := &workloadVerifier{
		issuers:  map[string]*workloadIssuer{},
		seen:     seen,
		delegate: delegate,
	}
	for _, issuer := range issuers {
		v.issuers[issuer.URL] = &workloadIssuer{
			WorkloadIssuer:  issuer,
			audience:        audience,
			retryAfter:      5 * time.Second,
			discoverTimeout: 10 * time.Second,
		}
	}
	return v
}

type workloadVerifier struct {
	issuers  map[string]*workloadIssuer
	seen     func(WorkloadIdentity)
	delegate TokenVerifier
}

func (v *workloadVerifier) Verify(r *http.Request) (map[string]any, error) {
	rawToken, err := extractBearerToken(r)
	if err != nil {
		return v.delegate.Verify(r)
	}

	issuer, ok := v.issuers[unverifiedIssuer(rawToken)]
	if !ok {
		return v.delegate.Verify(r)
	}

	keys, err := issuer.keys(r.Context())
	if err != nil {
		return nil, ErrVerificationInvalidToken
	}

	claims, err := keys.Verify(r)
	if err != nil {
		return nil, err
	}

	// The key set is the issuer's, but say so from the verified claims
	// rather than from the peek that chose it.
	if iss, _ := claims["iss"].(string); iss != issuer.URL {
		return nil, ErrVerificationInvalidToken
	}

	sub, _ := claims["sub"].(string)
	if sub == "" {
		return nil, ErrVerificationInvalidToken
	}

	identity := WorkloadIdentity{ID: issuer.Name + ":" + sub}
	identity.Pod, identity.PodUID = boundPod(claims)
	if v.seen != nil {
		v.seen(identity)
	}

	return map[string]any{
		"sub": identity.ID,
		"federated_claims": map[string]any{
			"connector_id": WorkloadConnectorID,
			"user_id":      identity.ID,
		},
	}, nil
}

// unverifiedIssuer reads `iss` from a JWT's payload without checking the
// signature. It only chooses which key set the token must then verify
// against.
func unverifiedIssuer(rawToken string) string {
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Issuer string `json:"iss"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	return claims.Issuer
}

// boundPod reads the pod a Kubernetes projected ServiceAccount token is bound
// to.
func boundPod(claims map[string]any) (name, uid string) {
	k8s, _ := claims["kubernetes.io"].(map[string]any)
	pod, _ := k8s["pod"].(map[string]any)
	name, _ = pod["name"].(string)
	uid, _ = pod["uid"].(string)
	return name, uid
}

type workloadIssuer struct {
	WorkloadIssuer
	audience string

	mu       sync.Mutex
	verifier TokenVerifier

	// A failed discovery is remembered for retryAfter, so requests during an
	// issuer outage are refused from memory instead of each re-fetching.
	failedAt        time.Time
	failErr         error
	retryAfter      time.Duration
	discoverTimeout time.Duration
}

// keys is the verifier for the issuer's published keys, found through its
// discovery document on first use.
func (i *workloadIssuer) keys(ctx context.Context) (TokenVerifier, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.verifier != nil {
		return i.verifier, nil
	}
	if i.failErr != nil && time.Since(i.failedAt) < i.retryAfter {
		return nil, i.failErr
	}

	// The result is shared, so the fetch must outlive the request that
	// started it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), i.discoverTimeout)
	defer cancel()

	jwksURL, err := i.discover(ctx)
	if err != nil {
		i.failErr, i.failedAt = err, time.Now()
		return nil, err
	}

	i.failErr = nil
	i.verifier = NewJWKSVerifier(jwksURL, []string{i.audience})
	return i.verifier, nil
}

func (i *workloadIssuer) discover(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(i.URL, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return "", err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("workload issuer %s: discovery returned %d", i.Name, resp.StatusCode)
	}

	var doc struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return "", fmt.Errorf("workload issuer %s: discovery document: %w", i.Name, err)
	}
	if doc.Issuer != i.URL {
		return "", fmt.Errorf("workload issuer %s: discovery document is for %q", i.Name, doc.Issuer)
	}
	if doc.JWKSURI == "" {
		return "", errors.New("workload issuer " + i.Name + ": discovery document has no jwks_uri")
	}
	return doc.JWKSURI, nil
}
