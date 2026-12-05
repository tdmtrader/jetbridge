package session_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/concourse/concourse/agent/session"
	"github.com/concourse/concourse/agent/session/codextest"
)

const pulledDelivery = "000102030405060708090a0b0c0d0e0f"

// pullWeb plays the web's two routes. answer decides each request; every
// request and every connection is counted.
type pullWeb struct {
	t      *testing.T
	server *httptest.Server
	token  string

	mu          sync.Mutex
	polls       []pulled
	readies     []pulled
	connections int
	// answer is called with the request and how many of its kind came
	// before it; it writes the response.
	poll, ready func(w http.ResponseWriter, n int)
}

type pulled struct {
	token, body, contentType string
	at                       time.Time
}

func newPullWeb(t *testing.T) *pullWeb {
	t.Helper()
	web := &pullWeb{t: t}
	web.token = filepath.Join(t.TempDir(), "token")
	web.setToken("first-token")
	web.poll = func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusNoContent) }
	web.ready = func(w http.ResponseWriter, _ int) { fmt.Fprintf(w, "{\"run_id\":7,\"status\":\"ready\"}\n") }
	web.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen := pulled{strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), string(body), r.Header.Get("Content-Type"), time.Now()}
		if r.Method != http.MethodPost {
			t.Errorf("%s %s: the routes are POSTs", r.Method, r.URL.Path)
		}
		web.mu.Lock()
		var answer func(http.ResponseWriter, int)
		var n int
		switch r.URL.Path {
		case "/runtime/v1/run-credential":
			answer, n = web.poll, len(web.polls)
			web.polls = append(web.polls, seen)
		case "/runtime/v1/run-credential/ready":
			answer, n = web.ready, len(web.readies)
			web.readies = append(web.readies, seen)
		default:
			t.Errorf("a request to %s", r.URL.Path)
		}
		web.mu.Unlock()
		if answer != nil {
			answer(w, n)
		}
	}))
	web.server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			web.mu.Lock()
			web.connections++
			web.mu.Unlock()
		}
	}
	web.server.Start()
	t.Cleanup(web.server.Close)
	return web
}

func (w *pullWeb) setToken(token string) {
	w.t.Helper()
	// Replaced, not rewritten in place: that is how the kubelet rotates it.
	next := w.token + ".next"
	if err := os.WriteFile(next, []byte(token+"\n"), 0o600); err != nil {
		w.t.Fatal(err)
	}
	if err := os.Rename(next, w.token); err != nil {
		w.t.Fatal(err)
	}
}

func (w *pullWeb) seen() (polls, readies []pulled, connections int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]pulled(nil), w.polls...), append([]pulled(nil), w.readies...), w.connections
}

func (w *pullWeb) options(timeout time.Duration) session.PullOptions {
	return session.PullOptions{URL: w.server.URL + "/runtime/v1/run-credential", TokenFile: w.token, RunID: 7, Timeout: timeout}
}

func (w *pullWeb) pull(timeout time.Duration) io.ReadCloser {
	w.t.Helper()
	auth, err := session.PullCredentialHandoff(context.Background(), w.options(timeout))
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { auth.Close() })
	return auth
}

// credential writes a poll's 200 for credential.
func credential(w http.ResponseWriter, runID int, credential []byte) {
	fmt.Fprintf(w, `{"run_id":%d,"delivery":%q,"credential":%q}`, runID, pulledDelivery, base64.StdEncoding.EncodeToString(credential))
}

func acknowledge(t *testing.T, auth io.ReadCloser) error {
	t.Helper()
	return auth.(interface{ Acknowledge() error }).Acknowledge()
}

func TestPullCredentialHandoffRefusesAnIncompleteRequest(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	notPEM := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	valid := session.PullOptions{URL: "http://web.cicd.svc:8080/runtime/v1/run-credential", TokenFile: token, RunID: 7, Timeout: time.Second}
	for name, change := range map[string]func(*session.PullOptions){
		"no Run ID":             func(o *session.PullOptions) { o.RunID = 0 },
		"no timeout":            func(o *session.PullOptions) { o.Timeout = 0 },
		"a relative token file": func(o *session.PullOptions) { o.TokenFile = "token" },
		"no URL":                func(o *session.PullOptions) { o.URL = "" },
		"a URL with no host":    func(o *session.PullOptions) { o.URL = "http:///runtime/v1/run-credential" },
		"a file URL":            func(o *session.PullOptions) { o.URL = "file:///var/run/secrets/token" },
		"a URL with a user":     func(o *session.PullOptions) { o.URL = "http://user:pw@web/runtime/v1/run-credential" },
		"a URL with a query":    func(o *session.PullOptions) { o.URL = "http://web/runtime/v1/run-credential?to=elsewhere" },
		"a CA for plain http":   func(o *session.PullOptions) { o.CAFile = notPEM },
		"a CA that is no PEM": func(o *session.PullOptions) {
			o.URL, o.CAFile = "https://web/runtime/v1/run-credential", notPEM
		},
		"a CA that is absent": func(o *session.PullOptions) {
			o.URL, o.CAFile = "https://web/runtime/v1/run-credential", filepath.Join(t.TempDir(), "absent.pem")
		},
	} {
		opts := valid
		change(&opts)
		auth, err := session.PullCredentialHandoff(context.Background(), opts)
		if err == nil {
			auth.Close()
			t.Errorf("%s: a handoff was opened", name)
		} else if strings.Contains(err.Error(), "pw@") {
			t.Errorf("%s: the refusal quotes the URL: %v", name, err)
		}
	}
	// Opening asks nothing: the token file need not exist yet.
	auth, err := session.PullCredentialHandoff(context.Background(), valid)
	if err != nil {
		t.Fatal(err)
	}
	auth.Close()
}

// The golden is the contract with the web's handler, which is tested against
// the same file (atc/worker/jetbridge): the two share no code.
func TestPullCredentialHandoffSpeaksTheWireGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "run-credential-pull.json"))
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Credential  string
		Poll, Ready struct{ Method, Path, Request, Response string }
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	web := newPullWeb(t)
	web.poll = func(w http.ResponseWriter, _ int) { io.WriteString(w, golden.Poll.Response) }
	web.ready = func(w http.ResponseWriter, _ int) { io.WriteString(w, golden.Ready.Response) }
	if golden.Poll.Path != "/runtime/v1/run-credential" || golden.Ready.Path != golden.Poll.Path+"/ready" || golden.Poll.Method != "POST" || golden.Ready.Method != "POST" {
		t.Fatalf("the golden's routes are %s %s and %s %s", golden.Poll.Method, golden.Poll.Path, golden.Ready.Method, golden.Ready.Path)
	}

	auth := web.pull(10 * time.Second)
	got, err := io.ReadAll(auth)
	if err != nil || string(got) != golden.Credential {
		t.Fatalf("read %q, %v; the golden's credential is %q", got, err, golden.Credential)
	}
	if err := acknowledge(t, auth); err != nil {
		t.Fatal(err)
	}
	polls, readies, _ := web.seen()
	if len(polls) != 1 || polls[0].body != golden.Poll.Request || polls[0].token != "first-token" || polls[0].contentType != "application/json" {
		t.Errorf("polled %+v; the golden's request is %q", polls, golden.Poll.Request)
	}
	if len(readies) != 1 || readies[0].body != golden.Ready.Request || readies[0].token != "first-token" {
		t.Errorf("acknowledged %+v; the golden's request is %q", readies, golden.Ready.Request)
	}
}

func TestAPulledHandoffAsksUntilTheWebHasTheCredential(t *testing.T) {
	web := newPullWeb(t)
	web.poll = func(w http.ResponseWriter, n int) {
		if n < 3 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		credential(w, 7, codextest.Auth())
	}
	auth := web.pull(10 * time.Second)
	if polls, _, _ := web.seen(); len(polls) != 0 {
		t.Fatal("the handoff asked before it was read")
	}
	got, err := io.ReadAll(auth)
	if err != nil || string(got) != string(codextest.Auth()) {
		t.Fatalf("read %d bytes, %v", len(got), err)
	}
	polls, _, connections := web.seen()
	if len(polls) != 4 {
		t.Fatalf("asked %d times, want 4", len(polls))
	}
	// Each request has its own connection, so each is balanced afresh
	// across the web's replicas.
	if connections != len(polls) {
		t.Errorf("%d requests used %d connections; keep-alive pins a retry to the replica that just said no", len(polls), connections)
	}
	for i := 1; i < len(polls); i++ {
		if gap := polls[i].at.Sub(polls[i-1].at); gap < 90*time.Millisecond {
			t.Errorf("asked again after %s; a web that answers at once must not be hammered", gap)
		}
	}
	if err := acknowledge(t, auth); err != nil {
		t.Fatal(err)
	}
	if _, readies, connections := web.seen(); len(readies) != 1 || connections != 5 {
		t.Errorf("%d acknowledgements, %d connections in all", len(readies), connections)
	}
	// The handoff is over: nothing more is read or acknowledged.
	if _, err := auth.Read(make([]byte, 1)); err == nil || err == io.EOF {
		t.Errorf("read after the acknowledgement: %v", err)
	}
	if err := acknowledge(t, auth); err == nil {
		t.Error("acknowledged twice")
	}
}

// The kubelet rotates the token file. A request presents the token as it is
// then, so a 401 for a token that expired during the wait heals itself.
func TestAPulledHandoffPresentsTheTokenAsItIsNow(t *testing.T) {
	web := newPullWeb(t)
	web.poll = func(w http.ResponseWriter, n int) {
		web.mu.Lock()
		token := web.polls[n].token
		web.mu.Unlock()
		if token != "second-token" {
			web.setToken("second-token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		credential(w, 7, codextest.Auth())
	}
	web.ready = func(w http.ResponseWriter, n int) {
		web.mu.Lock()
		token := web.readies[n].token
		web.mu.Unlock()
		if token != "third-token" {
			web.setToken("third-token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, "{\"run_id\":7,\"status\":\"ready\"}\n")
	}
	auth := web.pull(20 * time.Second)
	if _, err := io.ReadAll(auth); err != nil {
		t.Fatalf("a 401 before the token was rotated ended the handoff: %v", err)
	}
	if err := acknowledge(t, auth); err != nil {
		t.Fatalf("a 401 before the token was rotated ended the acknowledgement: %v", err)
	}
	polls, readies, _ := web.seen()
	if len(polls) != 2 || polls[0].token != "first-token" || polls[1].token != "second-token" || len(readies) != 2 || readies[1].token != "third-token" {
		t.Errorf("polls %+v, readies %+v", polls, readies)
	}
}

func TestAPulledHandoffStopsWhenTheWebEndsIt(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusConflict, http.StatusGone} {
		t.Run(fmt.Sprint("poll ", status), func(t *testing.T) {
			web := newPullWeb(t)
			web.poll = func(w http.ResponseWriter, _ int) { http.Error(w, "A-BODY-NOBODY-QUOTES", status) }
			began := time.Now()
			_, err := io.ReadAll(web.pull(20 * time.Second))
			if !errors.Is(err, session.ErrCredentialHandoffRefused) || !strings.Contains(err.Error(), fmt.Sprintf("(%d)", status)) {
				t.Fatalf("got %v", err)
			}
			if strings.Contains(err.Error(), "A-BODY") {
				t.Errorf("the error quotes the web's answer: %v", err)
			}
			if polls, _, _ := web.seen(); len(polls) != 1 || time.Since(began) > 5*time.Second {
				t.Errorf("asked %d times over %s; a refusal is final", len(polls), time.Since(began))
			}
		})
	}
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusConflict, http.StatusGone} {
		t.Run(fmt.Sprint("ready ", status), func(t *testing.T) {
			web := newPullWeb(t)
			web.poll = func(w http.ResponseWriter, _ int) { credential(w, 7, codextest.Auth()) }
			web.ready = func(w http.ResponseWriter, _ int) { http.Error(w, "A-BODY-NOBODY-QUOTES", status) }
			auth := web.pull(20 * time.Second)
			if _, err := io.ReadAll(auth); err != nil {
				t.Fatal(err)
			}
			err := acknowledge(t, auth)
			if !errors.Is(err, session.ErrCredentialHandoffRefused) || !strings.Contains(err.Error(), fmt.Sprintf("(%d)", status)) || strings.Contains(err.Error(), "A-BODY") {
				t.Fatalf("got %v", err)
			}
			if _, readies, _ := web.seen(); len(readies) != 1 {
				t.Errorf("acknowledged %d times; a refusal is final", len(readies))
			}
		})
	}
	t.Run("another Run's credential", func(t *testing.T) {
		web := newPullWeb(t)
		web.poll = func(w http.ResponseWriter, _ int) { credential(w, 8, codextest.Auth()) }
		got, err := io.ReadAll(web.pull(20 * time.Second))
		if !errors.Is(err, session.ErrCredentialHandoffRefused) || len(got) != 0 {
			t.Fatalf("read %d bytes, %v", len(got), err)
		}
	})
}

// A redirect is never followed: neither the token nor the acknowledgement
// goes anywhere but where the runtime said.
func TestAPulledHandoffNeverFollowsARedirect(t *testing.T) {
	elsewhere := newPullWeb(t)
	web := newPullWeb(t)
	web.poll = func(w http.ResponseWriter, _ int) {
		w.Header().Set("Location", elsewhere.server.URL+"/runtime/v1/run-credential")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}
	_, err := io.ReadAll(web.pull(20 * time.Second))
	if !errors.Is(err, session.ErrCredentialHandoffRefused) || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("got %v", err)
	}
	if polls, _, connections := elsewhere.seen(); len(polls) != 0 || connections != 0 {
		t.Fatalf("the redirect was followed: %d requests reached its target", len(polls))
	}

	web.poll = func(w http.ResponseWriter, _ int) { credential(w, 7, codextest.Auth()) }
	web.ready = func(w http.ResponseWriter, _ int) {
		w.Header().Set("Location", elsewhere.server.URL+"/runtime/v1/run-credential/ready")
		w.WriteHeader(http.StatusPermanentRedirect)
	}
	auth := web.pull(20 * time.Second)
	if _, err := io.ReadAll(auth); err != nil {
		t.Fatal(err)
	}
	if err := acknowledge(t, auth); !errors.Is(err, session.ErrCredentialHandoffRefused) {
		t.Fatalf("got %v", err)
	}
	if _, readies, _ := elsewhere.seen(); len(readies) != 0 {
		t.Fatal("the acknowledgement followed a redirect")
	}
}

// Every wait is bounded, and the error says what did not happen and what the
// web last said, never what it sent.
func TestAPulledHandoffTimesOutNamingWhatTheWebLastSaid(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(w http.ResponseWriter, n int)
		last   string
	}{
		"no credential yet": {func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusNoContent) }, "it had no credential for this Run yet (204)"},
		"a web that is away": {func(w http.ResponseWriter, _ int) {
			http.Error(w, "A-BODY-NOBODY-QUOTES", http.StatusServiceUnavailable)
		}, "it answered 503"},
		"a route the web does not have": {func(w http.ResponseWriter, _ int) { http.NotFound(w, nil) }, "it answered 404"},
		"a token it refuses":            {func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusUnauthorized) }, "it refused this pod's step token (401)"},
		"an answer that is not the web's": {func(w http.ResponseWriter, _ int) {
			io.WriteString(w, "<html>A-BODY-NOBODY-QUOTES</html>")
		}, "something that is not a credential delivery"},
		"an answer with no credential": {func(w http.ResponseWriter, _ int) {
			fmt.Fprintf(w, `{"run_id":7,"delivery":%q,"credential":""}`, pulledDelivery)
		}, "something that is not a credential delivery"},
		"a delivery that is not an ID": {func(w http.ResponseWriter, _ int) {
			io.WriteString(w, `{"run_id":7,"delivery":"\",\"run_id\":8,\"x\":\"","credential":"e30="}`)
		}, "something that is not a credential delivery"},
		"an answer over the cap": {func(w http.ResponseWriter, _ int) {
			io.WriteString(w, `{"run_id":7,"delivery":"`+pulledDelivery+`","credential":"`+strings.Repeat("A", 200<<10)+`"}`)
		}, "larger than 131072 bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			web := newPullWeb(t)
			web.poll = tc.answer
			began := time.Now()
			got, err := io.ReadAll(web.pull(400 * time.Millisecond))
			if !errors.Is(err, session.ErrCredentialHandoffTimeout) || len(got) != 0 {
				t.Fatalf("read %d bytes, %v", len(got), err)
			}
			if !strings.Contains(err.Error(), "no Run credential within 400ms") || !strings.Contains(err.Error(), tc.last) {
				t.Errorf("the error does not say what happened: %v", err)
			}
			if strings.Contains(err.Error(), "A-BODY") || strings.Contains(err.Error(), "AAAA") {
				t.Errorf("the error quotes the web's answer: %v", err)
			}
			if took := time.Since(began); took < 400*time.Millisecond || took > 5*time.Second {
				t.Errorf("gave up after %s", took)
			}
		})
	}

	t.Run("no web at all", func(t *testing.T) {
		web := newPullWeb(t)
		web.server.Close()
		_, err := io.ReadAll(web.pull(400 * time.Millisecond))
		if !errors.Is(err, session.ErrCredentialHandoffTimeout) || !strings.Contains(err.Error(), "could not be reached") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("no token", func(t *testing.T) {
		web := newPullWeb(t)
		if err := os.Remove(web.token); err != nil {
			t.Fatal(err)
		}
		_, err := io.ReadAll(web.pull(400 * time.Millisecond))
		if !errors.Is(err, session.ErrCredentialHandoffTimeout) || !strings.Contains(err.Error(), "step token file could not be read") {
			t.Fatalf("got %v", err)
		}
		if polls, _, _ := web.seen(); len(polls) != 0 {
			t.Error("a request was sent with no token")
		}
	})
}

// An acknowledgement that reaches a replica without the delivery is sent
// again, to whichever replica answers next, and only for so long.
func TestAPulledAcknowledgementIsRepeatedUntilAReplicaKnowsTheDelivery(t *testing.T) {
	web := newPullWeb(t)
	web.poll = func(w http.ResponseWriter, _ int) { credential(w, 7, codextest.Auth()) }
	web.ready = func(w http.ResponseWriter, n int) {
		if n < 3 {
			http.NotFound(w, nil)
			return
		}
		fmt.Fprintf(w, "{\"run_id\":7,\"status\":\"ready\"}\n")
	}
	auth := web.pull(20 * time.Second)
	if _, err := io.ReadAll(auth); err != nil {
		t.Fatal(err)
	}
	if err := acknowledge(t, auth); err != nil {
		t.Fatal(err)
	}
	if _, readies, connections := web.seen(); len(readies) != 4 || connections != 5 {
		t.Errorf("%d acknowledgements over %d connections in all; want 4, each on its own", len(readies), connections)
	}

	for name, answer := range map[string]func(w http.ResponseWriter, n int){
		"no replica knows it": func(w http.ResponseWriter, _ int) { http.NotFound(w, nil) },
		"no verdict ever":     func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusServiceUnavailable) },
		"a readiness for another Run": func(w http.ResponseWriter, _ int) {
			fmt.Fprintf(w, "{\"run_id\":8,\"status\":\"ready\"}\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			web := newPullWeb(t)
			web.poll = func(w http.ResponseWriter, _ int) { credential(w, 7, codextest.Auth()) }
			web.ready = answer
			auth := web.pull(600 * time.Millisecond)
			if _, err := io.ReadAll(auth); err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			err := acknowledge(t, auth)
			if !errors.Is(err, session.ErrCredentialHandoffTimeout) || !strings.Contains(err.Error(), "did not confirm this worker's readiness") {
				t.Fatalf("got %v", err)
			}
			if time.Since(began) > 5*time.Second {
				t.Errorf("gave up after %s", time.Since(began))
			}
		})
	}
}

func TestClosingAPulledHandoffAbandonsItsRequest(t *testing.T) {
	web := newPullWeb(t)
	release := make(chan struct{})
	defer close(release)
	web.poll = func(w http.ResponseWriter, _ int) { <-release }
	auth := web.pull(time.Minute)
	read := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(auth)
		read <- err
	}()
	for {
		if polls, _, _ := web.seen(); len(polls) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	began := time.Now()
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-read:
		if err == nil || errors.Is(err, session.ErrCredentialHandoffTimeout) {
			t.Fatalf("the abandoned read returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the read outlived Close")
	}
	if time.Since(began) > 2*time.Second {
		t.Errorf("Close took %s", time.Since(began))
	}
}

// staging is Codex's provider with the release check stubbed, so a session
// opens without the pinned release: these tests are about the handoff.
type staging struct{ session.Codex }

func (staging) Version(context.Context, func(...string) ([]byte, error)) (string, error) {
	return "staged", nil
}
func (staging) Prepare(context.Context, func(...string) ([]byte, error), string) error { return nil }

// A session opens only on the web's word that the pod was still the Run's
// pod after it staged the credential. Refused that, or refused the
// credential, nothing of the session remains, and the reason is the
// handoff's own.
func TestASessionOpensOnlyOnThePulledHandoffsReadiness(t *testing.T) {
	open := func(t *testing.T, web *pullWeb) (*session.Session, string, error) {
		runtime := t.TempDir()
		s, err := session.Open(context.Background(), session.Options{RuntimeDir: runtime, Provider: staging{}, Executable: "/bin/echo", Auth: web.pull(20 * time.Second)})
		return s, runtime, err
	}

	t.Run("ready", func(t *testing.T) {
		web := newPullWeb(t)
		var stagedWhenAcknowledged bool
		var runtime string
		web.poll = func(w http.ResponseWriter, _ int) { credential(w, 7, codextest.Auth()) }
		web.ready = func(w http.ResponseWriter, _ int) {
			staged, _ := filepath.Glob(filepath.Join(runtime, "jb-session-*", "codex", "auth.json"))
			stagedWhenAcknowledged = len(staged) == 1
			fmt.Fprintf(w, "{\"run_id\":7,\"status\":\"ready\"}\n")
		}
		runtime = t.TempDir()
		s, err := session.Open(context.Background(), session.Options{RuntimeDir: runtime, Provider: staging{}, Executable: "/bin/echo", Auth: web.pull(20 * time.Second)})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if staged, _ := os.ReadFile(filepath.Join(s.Home, "auth.json")); string(staged) != string(codextest.Auth()) {
			t.Fatal("the pulled credential was not staged")
		}
		if !stagedWhenAcknowledged {
			t.Error("the worker acknowledged before it had staged the credential")
		}
	})

	for name, tc := range map[string]struct {
		poll, ready int
		reason      string
	}{
		"the pod was replaced (409)":         {http.StatusOK, http.StatusConflict, "no longer the Run's pod"},
		"the delivery was withdrawn (410)":   {http.StatusOK, http.StatusGone, "withdrawn before this worker acknowledged"},
		"the offer was already closed (410)": {http.StatusGone, 0, "already acknowledged or withdrawn"},
		"not an exact step Job pod (403)":    {http.StatusForbidden, 0, "not one (403)"},
		"the offer is another Run's (409)":   {http.StatusConflict, 0, "for another Run"},
	} {
		t.Run(name, func(t *testing.T) {
			web := newPullWeb(t)
			web.poll = func(w http.ResponseWriter, _ int) {
				if tc.poll != http.StatusOK {
					w.WriteHeader(tc.poll)
					return
				}
				credential(w, 7, codextest.Auth())
			}
			web.ready = func(w http.ResponseWriter, _ int) { w.WriteHeader(tc.ready) }
			s, runtime, err := open(t, web)
			if s != nil || !errors.Is(err, session.ErrCredentialHandoffRefused) || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("opened %v, %v", s, err)
			}
			empty(t, runtime)
		})
	}

	t.Run("a credential that is no subscription", func(t *testing.T) {
		web := newPullWeb(t)
		web.poll = func(w http.ResponseWriter, _ int) { credential(w, 7, []byte(`{"OPENAI_API_KEY":"k"}`)) }
		s, runtime, err := open(t, web)
		if s != nil || err == nil || !strings.HasPrefix(err.Error(), "valid Codex subscription auth.json required") {
			t.Fatalf("opened %v, %v", s, err)
		}
		if _, readies, _ := web.seen(); len(readies) != 0 {
			t.Error("a refused credential was acknowledged")
		}
		empty(t, runtime)
	})
}
