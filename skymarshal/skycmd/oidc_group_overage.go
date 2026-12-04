package skycmd

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/concourse/dex/connector"
)

// ErrOIDCGroupOverage fails a login whose identity token says the user's
// groups were left out of it.
//
// A provider that caps the groups a token may list (Entra ID: 200) sends,
// for a user over the cap, no groups claim and a pointer to an API instead.
// Groups are read from the token only, so that user would log in as a member
// of no group and be refused by every team that grants by group, with
// nothing to say why.
var ErrOIDCGroupOverage = errors.New(
	"group overage: the identity provider left the user's groups out of the token because there are too many to list, " +
		"and groups are read from the token only; have the provider emit fewer groups " +
		"(for Entra ID, only the groups assigned to the application), or grant by an app role with --oidc-groups-key=roles",
)

// guardOIDCGroupOverage makes the oidc connector's token requests fail with
// ErrOIDCGroupOverage when the identity token reports overage. It reports
// whether the guard is in place.
//
// Dex's connector decodes the token's claims and keeps only the ones it maps,
// so nothing that wraps the connector can see the overage markers. The only
// place they pass through is the HTTP client the connector fetches the token
// with, which it builds itself and keeps in an unexported field. That client
// is reached by reflection: should Dex rename the field, the guard is not
// installed, logins work as before, and the end-to-end login spec for
// overage fails.
func guardOIDCGroupOverage(conn connector.Connector) bool {
	v := reflect.ValueOf(conn)
	if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
		return false
	}
	field := v.Elem().FieldByName("httpClient")
	if !field.IsValid() || field.Type() != reflect.TypeFor[*http.Client]() || field.IsNil() {
		return false
	}

	client := (*http.Client)(field.UnsafePointer())
	next := client.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	client.Transport = &groupOverageTransport{next: next}
	return true
}

// groupOverageTransport refuses a token response whose identity token
// reports group overage. Every other response passes through untouched.
type groupOverageTransport struct {
	next http.RoundTripper
}

// A token response is a few kilobytes; one too large to be read whole is
// passed on unexamined.
const maxTokenResponse = 1 << 20

func (t *groupOverageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil || req.Method != http.MethodPost || resp.StatusCode != http.StatusOK {
		return resp, err
	}

	head, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponse+1))
	if err != nil {
		resp.Body.Close()
		return nil, err
	}
	body := resp.Body
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), body), body}

	if len(head) <= maxTokenResponse && idTokenReportsGroupOverage(head) {
		resp.Body.Close()
		return nil, ErrOIDCGroupOverage
	}
	return resp, nil
}

// idTokenReportsGroupOverage reads the claims of the identity token in a
// token response, unverified: the connector verifies the token itself, and a
// forged marker could only refuse a login.
func idTokenReportsGroupOverage(tokenResponse []byte) bool {
	var response struct {
		IDToken string `json:"id_token"`
	}
	if json.Unmarshal(tokenResponse, &response) != nil {
		return false
	}
	parts := strings.Split(response.IDToken, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}

	// _claim_names names the claims held elsewhere (OIDC Core 5.6.2);
	// hasgroups is what Entra sends where it cannot send that.
	var claims struct {
		ClaimNames map[string]any `json:"_claim_names"`
		HasGroups  any            `json:"hasgroups"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return false
	}
	if _, elsewhere := claims.ClaimNames["groups"]; elsewhere {
		return true
	}
	return claims.HasGroups == true || claims.HasGroups == "true"
}
