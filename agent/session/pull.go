package session

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ErrCredentialHandoffRefused is a pulled handoff the web ended: it answered
// that this worker is not the pod the credential is for, that the offer is
// over, or that the delivery failed. Retrying cannot help; the Run's owner
// submits again.
var ErrCredentialHandoffRefused = errors.New("credential handoff refused")

const (
	// pullResponseLimit caps what is read of any answer. A credential is at
	// most maxCredentialBytes, which base64 and the envelope keep under this.
	pullResponseLimit = 128 << 10
	// pullRequestTimeout bounds one request. The web holds a poll about two
	// seconds and an acknowledgement about ten.
	pullRequestTimeout = 15 * time.Second
	// pullAskAgain is the pause after an answer that means "not here, not
	// yet": the next request may reach another web replica that has it.
	pullAskAgain = 100 * time.Millisecond
	// pullRetryPause is the pause after a failure: a refused token, a web
	// that is away, an answer that is not the web's.
	pullRetryPause = time.Second
	// pullReadyBudget bounds the acknowledgement, retries included.
	pullReadyBudget = 20 * time.Second
)

// PullOptions describe a pulled credential handoff.
type PullOptions struct {
	// URL is the web's Run credential route, as the runtime names it to the
	// worker. Its acknowledgement route is the path element "ready" under
	// it.
	URL string
	// TokenFile holds the pod's step token. It is read for every request:
	// the kubelet rotates it.
	TokenFile string
	// CAFile, if set, holds the PEM roots an https URL is verified against
	// instead of the system's.
	CAFile string
	// RunID is the Run this worker produces a result for.
	RunID int
	// Timeout bounds the wait for the credential.
	Timeout time.Duration
}

// PullCredentialHandoff is the handoff of a worker in a pod that cannot be
// exec'd into: the worker asks the web for its Run's credential, presenting
// its pod's step token, until the web has it to give. The stream it returns
// is the credential; like the socket handoff's it is acknowledged only once
// the worker has staged the credential and checked its provider, and the
// web's answer to that acknowledgement is whether the session may proceed.
//
// Nothing is requested until the first Read. Every wait is bounded: a
// credential that never comes is ErrCredentialHandoffTimeout naming what the
// web last said, and one the web ends is ErrCredentialHandoffRefused. No
// error carries anything the web sent.
func PullCredentialHandoff(ctx context.Context, opts PullOptions) (io.ReadCloser, error) {
	if opts.RunID <= 0 || opts.Timeout <= 0 {
		return nil, errors.New("positive Run ID and handoff timeout are required")
	}
	if !filepath.IsAbs(opts.TokenFile) {
		return nil, errors.New("the step token file must be an absolute path")
	}
	target, err := url.Parse(opts.URL)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" ||
		target.User != nil || target.RawQuery != "" || target.Fragment != "" {
		// The URL is not quoted: a malformed one may hold what it should not.
		return nil, errors.New("the Run credential URL must be a plain http or https URL")
	}
	transport := &http.Transport{
		// Never the environment's proxy: the credential goes to the web and
		// to nothing a variable in the pod names.
		Proxy: nil,
		// Each request on its own connection, so each is balanced afresh
		// across the web's replicas: only one of them holds the offer.
		DisableKeepAlives:     true,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: pullRequestTimeout,
	}
	if opts.CAFile != "" {
		if target.Scheme != "https" {
			return nil, errors.New("a CA file is for an https Run credential URL")
		}
		pem, err := os.ReadFile(opts.CAFile)
		roots := x509.NewCertPool()
		if err != nil || !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("the Run credential CA file holds no certificate")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	handoffCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	p := &credentialPull{
		ctx: handoffCtx, cancel: cancel, opts: opts,
		// Both routes are built here, once, by net/url: a URL written with a
		// trailing slash still names .../ready, not ...//ready.
		pollURL: target.String(), readyURL: target.JoinPath("ready").String(),
		client: &http.Client{
			Transport: transport,
			// A redirect is never followed: the token and the acknowledgement
			// go only where the runtime said.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	context.AfterFunc(handoffCtx, func() { transport.CloseIdleConnections() })
	return p, nil
}

type credentialPull struct {
	ctx    context.Context
	cancel context.CancelFunc
	opts   PullOptions
	// pollURL is where the credential is asked for and readyURL where it is
	// acknowledged.
	pollURL, readyURL string
	client            *http.Client

	// mu serialises Read, Acknowledge and the clearing in Close. Close
	// cancels ctx before it takes mu, so it never waits out a request.
	mu         sync.Mutex
	asked      bool
	err        error
	delivery   string
	credential []byte
	unread     []byte
	closed     bool
}

func (p *credentialPull) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0, errors.New("credential handoff closed")
	}
	if !p.asked {
		p.asked = true
		p.err = p.ask()
		p.unread = p.credential
	}
	if p.err != nil {
		return 0, p.err
	}
	if len(p.unread) == 0 {
		return 0, io.EOF
	}
	n := copy(b, p.unread)
	p.unread = p.unread[n:]
	return n, nil
}

// ask polls until the web answers with the credential, ends the handoff, or
// the timeout passes.
func (p *credentialPull) ask() error {
	request := fmt.Sprintf(`{"run_id":%d}`, p.opts.RunID)
	last := "it was never reached"
	for {
		pause := pullRetryPause
		status, body, err := p.post(p.ctx, p.pollURL, request)
		switch {
		case err != nil:
			last = err.Error()
		case status == http.StatusOK:
			var answer struct {
				RunID      int    `json:"run_id"`
				Delivery   string `json:"delivery"`
				Credential []byte `json:"credential"`
			}
			err := json.Unmarshal(body, &answer)
			clear(body)
			switch {
			case err != nil || !isDeliveryID(answer.Delivery) || len(answer.Credential) == 0:
				clear(answer.Credential)
				last = "it answered 200 with something that is not a credential delivery"
			case answer.RunID != p.opts.RunID:
				clear(answer.Credential)
				return fmt.Errorf("%w: the web answered with the credential of another Run", ErrCredentialHandoffRefused)
			default:
				p.delivery, p.credential = answer.Delivery, answer.Credential
				return nil
			}
		case status == http.StatusNoContent:
			last, pause = "it had no credential for this Run yet (204)", pullAskAgain
		case status == http.StatusBadRequest, status == http.StatusForbidden, status == http.StatusConflict, status == http.StatusGone,
			status >= 300 && status < 400:
			return fmt.Errorf("%w: %s", ErrCredentialHandoffRefused, pollRefusal(status))
		case status == http.StatusUnauthorized:
			// The token is read again for the next request: it may have
			// been rotated under this one.
			last = "it refused this pod's step token (401)"
		default:
			last = fmt.Sprintf("it answered %d", status)
		}
		if !p.pause(p.ctx, pause) {
			if p.ctx.Err() == context.DeadlineExceeded {
				return fmt.Errorf("%w: the web gave this worker no Run credential within %s; the last time it was asked, %s",
					ErrCredentialHandoffTimeout, p.opts.Timeout, last)
			}
			return errors.New("credential handoff closed")
		}
	}
}

func pollRefusal(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "the web did not understand the request for the Run's credential (400)"
	case http.StatusForbidden:
		return "the web serves a Run credential only to an exact execution's step Job pod, and this is not one (403)"
	case http.StatusConflict:
		return "the credential offered to this pod is for another Run (409)"
	case http.StatusGone:
		return "the credential offered to this pod was already acknowledged or withdrawn (410)"
	default:
		return fmt.Sprintf("the Run credential URL redirects (%d), and a redirect is never followed", status)
	}
}

// Acknowledge tells the web the credential is staged and returns nil only if
// the web answers that this pod was still the Run's pod afterwards. On any
// error the caller destroys what it staged. It ends the handoff either way.
func (p *credentialPull) Acknowledge() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.delivery == "" {
		return errors.New("credential handoff closed before readiness")
	}
	defer p.closeLocked()
	ctx, cancel := context.WithTimeout(p.ctx, pullReadyBudget)
	defer cancel()
	request := fmt.Sprintf(`{"run_id":%d,"delivery":%q}`, p.opts.RunID, p.delivery)
	last := "it was never reached"
	for {
		pause := pullRetryPause
		status, body, err := p.post(ctx, p.readyURL, request)
		switch {
		case err != nil:
			last = err.Error()
		case status == http.StatusOK:
			var answer struct {
				RunID  int    `json:"run_id"`
				Status string `json:"status"`
			}
			if json.Unmarshal(body, &answer) == nil && answer.RunID == p.opts.RunID && answer.Status == "ready" {
				return nil
			}
			last = "it answered 200 with something that is not a readiness"
		case status == http.StatusNotFound:
			// Another replica than the one that holds the delivery.
			last, pause = "it knew no such delivery (404)", pullAskAgain
		case status == http.StatusBadRequest, status == http.StatusForbidden, status == http.StatusConflict, status == http.StatusGone,
			status >= 300 && status < 400:
			return fmt.Errorf("%w: %s", ErrCredentialHandoffRefused, readyRefusal(status))
		case status == http.StatusUnauthorized:
			last = "it refused this pod's step token (401)"
		default:
			last = fmt.Sprintf("it answered %d", status)
		}
		if !p.pause(ctx, pause) {
			return fmt.Errorf("%w: the web did not confirm this worker's readiness in time; the last time it was asked, %s",
				ErrCredentialHandoffTimeout, last)
		}
	}
}

func readyRefusal(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "the web did not understand the acknowledgement (400)"
	case http.StatusForbidden:
		return "the web takes an acknowledgement only from an exact execution's step Job pod, and this is not one (403)"
	case http.StatusConflict:
		return "the web found this pod was no longer the Run's pod after it acknowledged (409)"
	case http.StatusGone:
		return "the delivery had been withdrawn before this worker acknowledged it (410)"
	default:
		return fmt.Sprintf("the Run credential URL redirects (%d), and a redirect is never followed", status)
	}
}

// post sends one request on its own connection, with the token as it is in
// its file now, and returns the answer's status and at most
// pullResponseLimit of its body. Its errors say what failed and never quote
// an answer.
func (p *credentialPull) post(ctx context.Context, target, body string) (int, []byte, error) {
	raw, err := os.ReadFile(p.opts.TokenFile)
	token := strings.TrimSpace(string(raw))
	if err != nil || token == "" {
		return 0, nil, errors.New("this pod's step token file could not be read")
	}
	ctx, cancel := context.WithTimeout(ctx, pullRequestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(body))
	if err != nil {
		return 0, nil, errors.New("the request could not be built")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := p.client.Do(request)
	if err != nil {
		// A *url.Error names the method and URL, and neither is secret.
		return 0, nil, fmt.Errorf("it could not be reached (%v)", err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(response.Body, pullResponseLimit+1))
	if err != nil || len(answer) > pullResponseLimit {
		clear(answer)
		return 0, nil, fmt.Errorf("its answer (%d) could not be read or was larger than %d bytes", response.StatusCode, pullResponseLimit)
	}
	return response.StatusCode, answer, nil
}

// pause waits d, and reports false if ctx ended first.
func (p *credentialPull) pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Close ends the handoff and clears the credential it holds. A request in
// flight is abandoned.
func (p *credentialPull) Close() error {
	p.cancel()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closeLocked()
	return nil
}

func (p *credentialPull) closeLocked() {
	p.cancel()
	p.closed = true
	clear(p.credential)
	p.credential, p.unread = nil, nil
}

// isDeliveryID reports whether id has the shape of a delivery ID: sixteen
// bytes in lowercase hex. It goes back to the web in a JSON string.
func isDeliveryID(id string) bool {
	return len(id) == 32 && !bytes.ContainsFunc([]byte(id), func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	})
}
