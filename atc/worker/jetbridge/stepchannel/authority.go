// Package stepchannel is the web's side of the step channel's TLS: the
// authority that proves the web to a step pod.
//
// The step channel is the three routes a step Job's pod calls on the web (the
// step envelope and the Run credential pull's two). The pod proves itself
// with its step token; this package is what proves the web. Its certificate
// authority is derived, in the web's process, from the session signing key
// every web replica already mounts, so every replica and every restart has
// the same one with no operator input, and its certificate (the step channel
// trust anchor) is stamped into each step Job for the pod to verify against
// (docs/adr/0019).
//
// The authority's private key is never stored and not retained: it is
// derived when a leaf is signed, and this package overwrites its own copies
// afterwards. That is best effort, since the libraries that derive and sign
// make copies of their own, and it hides nothing from whoever can read the
// process's memory, where the session signing key it is derived from stays.
// What an Authority holds is the pointer to the
// session signing key its caller already holds, the trust anchor (a public
// certificate), and the current leaf with its own key, which is random per
// process and lives only in memory.
package stepchannel

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// authorityKeyInfo is the HKDF info that separates the authority's key
	// from anything else ever derived from the session signing key. Changing
	// it, or anything else the trust anchor is computed from, changes every
	// trust anchor: a step pod created before the change no longer accepts
	// the web. TestTheTrustAnchorOfAKnownKeyIsPinned fails on such a change.
	authorityKeyInfo = "jetbridge step channel CA v1"

	authorityCommonName = "JetBridge step channel CA"
	leafCommonName      = "JetBridge web step channel"

	// leafBackdate is how far before its issue a leaf starts being valid, for
	// a pod whose clock is behind the web's. leafLifetime is how long after
	// its issue it stays valid, and a leaf is replaced once half of that has
	// passed, so the one being served always has at least half its lifetime
	// left and a web that could not replace it has that long to.
	leafBackdate = time.Hour
	leafLifetime = 30 * 24 * time.Hour
	leafRenewal  = leafLifetime / 2
)

var (
	// The trust anchor's validity is constant, so the certificate is the same
	// bytes whenever it is computed. It does not expire: a pod holds the one
	// it was created with for its whole life, and what ends an anchor is a
	// change of the session signing key, not a date.
	anchorNotBefore = time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	anchorNotAfter  = time.Date(9999, time.December, 31, 23, 59, 59, 0, time.UTC)
)

// Authority issues the certificate the web's step channel listener presents
// for one host, under a trust anchor derived from the session signing key.
type Authority struct {
	sessionKey *rsa.PrivateKey
	host       host
	anchor     *x509.Certificate
	anchorPEM  []byte

	now    func() time.Time
	random io.Reader

	// leaf is the certificate being served. Handshakes read it without a
	// lock; issuing is the one thing serialised, by renewing.
	leaf     atomic.Pointer[issuedLeaf]
	renewing sync.Mutex
}

type issuedLeaf struct {
	certificate *tls.Certificate
	issuedAt    time.Time
	notAfter    time.Time
}

// fresh reports whether the leaf needs no replacement yet.
func (l *issuedLeaf) fresh(now time.Time) bool {
	return !now.Before(l.issuedAt) && now.Before(l.issuedAt.Add(leafRenewal))
}

// servable reports whether a pod would still accept the leaf: issued, and
// not within a pod's clock skew of its expiry.
func (l *issuedLeaf) servable(now time.Time) bool {
	return !now.Before(l.issuedAt) && now.Before(l.notAfter.Add(-leafBackdate))
}

// NewAuthority derives the step channel's authority from the session signing
// key, for the host step pods reach the web by: the host of the step envelope
// URL, a DNS name or an IP address, without a port. It issues the first leaf
// and checks it against the trust anchor, so a host the anchor would not
// vouch for fails here and not in every step.
func NewAuthority(sessionKey *rsa.PrivateKey, urlHost string) (*Authority, error) {
	return newAuthority(sessionKey, urlHost, time.Now, rand.Reader)
}

func newAuthority(sessionKey *rsa.PrivateKey, urlHost string, now func() time.Time, random io.Reader) (*Authority, error) {
	if sessionKey == nil {
		return nil, errors.New("step channel: no session signing key")
	}
	if err := sessionKey.Validate(); err != nil {
		return nil, fmt.Errorf("step channel: the session signing key is not usable: %w", err)
	}
	h, err := parseHost(urlHost)
	if err != nil {
		return nil, fmt.Errorf("step channel: %w", err)
	}
	a := &Authority{sessionKey: sessionKey, host: h, now: now, random: random}

	key := a.deriveKey()
	defer clear(key)
	// Self-signed, and Ed25519 signs without randomness: no reader is given.
	template := anchorTemplate(key.Public().(ed25519.PublicKey), h)
	anchorDER, err := x509.CreateCertificate(nil, template, template, key.Public(), key)
	if err != nil {
		return nil, fmt.Errorf("step channel: making the trust anchor: %w", err)
	}
	if a.anchor, err = x509.ParseCertificate(anchorDER); err != nil {
		return nil, fmt.Errorf("step channel: reading the trust anchor back: %w", err)
	}
	a.anchorPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: anchorDER})

	first, err := a.issue(key, now())
	if err != nil {
		return nil, err
	}
	// What a step pod will do, done once here: the leaf must chain to the
	// anchor for the host, under the anchor's own name constraints.
	roots := x509.NewCertPool()
	roots.AddCert(a.anchor)
	if _, err := first.certificate.Leaf.Verify(x509.VerifyOptions{
		Roots: roots, DNSName: h.String(), CurrentTime: first.issuedAt,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		return nil, fmt.Errorf("step channel: the trust anchor does not vouch for %q: %w", h, err)
	}
	a.leaf.Store(first)
	return a, nil
}

// AnchorPEM is the step channel trust anchor: the authority's certificate,
// PEM-encoded. It is public, and the same bytes from every web that holds the
// same session signing key and is given the same host.
func (a *Authority) AnchorPEM() []byte {
	return bytes.Clone(a.anchorPEM)
}

// AnchorFingerprint is the SHA-256 of the trust anchor's DER, in hex: what
// `openssl x509 -fingerprint -sha256` prints for AnchorPEM, without colons
// and in lower case.
func (a *Authority) AnchorFingerprint() string {
	sum := sha256.Sum256(a.anchor.Raw)
	return hex.EncodeToString(sum[:])
}

// Host is the name the authority vouches for, as the certificates carry it.
func (a *Authority) Host() string {
	return a.host.String()
}

// ServerTLSConfig is the configuration of the step channel's listener: TLS
// 1.3 or later, the current leaf, HTTP/1.1. No client certificate is asked
// for: the pod is authenticated by its step token.
//
// HTTP/2 is not offered. The step routes bound each request by deadlines on
// its connection and ask their callers for a connection per request, so each
// is balanced afresh across the web's replicas; both mean what they say only
// when a connection carries one request at a time.
func (a *Authority) ServerTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		NextProtos: []string{"http/1.1"},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return a.certificate()
		},
	}
}

// certificate is the leaf to present now. A leaf past half its lifetime is
// replaced by the first handshake to notice; the handshakes that arrive while
// it is being replaced are served the one it replaces, which is good for the
// other half. They wait only when there is nothing servable to give them.
func (a *Authority) certificate() (*tls.Certificate, error) {
	now := a.now()
	current := a.leaf.Load()
	if current.fresh(now) {
		return current.certificate, nil
	}
	if !a.renewing.TryLock() {
		if current.servable(now) {
			return current.certificate, nil
		}
		a.renewing.Lock()
	}
	defer a.renewing.Unlock()
	// Another handshake may have replaced it while this one waited.
	if current = a.leaf.Load(); current.fresh(now) {
		return current.certificate, nil
	}
	key := a.deriveKey()
	defer clear(key)
	replacement, err := a.issue(key, now)
	if err != nil {
		if current.servable(now) {
			return current.certificate, nil
		}
		return nil, err
	}
	a.leaf.Store(replacement)
	return replacement.certificate, nil
}

// issue makes a leaf for the host with a new key of its own, signed by the
// authority's key.
func (a *Authority) issue(authorityKey ed25519.PrivateKey, now time.Time) (*issuedLeaf, error) {
	if !authorityKey.Public().(ed25519.PublicKey).Equal(a.anchor.PublicKey) {
		// The session signing key this process holds is not the one its
		// trust anchor was made from.
		return nil, errors.New("step channel: the session signing key changed under the trust anchor")
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), a.random)
	if err != nil {
		return nil, fmt.Errorf("step channel: making the leaf's key: %w", err)
	}
	serial, err := rand.Int(a.random, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, fmt.Errorf("step channel: making the leaf's serial: %w", err)
	}
	template := &x509.Certificate{
		// Zero is not a serial number.
		SerialNumber:          serial.Add(serial, big.NewInt(1)),
		Subject:               pkix.Name{CommonName: leafCommonName},
		NotBefore:             now.Add(-leafBackdate),
		NotAfter:              now.Add(leafLifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		SignatureAlgorithm:    x509.PureEd25519,
	}
	if a.host.ip != nil {
		template.IPAddresses = []net.IP{a.host.ip}
	} else {
		template.DNSNames = []string{a.host.name}
	}
	der, err := x509.CreateCertificate(a.random, template, a.anchor, &leafKey.PublicKey, authorityKey)
	if err != nil {
		return nil, fmt.Errorf("step channel: signing the leaf: %w", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("step channel: reading the leaf back: %w", err)
	}
	return &issuedLeaf{
		// The chain is the leaf alone: a pod already holds the anchor.
		certificate: &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: leafKey, Leaf: parsed},
		issuedAt:    now,
		notAfter:    parsed.NotAfter,
	}, nil
}

// deriveKey is the authority's private key:
//
//	seed = HKDF-SHA256(secret = sessionKeyMaterial, salt = none, info = authorityKeyInfo), 32 bytes
//	key  = Ed25519 from seed
//
// The caller overwrites it once it has signed. The seed and the key material
// are overwritten here. Neither is more than not keeping what need not be
// kept (see the package comment).
func (a *Authority) deriveKey() ed25519.PrivateKey {
	material := sessionKeyMaterial(a.sessionKey)
	defer clear(material)
	seed, err := hkdf.Key(sha256.New, material, nil, authorityKeyInfo, ed25519.SeedSize)
	if err != nil {
		// Only a length HKDF cannot produce, and 32 bytes is not one.
		panic("step channel: " + err.Error())
	}
	defer clear(seed)
	return ed25519.NewKeyFromSeed(seed)
}

// sessionKeyMaterial is the session signing key as the bytes the authority's
// key is derived from: the modulus, the public exponent, then the primes in
// ascending order, each as its minimal big-endian bytes behind a four-byte
// big-endian length.
//
// It is written out here, not taken from a PKCS#1 or PKCS#8 encoding, so that
// it depends on the key and on nothing about how the key was stored or which
// Go release parsed it: the private exponent and the CRT values, which differ
// between tools that write the same key, are left out, and the primes, which
// are what is secret, are put in an order of their own.
func sessionKeyMaterial(key *rsa.PrivateKey) []byte {
	primes := slices.Clone(key.Primes)
	slices.SortFunc(primes, func(a, b *big.Int) int { return a.Cmp(b) })
	fields := append([]*big.Int{key.N, big.NewInt(int64(key.E))}, primes...)
	size := 0
	for _, n := range fields {
		size += 4 + (n.BitLen()+7)/8
	}
	// Sized once, so no append moves it and leaves a copy of the primes.
	material := make([]byte, 0, size)
	for _, n := range fields {
		field := n.Bytes()
		material = binary.BigEndian.AppendUint32(material, uint32(len(field)))
		material = append(material, field...)
		clear(field)
	}
	return material
}

// anchorTemplate is the trust anchor's certificate, every field of it fixed
// by the authority's public key and the host, so that with Ed25519's
// deterministic signature the certificate is the same bytes each time:
//
//   - the serial number and the subject key identifier are set, not left to
//     crypto/x509, whose defaults are random and have changed between Go
//     releases;
//   - it may sign leaves and nothing else, and no certificate below it may
//     sign at all;
//   - it vouches for the host only. A DNS host is the one permitted DNS name,
//     which by X.509's rule covers names under it too, and every IP address
//     is excluded; an IP host is the one permitted address, and every DNS
//     name is excluded. A constraint on one kind of name says nothing about
//     the other, so each case shuts the other kind out by name.
func anchorTemplate(public ed25519.PublicKey, h host) *x509.Certificate {
	identifier := sha256.Sum256(public)
	digest := sha256.New()
	digest.Write(public)
	digest.Write([]byte{0})
	digest.Write([]byte(h.String()))
	serial := new(big.Int).SetBytes(digest.Sum(nil)[:16])
	// Positive, and never zero: the top bit is cleared and the bottom set.
	serial.SetBit(serial, 127, 0).SetBit(serial, 0, 1)

	template := &x509.Certificate{
		SerialNumber:                serial,
		Subject:                     pkix.Name{CommonName: authorityCommonName},
		NotBefore:                   anchorNotBefore,
		NotAfter:                    anchorNotAfter,
		IsCA:                        true,
		BasicConstraintsValid:       true,
		MaxPathLen:                  0,
		MaxPathLenZero:              true,
		KeyUsage:                    x509.KeyUsageCertSign,
		SubjectKeyId:                identifier[:20],
		SignatureAlgorithm:          x509.PureEd25519,
		PermittedDNSDomainsCritical: true,
	}
	if h.ip != nil {
		bits := 8 * len(h.ip)
		template.PermittedIPRanges = []*net.IPNet{{IP: h.ip, Mask: net.CIDRMask(bits, bits)}}
		// The empty name is the suffix of every DNS name.
		template.ExcludedDNSDomains = []string{""}
	} else {
		template.PermittedDNSDomains = []string{h.name}
		template.ExcludedIPRanges = []*net.IPNet{
			{IP: net.IPv4zero.To4(), Mask: net.CIDRMask(0, 32)},
			{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)},
		}
	}
	return template
}

// host is the one name an authority vouches for: a DNS name, or an IP address
// in its shortest form (four bytes for IPv4).
type host struct {
	name string
	ip   net.IP
}

func (h host) String() string {
	if h.ip != nil {
		return h.ip.String()
	}
	return h.name
}

// parseHost reads a URL's host, as url.URL.Hostname gives it: no port, and an
// IPv6 address without its brackets. A DNS name is lower-cased and loses a
// trailing dot, which is how a client matches it against a certificate.
func parseHost(urlHost string) (host, error) {
	if ip := net.ParseIP(urlHost); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		return host{ip: ip}, nil
	}
	name := strings.ToLower(strings.TrimSuffix(urlHost, "."))
	if !isHostname(name) {
		return host{}, fmt.Errorf("%q is not a DNS name or an IP address a certificate can be issued for", urlHost)
	}
	return host{name: name}, nil
}

// isHostname reports whether name is dot-separated labels of letters, digits
// and hyphens, at most 253 bytes: what a Service's DNS name is. No wildcard,
// no underscore, no empty label.
func isHostname(name string) bool {
	if name == "" || len(name) > 253 {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range []byte(label) {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}
