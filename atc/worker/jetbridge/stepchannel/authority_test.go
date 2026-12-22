package stepchannel

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"go/parser"
	"go/token"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
)

var updateGolden = flag.Bool("update-golden", false, "rewrite the pinned trust anchors; every step pod created before such a change stops accepting the web")

const chartHost = "jb-concourse-jetbridge-web-step.cicd.svc"

// knownKey is a session signing key made for these tests and used nowhere
// else, read the way the web reads its own (the flag's parser).
func knownKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "session_signing_key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM(raw)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func anotherKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// clock is a time the test moves.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func authorityAt(t *testing.T, key *rsa.PrivateKey, urlHost string, c *clock) *Authority {
	t.Helper()
	authority, err := newAuthority(key, urlHost, c.Now, rand.Reader)
	if err != nil {
		t.Fatalf("an authority for %q: %v", urlHost, err)
	}
	return authority
}

func rootsOf(t *testing.T, authority *Authority) *x509.CertPool {
	t.Helper()
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(authority.AnchorPEM()) {
		t.Fatal("the trust anchor is not a PEM certificate")
	}
	return roots
}

// The trust anchor of a known key, for the host the chart renders and for an
// address, is these bytes. A step pod verifies the web against the anchor it
// was created with, so a change to anything the anchor is computed from (the
// key material's encoding, the HKDF info, a certificate field, what a Go
// release puts in a certificate) makes every step in flight across the
// upgrade refuse the web. This fails on such a change; -update-golden is for
// one that is meant, and belongs in the release notes.
func TestTheTrustAnchorOfAKnownKeyIsPinned(t *testing.T) {
	for file, urlHost := range map[string]string{
		"anchor_dns.pem":  chartHost,
		"anchor_ipv4.pem": "10.42.0.17",
		"anchor_ipv6.pem": "fd00:10:42::17",
	} {
		t.Run(file, func(t *testing.T) {
			authority, err := NewAuthority(knownKey(t), urlHost)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", file)
			if *updateGolden {
				if err := os.WriteFile(path, authority.AnchorPEM(), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(authority.AnchorPEM(), want) {
				t.Fatalf("the trust anchor for %s changed:\n%s\nwas:\n%s", urlHost, authority.AnchorPEM(), want)
			}
		})
	}
}

// Every web replica, and every restart of one, computes the anchor for
// itself. They agree to the byte, whenever they compute it and however the
// key file was written.
func TestEveryConstructionFromOneKeyGivesTheSameTrustAnchor(t *testing.T) {
	key := knownKey(t)
	first := authorityAt(t, key, chartHost, &clock{now: time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)})
	later := authorityAt(t, key, chartHost, &clock{now: time.Date(2031, 3, 1, 17, 30, 0, 0, time.UTC)})
	if !bytes.Equal(first.AnchorPEM(), later.AnchorPEM()) {
		t.Fatal("two constructions from one key gave different trust anchors")
	}
	if first.AnchorFingerprint() != later.AnchorFingerprint() || len(first.AnchorFingerprint()) != 64 {
		t.Fatalf("fingerprints %q and %q", first.AnchorFingerprint(), later.AnchorFingerprint())
	}

	// The same key as PKCS#8, which the web also reads.
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	reencoded, err := jwt.ParseRSAPrivateKeyFromPEM(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	if err != nil {
		t.Fatal(err)
	}
	// The same key as a tool that orders the primes the other way and
	// reduces the private exponent differently would write it.
	swapped := &rsa.PrivateKey{PublicKey: key.PublicKey, Primes: []*big.Int{key.Primes[1], key.Primes[0]}}
	phi := new(big.Int).Mul(new(big.Int).Sub(key.Primes[0], big.NewInt(1)), new(big.Int).Sub(key.Primes[1], big.NewInt(1)))
	swapped.D = new(big.Int).ModInverse(big.NewInt(int64(key.E)), phi)
	swapped.Precompute()
	if swapped.D.Cmp(key.D) == 0 && swapped.Primes[0].Cmp(key.Primes[0]) == 0 {
		t.Fatal("the rewritten key is written as the original was: this compares nothing")
	}
	for name, other := range map[string]*rsa.PrivateKey{"PKCS#8": reencoded, "primes swapped": swapped} {
		authority, err := NewAuthority(other, chartHost)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Equal(authority.AnchorPEM(), first.AnchorPEM()) {
			t.Errorf("%s: the same key written another way gave another trust anchor", name)
		}
	}

	// The host is written as a client matches it.
	spelled := authorityAt(t, key, "JB-Concourse-Jetbridge-Web-Step.CICD.svc.", &clock{now: time.Now()})
	if !bytes.Equal(spelled.AnchorPEM(), first.AnchorPEM()) || spelled.Host() != chartHost {
		t.Errorf("the host in another case and with a trailing dot gave another anchor, for %q", spelled.Host())
	}
}

func TestAnotherKeyOrAnotherHostGivesAnotherTrustAnchor(t *testing.T) {
	now := &clock{now: time.Now()}
	known := authorityAt(t, knownKey(t), chartHost, now)
	other := authorityAt(t, anotherKey(t), chartHost, now)
	if bytes.Equal(known.AnchorPEM(), other.AnchorPEM()) {
		t.Fatal("two session signing keys gave one trust anchor")
	}
	// Its leaf is not accepted under the first key's anchor.
	leaf := other.leaf.Load().certificate.Leaf
	_, err := leaf.Verify(x509.VerifyOptions{Roots: rootsOf(t, known), DNSName: chartHost, CurrentTime: now.Now()})
	if err == nil {
		t.Fatal("a leaf issued under another session signing key was accepted")
	}

	elsewhere := authorityAt(t, knownKey(t), "web-step.other.svc", now)
	if bytes.Equal(known.AnchorPEM(), elsewhere.AnchorPEM()) {
		t.Fatal("two hosts gave one trust anchor")
	}
	a, b := known.anchor, elsewhere.anchor
	if a.SerialNumber.Cmp(b.SerialNumber) == 0 {
		t.Error("two different certificates of one issuer share a serial number")
	}
	if !a.PublicKey.(ed25519.PublicKey).Equal(b.PublicKey) {
		t.Error("the authority's key depends on the host; it is derived from the session signing key alone")
	}
}

// The anchor is what the certificate says it is: a CA that signs leaves only,
// never expires, and names the host.
func TestTheTrustAnchorIsALeafSigningAuthorityForItsHost(t *testing.T) {
	anchor := authorityAt(t, knownKey(t), chartHost, &clock{now: time.Now()}).anchor
	if !anchor.IsCA || !anchor.BasicConstraintsValid || anchor.MaxPathLen != 0 || !anchor.MaxPathLenZero {
		t.Errorf("basic constraints: CA %v, path length %d (zero set: %v)", anchor.IsCA, anchor.MaxPathLen, anchor.MaxPathLenZero)
	}
	if anchor.KeyUsage != x509.KeyUsageCertSign {
		t.Errorf("key usage %v, want certificate signing alone", anchor.KeyUsage)
	}
	if anchor.SignatureAlgorithm != x509.PureEd25519 {
		t.Errorf("signed with %v", anchor.SignatureAlgorithm)
	}
	if !anchor.NotBefore.Equal(anchorNotBefore) || !anchor.NotAfter.Equal(anchorNotAfter) {
		t.Errorf("valid %s to %s", anchor.NotBefore, anchor.NotAfter)
	}
	if len(anchor.PermittedDNSDomains) != 1 || anchor.PermittedDNSDomains[0] != chartHost || !anchor.PermittedDNSDomainsCritical {
		t.Errorf("permitted DNS names %v (critical: %v)", anchor.PermittedDNSDomains, anchor.PermittedDNSDomainsCritical)
	}
	if len(anchor.ExcludedIPRanges) != 2 {
		t.Errorf("excluded addresses %v, want all of IPv4 and all of IPv6", anchor.ExcludedIPRanges)
	}
	if err := anchor.CheckSignatureFrom(anchor); err != nil {
		t.Errorf("not self-signed: %v", err)
	}
}

// signedByTheAuthority is a certificate the authority's own key signed for
// names the test chooses: what a holder of the session signing key could
// make. Whether a pod would accept it is the name constraint's to say.
func signedByTheAuthority(t *testing.T, authority *Authority, template *x509.Certificate) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template.SerialNumber = big.NewInt(time.Now().UnixNano())
	template.NotBefore, template.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	authorityKey := authority.deriveKey()
	der, err := x509.CreateCertificate(rand.Reader, template, authority.anchor, &key.PublicKey, authorityKey)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certificate, key
}

func serverLeaf(dnsNames []string, addresses ...string) *x509.Certificate {
	template := &x509.Certificate{DNSNames: dnsNames, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	for _, address := range addresses {
		template.IPAddresses = append(template.IPAddresses, net.ParseIP(address))
	}
	return template
}

// A pod that holds the anchor accepts the web at the anchor's host and at
// nothing else the authority's key could be made to sign for: not another
// name, not an address, not a certificate that carries the host beside
// something else, and not a second authority below this one.
func TestTheTrustAnchorVouchesForItsHostAndNothingElse(t *testing.T) {
	for _, tc := range []struct {
		anchorHost string
		leaf       *x509.Certificate
		dial       string
		accepted   bool
	}{
		{chartHost, serverLeaf([]string{chartHost}), chartHost, true},
		{chartHost, serverLeaf([]string{"jb-concourse-jetbridge-web.cicd.svc"}), "jb-concourse-jetbridge-web.cicd.svc", false},
		{chartHost, serverLeaf([]string{"cicd.svc"}), "cicd.svc", false},
		{chartHost, serverLeaf([]string{"registry.example.com"}), "registry.example.com", false},
		{chartHost, serverLeaf(nil, "10.42.0.17"), "10.42.0.17", false},
		{chartHost, serverLeaf(nil, "fd00:10:42::17"), "fd00:10:42::17", false},
		{chartHost, serverLeaf([]string{chartHost, "registry.example.com"}), chartHost, false},
		{chartHost, serverLeaf([]string{chartHost}, "10.42.0.17"), chartHost, false},

		{"10.42.0.17", serverLeaf(nil, "10.42.0.17"), "10.42.0.17", true},
		{"10.42.0.17", serverLeaf(nil, "10.42.0.18"), "10.42.0.18", false},
		{"10.42.0.17", serverLeaf(nil, "fd00:10:42::17"), "fd00:10:42::17", false},
		{"10.42.0.17", serverLeaf([]string{chartHost}), chartHost, false},
		{"10.42.0.17", serverLeaf([]string{chartHost}, "10.42.0.17"), "10.42.0.17", false},

		{"fd00:10:42::17", serverLeaf(nil, "fd00:10:42::17"), "fd00:10:42::17", true},
		{"fd00:10:42::17", serverLeaf(nil, "fd00:10:42::18"), "fd00:10:42::18", false},
		{"fd00:10:42::17", serverLeaf(nil, "10.42.0.17"), "10.42.0.17", false},
		{"fd00:10:42::17", serverLeaf([]string{chartHost}), chartHost, false},
	} {
		authority := authorityAt(t, knownKey(t), tc.anchorHost, &clock{now: time.Now()})
		name := strings.Join(append(append([]string{}, tc.leaf.DNSNames...), addressStrings(tc.leaf.IPAddresses)...), "+")
		leaf, _ := signedByTheAuthority(t, authority, tc.leaf)
		_, err := leaf.Verify(x509.VerifyOptions{Roots: rootsOf(t, authority), DNSName: tc.dial})
		if tc.accepted && err != nil {
			t.Errorf("anchor for %s: a certificate for %s was refused: %v", tc.anchorHost, name, err)
		}
		if !tc.accepted {
			var invalid x509.CertificateInvalidError
			if !errors.As(err, &invalid) || invalid.Reason != x509.CANotAuthorizedForThisName {
				t.Errorf("anchor for %s: a certificate for %s: %v, want it refused by the anchor's name constraint", tc.anchorHost, name, err)
			}
		}
	}

	// A second authority made under this one signs nothing a pod accepts.
	authority := authorityAt(t, knownKey(t), chartHost, &clock{now: time.Now()})
	below, belowKey := signedByTheAuthority(t, authority, &x509.Certificate{
		Subject: pkix.Name{CommonName: "below"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	})
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := serverLeaf([]string{chartHost})
	template.SerialNumber, template.NotBefore, template.NotAfter = big.NewInt(7), time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	der, err := x509.CreateCertificate(rand.Reader, template, below, &leafKey.PublicKey, belowKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	intermediates := x509.NewCertPool()
	intermediates.AddCert(below)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: rootsOf(t, authority), Intermediates: intermediates, DNSName: chartHost}); err == nil {
		t.Error("a leaf signed by an authority below the trust anchor was accepted")
	}
}

func addressStrings(addresses []net.IP) []string {
	var out []string
	for _, address := range addresses {
		out = append(out, address.String())
	}
	return out
}

// serve presents the authority's certificate on a loopback listener and
// returns its address.
func serve(t *testing.T, authority *Authority) string {
	t.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", authority.ServerTLSConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.(*tls.Conn).Handshake()
			}()
		}
	}()
	return listener.Addr().String()
}

// handshake dials the listener as a pod would, reaching it under serverName.
func handshake(t *testing.T, address string, config *tls.Config) (tls.ConnectionState, error) {
	t.Helper()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", address, config)
	if err != nil {
		return tls.ConnectionState{}, err
	}
	defer conn.Close()
	return conn.ConnectionState(), nil
}

func TestAPodThatHoldsTheAnchorAcceptsTheListenerUnderItsHostOnly(t *testing.T) {
	authority, err := NewAuthority(knownKey(t), chartHost)
	if err != nil {
		t.Fatal(err)
	}
	address := serve(t, authority)

	state, err := handshake(t, address, &tls.Config{RootCAs: rootsOf(t, authority), ServerName: chartHost})
	if err != nil {
		t.Fatalf("a pod holding the anchor, reaching the web by its host: %v", err)
	}
	if state.Version != tls.VersionTLS13 || state.NegotiatedProtocol != "" && state.NegotiatedProtocol != "http/1.1" {
		t.Errorf("negotiated TLS %x and %q", state.Version, state.NegotiatedProtocol)
	}
	if len(state.PeerCertificates) != 1 {
		t.Errorf("the listener sent %d certificates, want the leaf alone", len(state.PeerCertificates))
	}

	var hostname x509.HostnameError
	if _, err := handshake(t, address, &tls.Config{RootCAs: rootsOf(t, authority), ServerName: "jb-concourse-jetbridge-web.cicd.svc"}); !errors.As(err, &hostname) {
		t.Errorf("reaching it under another name: %v, want the name refused", err)
	}

	stranger, err := NewAuthority(anotherKey(t), chartHost)
	if err != nil {
		t.Fatal(err)
	}
	var unknown x509.UnknownAuthorityError
	if _, err := handshake(t, address, &tls.Config{RootCAs: rootsOf(t, stranger), ServerName: chartHost}); !errors.As(err, &unknown) {
		t.Errorf("a pod holding another key's anchor: %v, want the authority unknown", err)
	}

	if _, err := handshake(t, address, &tls.Config{RootCAs: rootsOf(t, authority), ServerName: chartHost, MaxVersion: tls.VersionTLS12}); err == nil {
		t.Error("the listener spoke TLS 1.2")
	}
	// HTTP/2 is not offered.
	state, err = handshake(t, address, &tls.Config{RootCAs: rootsOf(t, authority), ServerName: chartHost, NextProtos: []string{"h2", "http/1.1"}})
	if err != nil || state.NegotiatedProtocol != "http/1.1" {
		t.Errorf("offered h2 and http/1.1: negotiated %q (%v)", state.NegotiatedProtocol, err)
	}
}

// A leaf is valid from an hour before its issue, for a pod whose clock is
// behind, has a key of its own that no other construction shares, and is
// what TLS serves until it is half used.
func TestALeafIsBackdatedShortLivedAndItsKeyIsThisProcesssOwn(t *testing.T) {
	now := &clock{now: time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)}
	authority := authorityAt(t, knownKey(t), chartHost, now)
	first, err := authority.certificate()
	if err != nil {
		t.Fatal(err)
	}
	if got := first.Leaf.NotBefore; !got.Equal(now.Now().Add(-time.Hour)) {
		t.Errorf("valid from %s, want an hour before %s", got, now.Now())
	}
	if got := first.Leaf.NotAfter; !got.Equal(now.Now().Add(30 * 24 * time.Hour)) {
		t.Errorf("valid to %s, want thirty days after %s", got, now.Now())
	}
	if first.Leaf.IsCA || len(first.Leaf.DNSNames) != 1 || first.Leaf.DNSNames[0] != chartHost || len(first.Leaf.IPAddresses) != 0 {
		t.Errorf("the leaf is a CA (%v) or names %v %v", first.Leaf.IsCA, first.Leaf.DNSNames, first.Leaf.IPAddresses)
	}
	if _, ok := first.PrivateKey.(*ecdsa.PrivateKey); !ok {
		t.Errorf("the leaf's key is a %T", first.PrivateKey)
	}

	replica := authorityAt(t, knownKey(t), chartHost, now)
	theirs, err := replica.certificate()
	if err != nil {
		t.Fatal(err)
	}
	if first.PrivateKey.(*ecdsa.PrivateKey).Equal(theirs.PrivateKey) {
		t.Error("two constructions share a leaf key")
	}
	// Each replica's leaf is accepted under the one anchor.
	if _, err := theirs.Leaf.Verify(x509.VerifyOptions{Roots: rootsOf(t, authority), DNSName: chartHost, CurrentTime: now.Now()}); err != nil {
		t.Errorf("another replica's leaf under this replica's anchor: %v", err)
	}
}

func TestALeafIsReplacedOnceHalfItsLifetimeHasPassed(t *testing.T) {
	now := &clock{now: time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)}
	authority := authorityAt(t, knownKey(t), chartHost, now)
	first, _ := authority.certificate()

	now.Advance(15*24*time.Hour - time.Second)
	if same, _ := authority.certificate(); same != first {
		t.Fatal("the leaf was replaced before half its lifetime")
	}
	now.Advance(time.Second)
	second, err := authority.certificate()
	if err != nil {
		t.Fatal(err)
	}
	if second == first || second.Leaf.SerialNumber.Cmp(first.Leaf.SerialNumber) == 0 {
		t.Fatal("the leaf was not replaced at half its lifetime")
	}
	if !second.Leaf.NotAfter.Equal(now.Now().Add(30 * 24 * time.Hour)) {
		t.Errorf("the replacement is valid to %s", second.Leaf.NotAfter)
	}
	if _, err := second.Leaf.Verify(x509.VerifyOptions{Roots: rootsOf(t, authority), DNSName: chartHost, CurrentTime: now.Now()}); err != nil {
		t.Errorf("the replacement under the anchor: %v", err)
	}
	if again, _ := authority.certificate(); again != second {
		t.Error("the replacement was replaced at once")
	}

	// A clock set back to before the leaf's issue: the leaf is replaced, not
	// served from the future.
	now.Advance(-48 * time.Hour)
	third, err := authority.certificate()
	if err != nil || third == second {
		t.Fatalf("with the clock before its issue the leaf was served again (%v)", err)
	}
}

// Many handshakes arrive at the moment a leaf is due. One of them replaces
// it; the rest are served, each either the old leaf or the new one, and no
// third is made.
func TestHandshakesAtRenewalMakeOneReplacement(t *testing.T) {
	now := &clock{now: time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)}
	authority := authorityAt(t, knownKey(t), chartHost, now)
	first, _ := authority.certificate()
	now.Advance(16 * 24 * time.Hour)

	const handshakes = 64
	served := make([]*tls.Certificate, handshakes)
	var start, done sync.WaitGroup
	start.Add(1)
	for i := range handshakes {
		done.Add(1)
		go func() {
			defer done.Done()
			start.Wait()
			certificate, err := authority.certificate()
			if err != nil {
				t.Errorf("handshake %d: %v", i, err)
			}
			served[i] = certificate
		}()
	}
	start.Done()
	done.Wait()

	replacements := map[string]bool{}
	for i, certificate := range served {
		if certificate == nil {
			continue
		}
		if !now.Now().Before(certificate.Leaf.NotAfter) {
			t.Errorf("handshake %d was served an expired leaf", i)
		}
		if certificate != first {
			replacements[certificate.Leaf.SerialNumber.String()] = true
		}
	}
	if len(replacements) != 1 {
		t.Errorf("%d replacements were made for one renewal", len(replacements))
	}
	if settled, _ := authority.certificate(); settled == first {
		t.Error("the old leaf is still the one served after the renewal")
	}
}

// failingRandom gives out random bytes until told to fail.
type failingRandom struct {
	mu   sync.Mutex
	fail bool
}

func (r *failingRandom) failing(fail bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fail = fail
}

func (r *failingRandom) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		return 0, errors.New("no randomness")
	}
	return rand.Read(p)
}

// A web that cannot make a new leaf keeps serving the one it has for as long
// as a pod would accept it, and then says so instead of serving it expired.
func TestALeafThatCannotBeReplacedIsServedOnlyWhileAPodWouldAcceptIt(t *testing.T) {
	now := &clock{now: time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)}
	random := &failingRandom{}
	authority, err := newAuthority(knownKey(t), chartHost, now.Now, random)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := authority.certificate()
	random.failing(true)

	now.Advance(29 * 24 * time.Hour)
	if got, err := authority.certificate(); err != nil || got != first {
		t.Fatalf("a day before its expiry the leaf was not served: %v", err)
	}
	now.Advance(24 * time.Hour)
	if got, err := authority.certificate(); err == nil {
		t.Fatalf("at its expiry a leaf valid to %s was served at %s", got.Leaf.NotAfter, now.Now())
	}

	random.failing(false)
	if got, err := authority.certificate(); err != nil || got == first {
		t.Fatalf("once a leaf can be made again it is not: %v", err)
	}
}

func TestAHostACertificateCannotNameIsRefused(t *testing.T) {
	for _, urlHost := range []string{"", "web step.cicd.svc", "*.cicd.svc", "web_step.cicd.svc", ".cicd.svc", "web..svc", "-web.cicd.svc",
		"web.cicd.svc:8444", "[fd00::1]", "fe80::1%eth0", strings.Repeat("a", 64) + ".svc"} {
		if _, err := NewAuthority(knownKey(t), urlHost); err == nil {
			t.Errorf("an authority was made for the host %q", urlHost)
		}
	}
	if _, err := NewAuthority(nil, chartHost); err == nil {
		t.Error("an authority was made with no session signing key")
	}
}

// The authority's key exists while a leaf is signed and nowhere else: this
// package opens no file, and no value it keeps is that key. A package that
// came to import os, or to keep an ed25519.PrivateKey in a struct, fails
// here.
func TestThePackageWritesNothingAndKeepsNoAuthorityKey(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		read++
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imported := range parsed.Imports {
			path, _ := strconv.Unquote(imported.Path.Value)
			switch path {
			case "os", "io/ioutil", "io/fs", "net/http", "log", "code.cloudfoundry.org/lager/v3":
				t.Errorf("%s imports %s: the authority reads and writes nothing outside its process's memory, and logs nothing", file, path)
			}
		}
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(source), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[1] == "ed25519.PrivateKey" && !strings.HasPrefix(line, "func") {
				t.Errorf("%s keeps an authority key: %q", file, strings.TrimSpace(line))
			}
		}
	}
	if read == 0 {
		t.Fatal("no source file was read: this test looked at nothing")
	}
}
