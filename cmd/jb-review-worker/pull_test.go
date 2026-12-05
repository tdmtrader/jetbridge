package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/concourse/concourse/agent/session/codextest"
)

// credentialWeb plays the web's Run credential routes for Run 7, and records
// each request as "<path> <token> <body>".
type credentialWeb struct {
	server *httptest.Server
	token  string
	mu     sync.Mutex
	asked  []string
}

func newCredentialWeb(t *testing.T) *credentialWeb {
	t.Helper()
	web := &credentialWeb{token: filepath.Join(t.TempDir(), "token")}
	if err := os.WriteFile(web.token, []byte("step-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const delivery = "000102030405060708090a0b0c0d0e0f"
	web.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		web.mu.Lock()
		web.asked = append(web.asked, fmt.Sprintf("%s %s %s", r.URL.Path, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), body))
		web.mu.Unlock()
		switch r.URL.Path {
		case "/runtime/v1/run-credential":
			fmt.Fprintf(w, `{"run_id":7,"delivery":%q,"credential":%q}`, delivery, base64.StdEncoding.EncodeToString(codextest.Auth()))
		case "/runtime/v1/run-credential/ready":
			fmt.Fprintf(w, "{\"run_id\":7,\"status\":\"ready\"}\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(web.server.Close)
	return web
}

func (w *credentialWeb) url() string { return w.server.URL + "/runtime/v1/run-credential" }

func (w *credentialWeb) requests() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.asked...)
}

// --auth-socket is one command line for both step runtimes. Where the
// runtime names a Run credential URL the worker pulls the credential from
// the web; where it does not, the worker listens on the socket as before.
func TestAuthSocketPullsWhereTheRuntimeNamesARunCredentialURL(t *testing.T) {
	runID := 7
	options := sessionOptions{authSocket: "/dev/shm/jb-review/auth.sock", runID: &runID, handoffTimeout: 10 * time.Second}

	t.Run("a URL and a token file: the credential is pulled", func(t *testing.T) {
		web := newCredentialWeb(t)
		t.Setenv(runCredentialURLEnv, web.url())
		t.Setenv(stepTokenFileEnv, web.token)
		auth, err := options.openAuth(context.Background(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer auth.Close()
		got, err := io.ReadAll(auth)
		if err != nil || !bytes.Equal(got, codextest.Auth()) {
			t.Fatalf("read %d bytes, %v", len(got), err)
		}
		if asked := web.requests(); len(asked) != 1 || asked[0] != `/runtime/v1/run-credential step-token {"run_id":7}` {
			t.Fatalf("the web was asked %q", asked)
		}
	})

	t.Run("no URL: the worker listens on its socket and asks the web nothing", func(t *testing.T) {
		web := newCredentialWeb(t)
		t.Setenv(runCredentialURLEnv, "")
		t.Setenv(stepTokenFileEnv, web.token)
		runtimeDir, socket := t.TempDir(), ""
		if runtime.GOOS == "linux" {
			shm, err := os.MkdirTemp("/dev/shm", "auth-socket-test-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(shm)
			if err := os.Chmod(shm, 0o700); err != nil {
				t.Fatal(err)
			}
			runtimeDir = shm
		}
		socket = filepath.Join(runtimeDir, "auth.sock")
		listening := options
		listening.authSocket = socket
		auth, err := listening.openAuth(context.Background(), runtimeDir)
		if runtime.GOOS == "linux" {
			if err != nil {
				t.Fatal(err)
			}
			defer auth.Close()
			if st, err := os.Stat(socket); err != nil || st.Mode()&os.ModeSocket == 0 {
				t.Fatalf("no socket at %s: %v", socket, err)
			}
		} else if err == nil {
			// Only Linux has the tmpfs the socket handoff requires; its
			// refusal elsewhere is still the socket handoff's.
			auth.Close()
			t.Fatal("a socket handoff opened without a memory-backed runtime")
		}
		if asked := web.requests(); len(asked) != 0 {
			t.Fatalf("the web was asked %q", asked)
		}
	})

	t.Run("a URL and no token file: refused, naming the variable", func(t *testing.T) {
		web := newCredentialWeb(t)
		t.Setenv(runCredentialURLEnv, web.url())
		t.Setenv(stepTokenFileEnv, "")
		auth, err := options.openAuth(context.Background(), t.TempDir())
		if err == nil {
			auth.Close()
			t.Fatal("a pull opened with no token file")
		}
		if !strings.Contains(err.Error(), stepTokenFileEnv) {
			t.Errorf("the refusal does not name %s: %v", stepTokenFileEnv, err)
		}
		if asked := web.requests(); len(asked) != 0 {
			t.Fatalf("the web was asked %q", asked)
		}
	})

	t.Run("a URL and no Run ID: refused", func(t *testing.T) {
		web := newCredentialWeb(t)
		t.Setenv(runCredentialURLEnv, web.url())
		t.Setenv(stepTokenFileEnv, web.token)
		local := options
		local.runID = nil
		if auth, err := local.openAuth(context.Background(), t.TempDir()); err == nil {
			auth.Close()
			t.Fatal("a pull opened for no Run")
		}
	})
}

// The variables are the runtime's to set and are named in the wire golden
// the web's side is tested against too.
func TestTheWorkerReadsTheVariablesTheRuntimeSets(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "agent", "session", "testdata", "run-credential-pull.json"))
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		URLEnv       string `json:"url_env"`
		TokenFileEnv string `json:"token_file_env"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	if golden.URLEnv != runCredentialURLEnv || golden.TokenFileEnv != stepTokenFileEnv {
		t.Fatalf("the worker reads %s and %s; the runtime sets %s and %s", runCredentialURLEnv, stepTokenFileEnv, golden.URLEnv, golden.TokenFileEnv)
	}
}

// workerIn runs the built worker with extra environment.
func workerIn(t *testing.T, env []string, stdin []byte, args ...string) (string, int) {
	t.Helper()
	c := exec.Command(codextest.Worker(t), args...)
	c.Env = append(os.Environ(), env...)
	c.Stdin = bytes.NewReader(stdin)
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	err := c.Run()
	if exit, ok := err.(*exec.ExitError); ok {
		return out.String(), exit.ExitCode()
	}
	if err != nil {
		t.Fatal(err)
	}
	return out.String(), 0
}

// auth-handoff is the helper the web execs in a pause pod. It is the socket
// transport's sender whatever the environment says: it never asks the web.
func TestAuthHandoffIgnoresTheRunCredentialURL(t *testing.T) {
	web := newCredentialWeb(t)
	dir, err := os.MkdirTemp("/tmp", "handoff-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	out, exit := workerIn(t, []string{runCredentialURLEnv + "=" + web.url(), stepTokenFileEnv + "=" + web.token}, codextest.Auth(),
		"auth-handoff", "--socket", filepath.Join(dir, "auth.sock"), "--run-id", "7", "--timeout", "300ms")
	if exit == 0 || !strings.Contains(out, "credential handoff timed out") {
		t.Fatalf("exit %d, want the socket sender's timeout:\n%s", exit, out)
	}
	if strings.Contains(out, codextest.Secret) {
		t.Fatalf("the credential was printed:\n%s", out)
	}
	if asked := web.requests(); len(asked) != 0 {
		t.Fatalf("the helper asked the web %q", asked)
	}
}

// On Linux, the worker's whole path under the job step runtime: the built
// executable with the gate's command line and the runtime's two variables
// pulls the credential, reviews with the pinned Codex against a scripted
// model, acknowledges only once staged, and publishes a report. Nothing
// printed or published holds the credential.
func TestAuthSocketRunsAReviewOnAPulledCredential(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("a credential-bearing session needs a tmpfs, which only the Linux worker has; the switch itself is tested everywhere")
	}
	shm, err := os.MkdirTemp("/dev/shm", "auth-pull-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(shm)
	runtimeDir := filepath.Join(shm, "runtime")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	web := newCredentialWeb(t)
	bundle := captured(t)
	assessment := `{"summary":"Inspected the change.","complete":true,"reviewed_files":["parser.go"],"limitations":[],"findings":[]}`
	model := codextest.NewModel(t, codextest.Steps(codextest.Say(assessment))...)
	output := filepath.Join(t.TempDir(), "report")
	socket := filepath.Join(runtimeDir, "auth.sock")
	out, exit := workerIn(t, []string{runCredentialURLEnv + "=" + web.url(), stepTokenFileEnv + "=" + web.token}, nil,
		"--input", bundle, "--output", output, "--runtime-dir", runtimeDir, "--codex", codextest.Launcher(t, model),
		"--model", "gpt-5.5", "--auth-socket", socket, "--handoff-timeout", "30s", "--run-id", "7", "--timeout", "1m")
	if exit != 0 {
		t.Fatalf("exit %d:\n%s", exit, out)
	}
	if strings.Contains(out, codextest.Secret) {
		t.Fatalf("the credential was printed:\n%s", out)
	}
	asked := web.requests()
	if len(asked) != 2 || asked[0] != `/runtime/v1/run-credential step-token {"run_id":7}` ||
		asked[1] != `/runtime/v1/run-credential/ready step-token {"run_id":7,"delivery":"000102030405060708090a0b0c0d0e0f"}` {
		t.Fatalf("the web was asked %q", asked)
	}
	if _, err := os.Lstat(socket); !os.IsNotExist(err) {
		t.Fatalf("a pulling worker made a socket: %v", err)
	}
	if entries, _ := os.ReadDir(runtimeDir); len(entries) != 0 {
		t.Fatalf("the session survived: %v", entries)
	}
	for _, name := range []string{"review.json", "review.md"} {
		b, err := os.ReadFile(filepath.Join(output, name))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(codextest.Secret)) {
			t.Fatalf("the credential reached %s", name)
		}
	}
}

// The runtime and the worker share no code: the names of the variables the
// runtime sets on an exact task are held, on both sides, to the wire golden.
func TestTheWorkerReadsTheVariablesTheWireGoldenNames(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "agent", "session", "testdata", "run-credential-pull.json"))
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		URLEnv       string `json:"url_env"`
		TokenFileEnv string `json:"token_file_env"`
		CAFileEnv    string `json:"ca_file_env"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	if golden.URLEnv != runCredentialURLEnv || golden.TokenFileEnv != stepTokenFileEnv || golden.CAFileEnv != stepCAFileEnv {
		t.Errorf("the golden names %q, %q and %q; the worker reads %q, %q and %q",
			golden.URLEnv, golden.TokenFileEnv, golden.CAFileEnv, runCredentialURLEnv, stepTokenFileEnv, stepCAFileEnv)
	}
}

// Over https the worker verifies the web against the file JETBRIDGE_STEP_CA_FILE
// names, and against nothing else: without it the same web is not trusted.
func TestAuthSocketVerifiesTheWebAgainstTheNamedTrustAnchorFile(t *testing.T) {
	runID := 7
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("step-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	web := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"run_id":7,"delivery":"000102030405060708090a0b0c0d0e0f","credential":%q}`, base64.StdEncoding.EncodeToString(codextest.Auth()))
	}))
	t.Cleanup(web.Close)
	anchor := filepath.Join(t.TempDir(), "step-ca.pem")
	if err := os.WriteFile(anchor, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: web.Certificate().Raw}), 0o444); err != nil {
		t.Fatal(err)
	}
	t.Setenv(runCredentialURLEnv, web.URL+"/runtime/v1/run-credential")
	t.Setenv(stepTokenFileEnv, token)

	t.Setenv(stepCAFileEnv, anchor)
	options := sessionOptions{authSocket: "/dev/shm/jb-review/auth.sock", runID: &runID, handoffTimeout: 10 * time.Second}
	auth, err := options.openAuth(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(auth)
	auth.Close()
	if err != nil || !bytes.Equal(got, codextest.Auth()) {
		t.Fatalf("with the trust anchor named: read %d bytes, %v", len(got), err)
	}

	t.Setenv(stepCAFileEnv, "")
	options.handoffTimeout = time.Second
	auth, err = options.openAuth(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer auth.Close()
	if _, err := io.ReadAll(auth); err == nil || !strings.Contains(err.Error(), "x509: ") {
		t.Fatalf("with no trust anchor named the web was trusted, or refused for another reason: %v", err)
	}
}
