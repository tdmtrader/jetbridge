package launcher

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// helperEnv marks a re-exec of the test binary that should behave as the
// launcher itself, for the tests that must send it real signals.
const helperEnv = "JB_LAUNCHER_HELPER_PROCESS"

func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) == "1" {
		os.Exit(Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	retryBase = time.Millisecond
	retryCap = 5 * time.Millisecond
	os.Exit(m.Run())
}

// runLauncher runs the in-process launcher with buffered stdout/stderr and a
// termination message in a temp dir, returning the code, outputs and message path.
func runLauncher(t *testing.T, args ...string) (code int, stdout, stderr string, termPath string) {
	t.Helper()
	dir := t.TempDir()
	termPath = filepath.Join(dir, "term")
	// Files, as cmd/jb-launcher passes: the command writes to them directly.
	// A bytes.Buffer would be copied by a goroutine only exec.Cmd.Wait
	// collects, and the launcher reaps with wait4 instead, so the output
	// could still be in flight when Run returns.
	out, errb := tempFile(t, dir, "stdout"), tempFile(t, dir, "stderr")
	full := append([]string{"--termination-message", termPath}, args...)
	code = Run(full, nil, out, errb)
	return code, readOutput(t, out), readOutput(t, errb), termPath
}

func tempFile(t *testing.T, dir, name string) *os.File {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func readOutput(t *testing.T, f *os.File) string {
	t.Helper()
	raw, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func readTermination(t *testing.T, path string) terminationMessage {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading termination message: %v", err)
	}
	if !bytes.HasSuffix(raw, []byte("\n")) || bytes.Count(raw, []byte("\n")) != 1 {
		t.Fatalf("termination message is not one line: %q", raw)
	}
	var msg terminationMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatalf("termination message %q: %v", raw, err)
	}
	return msg
}

func TestExitCodes(t *testing.T) {
	notExec := filepath.Join(t.TempDir(), "not-executable")
	if err := os.WriteFile(notExec, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		args    []string
		want    int
		errText string
	}{
		{"zero", []string{"--", "true"}, 0, ""},
		{"propagates child exit", []string{"--", "sh", "-c", "exit 7"}, 7, ""},
		{"died by signal", []string{"--", "sh", "-c", "kill -9 $$"}, 128 + 9, ""},
		{"no command", []string{}, 125, "no command given"},
		{"only separator", []string{"--"}, 125, "usage:"},
		{"not found", []string{"--", "jb-launcher-no-such-command-xyz"}, 127, "starting"},
		{"not found by path", []string{"--", "/nonexistent/dir/cmd"}, 127, "starting"},
		{"not executable", []string{"--", notExec}, 126, "starting"},
		{"missing token file", []string{"--envelope-url", "http://127.0.0.1:1/", "--token-file", "/nonexistent/token", "--", "true"}, 125, "reading token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr, _ := runLauncher(t, tc.args...)
			if code != tc.want {
				t.Fatalf("exit = %d, want %d (stderr %q)", code, tc.want, stderr)
			}
			if tc.errText != "" && !strings.Contains(stderr, tc.errText) {
				t.Fatalf("stderr %q does not contain %q", stderr, tc.errText)
			}
			if tc.errText != "" && tc.name != "only separator" && !strings.Contains(stderr, "jb-launcher: ") {
				t.Fatalf("stderr %q lacks the jb-launcher: prefix", stderr)
			}
		})
	}
}

func TestTerminationMessage(t *testing.T) {
	before := time.Now().Add(-time.Second)
	code, _, _, termPath := runLauncher(t, "--", "sh", "-c", "exit 3")
	if code != 3 {
		t.Fatalf("exit = %d, want 3", code)
	}
	msg := readTermination(t, termPath)
	if msg.Exit != 3 || msg.StdoutBytes != 0 {
		t.Fatalf("message = %+v", msg)
	}
	if msg.StartedAt.Before(before) || msg.FinishedAt.Before(msg.StartedAt) {
		t.Fatalf("timestamps out of order: %+v", msg)
	}

	t.Run("unwritable path does not fail the step", func(t *testing.T) {
		var out, errb bytes.Buffer
		code := Run([]string{"--termination-message", "/nonexistent/dir/term", "--", "sh", "-c", "exit 4"}, nil, &out, &errb)
		if code != 4 {
			t.Fatalf("exit = %d, want 4 (stderr %q)", code, errb.String())
		}
	})
}

// A command that cannot be started did not run, and the launcher says so in
// its termination message with the exit it returns, so the web can close an
// exact execution on it. A launcher with no envelope to fetch that fails
// before that point (125: bad usage) leaves no message. One that has an
// envelope to fetch and never received it says so instead
// (TestTerminationMessageForAnEnvelopeNeverReceived).
func TestTerminationMessageForAStartFailure(t *testing.T) {
	notExec := filepath.Join(t.TempDir(), "not-executable")
	if err := os.WriteFile(notExec, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"not found", []string{"--", "jb-launcher-no-such-command-xyz"}, 127},
		{"not executable", []string{"--", notExec}, 126},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := time.Now().Add(-time.Second)
			code, _, _, termPath := runLauncher(t, tc.args...)
			if code != tc.want {
				t.Fatalf("exit = %d, want %d", code, tc.want)
			}
			msg := readTermination(t, termPath)
			if msg.Exit != tc.want || msg.StdoutBytes != 0 {
				t.Fatalf("message = %+v, want exit %d", msg, tc.want)
			}
			if msg.StartedAt.Before(before) || msg.FinishedAt.Before(msg.StartedAt) {
				t.Fatalf("timestamps out of order: %+v", msg)
			}
		})
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"no command", []string{}},
	} {
		t.Run(tc.name+" leaves no message", func(t *testing.T) {
			code, _, _, termPath := runLauncher(t, tc.args...)
			if code != 125 {
				t.Fatalf("exit = %d, want 125", code)
			}
			if _, err := os.Stat(termPath); !os.IsNotExist(err) {
				t.Fatalf("a termination message was written for a launcher failure: %v", err)
			}
		})
	}
}

// A launcher sent for an envelope that exits without one -- it gave up
// retrying, the web refused it, it could not even ask, or the pod was
// stopped while it asked -- leaves a record saying the envelope was never
// received, with the code it exits with. The web may have recorded the start
// and never served it; the record is what lets it close that start as
// stopped, since the command provably never ran.
func TestTerminationMessageForAnEnvelopeNeverReceived(t *testing.T) {
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "the exact step job is over", http.StatusConflict)
	}))
	t.Cleanup(refusing.Close)
	// A 200 whose body ends partway through the envelope.
	truncated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "64")
		_, _ = w.Write([]byte(`{"stdin":"aGVsbG8`))
	}))
	t.Cleanup(truncated.Close)
	gone := httptest.NewServer(http.NotFoundHandler())
	goneURL := gone.URL
	gone.Close()

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"it gave up retrying", []string{"--envelope-url", goneURL, "--envelope-timeout", "60ms", "--token-file", writeToken(t, "tok"), "--", "sh", "-c", "echo ran"}},
		{"the web refused it", []string{"--envelope-url", refusing.URL, "--token-file", writeToken(t, "tok"), "--", "sh", "-c", "echo ran"}},
		{"it had no token to ask with", []string{"--envelope-url", refusing.URL, "--token-file", "/nonexistent/token", "--", "sh", "-c", "echo ran"}},
		{"it had no CA to ask with", []string{"--envelope-url", "https://127.0.0.1:1/runtime/v1/step-envelope", "--ca-file", "/nonexistent/ca.pem", "--token-file", writeToken(t, "tok"), "--", "sh", "-c", "echo ran"}},
		{"it was given a CA for a URL that is not https", []string{"--envelope-url", refusing.URL, "--ca-file", "/nonexistent/ca.pem", "--token-file", writeToken(t, "tok"), "--", "sh", "-c", "echo ran"}},
		{"it had no command to run", []string{"--envelope-url", refusing.URL, "--token-file", writeToken(t, "tok")}},
		{"every answer was cut short", []string{"--envelope-url", truncated.URL, "--envelope-timeout", "60ms", "--token-file", writeToken(t, "tok"), "--", "sh", "-c", "echo ran"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := time.Now().Add(-time.Second)
			code, stdout, stderr, termPath := runLauncher(t, tc.args...)
			if code != 125 {
				t.Fatalf("exit = %d, want 125 (stderr %q)", code, stderr)
			}
			if stdout != "" {
				t.Fatalf("the command ran without its envelope: stdout %q", stdout)
			}
			msg := readTermination(t, termPath)
			if msg.Exit != 125 || !msg.EnvelopeNeverReceived || msg.StdoutBytes != 0 {
				t.Fatalf("message = %+v, want exit 125 and the envelope never received", msg)
			}
			if msg.StartedAt.Before(before) || msg.FinishedAt.Before(msg.StartedAt) {
				t.Fatalf("timestamps out of order: %+v", msg)
			}
		})
	}

	t.Run("a received envelope is not reported as never received", func(t *testing.T) {
		srv, _ := envelopeServer(t, "tok", "")
		code, _, stderr, termPath := runLauncher(t,
			"--envelope-url", srv.URL, "--token-file", writeToken(t, "tok"), "--", "sh", "-c", "exit 4")
		if code != 4 {
			t.Fatalf("exit = %d, want 4 (stderr %q)", code, stderr)
		}
		raw, err := os.ReadFile(termPath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "envelope_never_received") {
			t.Fatalf("the command's own record carries the never-received field: %s", raw)
		}
	})
}

// The pod's termination signal can arrive while the launcher is still
// asking for its envelope: a stop cut the pod's deadline, or the pod is
// being deleted. The launcher stops asking, runs nothing, and exits as a
// command ended by that signal would, with the never-received record.
func TestASignalDuringTheEnvelopeFetchEndsItWithTheNeverReceivedRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGTERM on windows")
	}
	asked, release := make(chan struct{}, 16), make(chan struct{})
	hanging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(hanging.Close)
	t.Cleanup(func() { close(release) })
	dir := t.TempDir()
	termPath := filepath.Join(dir, "term")
	ran := filepath.Join(dir, "ran")
	cmd := startHelper(t,
		"--termination-message", termPath,
		"--envelope-url", hanging.URL,
		"--token-file", writeToken(t, "tok"),
		"--", "touch", ran)
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the launcher never asked for its envelope")
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := waitExit(t, cmd, 5*time.Second); code != 128+int(syscall.SIGTERM) {
		t.Fatalf("launcher exit = %d, want %d", code, 128+int(syscall.SIGTERM))
	}
	msg := readTermination(t, termPath)
	if msg.Exit != 128+int(syscall.SIGTERM) || !msg.EnvelopeNeverReceived {
		t.Fatalf("message = %+v, want exit 143 and the envelope never received", msg)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatalf("the command ran after the signal: %v", err)
	}
}

// A signal that arrives before the fetch has begun -- while the launcher
// reads its token -- ends it there: the fetch is never made, and the
// launcher leaves the never-received record. The token file is a FIFO, so
// the launcher is held in its read (past installing its handler) until the
// test writes it, after the signal.
func TestASignalBeforeTheEnvelopeFetchEndsItWithTheNeverReceivedRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGTERM or FIFOs on windows")
	}
	var asked atomic.Int32
	release := make(chan struct{})
	hanging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(hanging.Close)
	t.Cleanup(func() { close(release) })
	dir := t.TempDir()
	termPath := filepath.Join(dir, "term")
	ran := filepath.Join(dir, "ran")
	token := filepath.Join(dir, "token")
	if err := syscall.Mkfifo(token, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := startHelper(t,
		"--termination-message", termPath,
		"--envelope-url", hanging.URL,
		"--token-file", token,
		"--", "touch", ran)

	// Opening the FIFO for writing returns once the launcher has opened it
	// to read its token.
	opened := make(chan *os.File, 1)
	go func() {
		f, err := os.OpenFile(token, os.O_WRONLY, 0)
		if err != nil {
			t.Error(err)
			close(opened)
			return
		}
		opened <- f
	}()
	var writer *os.File
	select {
	case writer = <-opened:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the launcher never read its token")
	}
	if writer == nil {
		t.FailNow()
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// Let the signal land before the read can return.
	time.Sleep(200 * time.Millisecond)
	_, _ = writer.WriteString("tok\n")
	_ = writer.Close()

	if code := waitExit(t, cmd, 5*time.Second); code != 128+int(syscall.SIGTERM) {
		t.Fatalf("launcher exit = %d, want %d", code, 128+int(syscall.SIGTERM))
	}
	msg := readTermination(t, termPath)
	if msg.Exit != 128+int(syscall.SIGTERM) || !msg.EnvelopeNeverReceived {
		t.Fatalf("message = %+v, want exit 143 and the envelope never received", msg)
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("the launcher asked for its envelope %d time(s) after the signal", n)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatalf("the command ran after the signal: %v", err)
	}
}

// A signal while the launcher waits out its backoff between two attempts
// ends the wait: it does not ask again, and leaves the never-received record.
// The helper runs with the production backoff (a second), so the signal sent
// once the first 503 is answered lands in that sleep.
func TestASignalDuringTheFetchBackoffEndsItWithTheNeverReceivedRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGTERM on windows")
	}
	answered := make(chan struct{}, 16)
	var asked atomic.Int32
	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		answered <- struct{}{}
	}))
	t.Cleanup(busy.Close)
	dir := t.TempDir()
	termPath := filepath.Join(dir, "term")
	ran := filepath.Join(dir, "ran")
	cmd := startHelper(t,
		"--termination-message", termPath,
		"--envelope-url", busy.URL,
		"--token-file", writeToken(t, "tok"),
		"--", "touch", ran)
	select {
	case <-answered:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the launcher never asked for its envelope")
	}
	time.Sleep(100 * time.Millisecond)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := waitExit(t, cmd, 5*time.Second); code != 128+int(syscall.SIGTERM) {
		t.Fatalf("launcher exit = %d, want %d", code, 128+int(syscall.SIGTERM))
	}
	msg := readTermination(t, termPath)
	if msg.Exit != 128+int(syscall.SIGTERM) || !msg.EnvelopeNeverReceived {
		t.Fatalf("message = %+v, want exit 143 and the envelope never received", msg)
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("the launcher asked %d times, want once: the signal did not end its backoff", n)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatalf("the command ran after the signal: %v", err)
	}
}

// Once the envelope is received the command runs, and a signal is the
// command's: it is forwarded to its group, and the record is the command's
// own exit, not a never-received one.
func TestASignalAfterTheEnvelopeIsForwardedToTheCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGTERM on windows")
	}
	srv, _ := envelopeServer(t, "tok", "")
	dir := t.TempDir()
	termPath := filepath.Join(dir, "term")
	ready := filepath.Join(dir, "ready")
	cmd := startHelper(t,
		"--termination-message", termPath,
		"--envelope-url", srv.URL,
		"--token-file", writeToken(t, "tok"),
		"--kill-grace", "10s",
		"--", "sh", "-c", `trap "exit 3" TERM; touch "$0"; sleep 30 & wait`, ready)
	waitForFile(t, ready)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := waitExit(t, cmd, 5*time.Second); code != 3 {
		t.Fatalf("launcher exit = %d, want 3 (the command's trap)", code)
	}
	if msg := readTermination(t, termPath); msg.Exit != 3 || msg.EnvelopeNeverReceived {
		t.Fatalf("message = %+v, want the command's exit 3 and no never-received mark", msg)
	}
}

// A signal racing the envelope's arrival: the server answers 200 and then
// signals the launcher, so the signal lands as the fetch completes, on
// either side of it. Whichever side, the record is the truth: a
// never-received record means the command did not run, and a command that
// ran was handed the signal and recorded its own exit.
func TestASignalRacingTheEnvelopeLeavesATruthfulRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGTERM on windows")
	}
	for i := range 5 {
		t.Run(fmt.Sprintf("attempt %d", i), func(t *testing.T) {
			dir := t.TempDir()
			termPath := filepath.Join(dir, "term")
			ran := filepath.Join(dir, "ran")
			var launcher atomic.Pointer[os.Process]
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(envelope{})
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				if p := launcher.Load(); p != nil {
					_ = p.Signal(syscall.SIGTERM)
				}
			}))
			t.Cleanup(srv.Close)
			cmd := startHelper(t,
				"--termination-message", termPath,
				"--envelope-url", srv.URL,
				"--token-file", writeToken(t, "tok"),
				"--kill-grace", "2s",
				"--", "sh", "-c", `trap "exit 3" TERM; touch "$0"; sleep 30 & wait`, ran)
			launcher.Store(cmd.Process)
			code := waitExit(t, cmd, 20*time.Second)
			msg := readTermination(t, termPath)
			_, statErr := os.Stat(ran)
			commandRan := statErr == nil
			switch {
			case msg.EnvelopeNeverReceived:
				if commandRan || code != 128+int(syscall.SIGTERM) || msg.Exit != code {
					t.Fatalf("never-received record %+v, exit %d, command ran %v", msg, code, commandRan)
				}
			default:
				// The command was started. The signal reached it, before or
				// after its trap was set, or it was relayed to the command's
				// process group before the command was there to take it, and
				// the launcher killed the group once the grace had passed.
				// That last one takes the whole grace, so the grace is short
				// and the wait is well past it.
				switch code {
				case 3, 128 + int(syscall.SIGTERM), 128 + int(syscall.SIGKILL):
				default:
					t.Fatalf("command's record %+v, exit %d", msg, code)
				}
				if msg.Exit != code {
					t.Fatalf("command's record %+v, exit %d", msg, code)
				}
			}
		})
	}
}

// Once the envelope is served the web has recorded the command's start, so
// a launcher that then cannot set the command up -- its stdin staged, its
// stdout file opened -- says so in its record: the command did not run, and
// an exact execution can be closed on that rather than left unresolved.
func TestTerminationMessageForASetupFailureAfterTheEnvelope(t *testing.T) {
	t.Run("stdin cannot be staged", func(t *testing.T) {
		srv, _ := envelopeServer(t, "tok", "request\n")
		t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "absent"))
		code, _, stderr, termPath := runLauncher(t,
			"--envelope-url", srv.URL, "--token-file", writeToken(t, "tok"), "--", "cat")
		if code != 125 || !strings.Contains(stderr, "staging stdin") {
			t.Fatalf("exit = %d, stderr %q; want 125 staging stdin", code, stderr)
		}
		if msg := readTermination(t, termPath); msg.Exit != 125 {
			t.Fatalf("message = %+v, want exit 125", msg)
		}
	})
	t.Run("the stdout file cannot be opened", func(t *testing.T) {
		code, _, stderr, termPath := runLauncher(t,
			"--stdout-file", filepath.Join(t.TempDir(), "absent", "stdout"), "--", "true")
		if code != 125 || !strings.Contains(stderr, "opening stdout file") {
			t.Fatalf("exit = %d, stderr %q; want 125 opening stdout file", code, stderr)
		}
		if msg := readTermination(t, termPath); msg.Exit != 125 {
			t.Fatalf("message = %+v, want exit 125", msg)
		}
	})
}

func TestStdoutFile(t *testing.T) {
	outPath := filepath.Join(t.TempDir(), "stdout")
	if err := os.WriteFile(outPath, []byte("stale content that must be truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr, termPath := runLauncher(t, "--stdout-file", outPath, "--", "sh", "-c", "echo hello; echo oops >&2")
	if code != 0 {
		t.Fatalf("exit = %d (stderr %q)", code, stderr)
	}
	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello\n" {
		t.Fatalf("stdout file = %q", got)
	}
	if stdout != "" {
		t.Fatalf("launcher stdout should be empty, got %q", stdout)
	}
	if stderr != "oops\n" {
		t.Fatalf("stderr should still inherit, got %q", stderr)
	}
	if msg := readTermination(t, termPath); msg.StdoutBytes != 6 {
		t.Fatalf("stdout_bytes = %d, want 6", msg.StdoutBytes)
	}
	// outPath pre-existed with 0600 and O_CREATE does not chmod, so the
	// 0644 claim is checked on a freshly created file.
	fresh := filepath.Join(t.TempDir(), "fresh")
	if code, _, stderr, _ := runLauncher(t, "--stdout-file", fresh, "--", "true"); code != 0 {
		t.Fatalf("exit = %d (stderr %q)", code, stderr)
	}
	if st, err := os.Stat(fresh); err != nil || st.Mode().Perm()&0o644 != 0o644 {
		t.Fatalf("fresh stdout file mode = %v, err %v", st.Mode().Perm(), err)
	}
}

// envelopeServer serves the step envelope, checking the request shape, and
// answering with the given status sequence before the final 200.
func envelopeServer(t *testing.T, token, stdin string, failFirst ...int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1))
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			t.Errorf("Authorization = %q", got)
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q", got)
		}
		body, _ := readAll(r)
		if body != "{}" {
			t.Errorf("body = %q", body)
		}
		if n <= len(failFirst) {
			http.Error(w, "flaky", failFirst[n-1])
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(envelope{Stdin: base64.StdEncoding.EncodeToString([]byte(stdin))})
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, &calls
}

func readAll(r *http.Request) (string, error) {
	var b bytes.Buffer
	_, err := b.ReadFrom(r.Body)
	return b.String(), err
}

func writeToken(t *testing.T, token string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestStdinFromEnvelope(t *testing.T) {
	srv, calls := envelopeServer(t, "secret-token", "from the envelope\n")
	code, stdout, stderr, _ := runLauncher(t,
		"--envelope-url", srv.URL+"/envelope",
		"--token-file", writeToken(t, "secret-token"),
		"--", "cat")
	if code != 0 {
		t.Fatalf("exit = %d (stderr %q)", code, stderr)
	}
	if stdout != "from the envelope\n" {
		t.Fatalf("stdout = %q", stdout)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d", calls.Load())
	}
}

func TestEmptyEnvelopeStdinIsDevNull(t *testing.T) {
	srv, _ := envelopeServer(t, "tok", "")
	code, stdout, stderr, _ := runLauncher(t,
		"--envelope-url", srv.URL,
		"--token-file", writeToken(t, "tok"),
		"--", "cat")
	if code != 0 || stdout != "" {
		t.Fatalf("exit = %d stdout = %q stderr = %q", code, stdout, stderr)
	}
}

func TestEnvelope5xxThen200Retries(t *testing.T) {
	srv, calls := envelopeServer(t, "tok", "eventually\n", 503, 500)
	code, stdout, stderr, _ := runLauncher(t,
		"--envelope-url", srv.URL,
		"--token-file", writeToken(t, "tok"),
		"--", "cat")
	if code != 0 {
		t.Fatalf("exit = %d (stderr %q)", code, stderr)
	}
	if stdout != "eventually\n" {
		t.Fatalf("stdout = %q", stdout)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
}

// An answer that breaks off on its way is a lost response like one that never
// began, and the web hands the same pod its envelope again. The command starts
// once, on the whole of it.
func TestAnEnvelopeThatBreaksOffIsAskedForAgain(t *testing.T) {
	whole, err := json.Marshal(envelope{Stdin: base64.StdEncoding.EncodeToString([]byte("from the envelope\n"))})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(whole)))
		if calls.Add(1) == 1 {
			_, _ = w.Write(whole[:len(whole)/2])
			return
		}
		_, _ = w.Write(whole)
	}))
	t.Cleanup(srv.Close)
	starts := filepath.Join(t.TempDir(), "starts")
	code, stdout, stderr, _ := runLauncher(t, "--envelope-url", srv.URL, "--token-file", writeToken(t, "tok"),
		"--", "sh", "-c", `echo start >> "$0"; cat`, starts)
	if code != 0 || stdout != "from the envelope\n" {
		t.Fatalf("exit = %d stdout = %q stderr = %q, want the command run on the whole envelope", code, stdout, stderr)
	}
	if calls.Load() != 2 {
		t.Errorf("calls = %d, want 2", calls.Load())
	}
	if raw, err := os.ReadFile(starts); err != nil || string(raw) != "start\n" {
		t.Errorf("the command started %q (%v), want once", raw, err)
	}
}

// An answer that arrived whole and is no envelope is what the web said:
// asking again gets the same.
func TestAWholeAnswerThatIsNoEnvelopeIsFatal(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"stdin":`))
	}))
	t.Cleanup(srv.Close)
	code, _, stderr, _ := runLauncher(t, "--envelope-url", srv.URL, "--token-file", writeToken(t, "tok"), "--", "true")
	if code != 125 || !strings.Contains(stderr, "decoding envelope") {
		t.Errorf("exit = %d stderr = %q, want 125 and the decoding failure", code, stderr)
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1", calls.Load())
	}
}

// The web holds a request for up to a minute from the moment its handler
// starts (stepPodRequestBudget, atc/worker/jetbridge). A client that gave up
// sooner would leave an answer the web is still about to give.
func TestAnEnvelopeAttemptOutlastsTheWebsBudgetForIt(t *testing.T) {
	client, err := newHTTPClient("http://web", "")
	if err != nil {
		t.Fatal(err)
	}
	if client.Timeout <= time.Minute {
		t.Errorf("an attempt gives up after %s, within the minute the web has to answer it", client.Timeout)
	}
}

func TestEnvelope4xxIsFatal(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "build is gone", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	code, stdout, stderr, _ := runLauncher(t,
		"--envelope-url", srv.URL,
		"--token-file", writeToken(t, "tok"),
		"--", "sh", "-c", "echo ran")
	if code != 125 {
		t.Fatalf("exit = %d, want 125 (stderr %q)", code, stderr)
	}
	if stdout != "" {
		t.Fatalf("the command must not run after a fatal fetch, stdout = %q", stdout)
	}
	if !strings.Contains(stderr, "403") || !strings.Contains(stderr, "build is gone") {
		t.Fatalf("stderr = %q", stderr)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
}

// rotatingEnvelopeServer answers its first request with status, having first
// replaced the token file with "rotated" as the kubelet does, and serves the
// envelope to any later request. It records the token of each request.
func rotatingEnvelopeServer(t *testing.T, tokenFile string, status int, rotate bool) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokens = append(tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		first := len(tokens) == 1
		mu.Unlock()
		if first {
			if rotate {
				next := tokenFile + ".next"
				if err := os.WriteFile(next, []byte("rotated\n"), 0o600); err != nil {
					t.Error(err)
				}
				if err := os.Rename(next, tokenFile); err != nil {
					t.Error(err)
				}
			}
			http.Error(w, "not this time", status)
			return
		}
		_ = json.NewEncoder(w).Encode(envelope{Stdin: base64.StdEncoding.EncodeToString([]byte("from the envelope\n"))})
	}))
	t.Cleanup(srv.Close)
	return srv, &tokens
}

// The kubelet rotates the token file, and a fetch may go on for as long as a
// token lives. Every attempt presents the token as the file holds it then.
func TestEveryEnvelopeAttemptPresentsTheTokenAsItIsNow(t *testing.T) {
	token := writeToken(t, "first")
	srv, tokens := rotatingEnvelopeServer(t, token, http.StatusServiceUnavailable, true)
	code, stdout, stderr, _ := runLauncher(t, "--envelope-url", srv.URL, "--token-file", token, "--", "cat")
	if code != 0 || stdout != "from the envelope\n" {
		t.Fatalf("exit = %d stdout = %q stderr = %q", code, stdout, stderr)
	}
	if len(*tokens) != 2 || (*tokens)[0] != "first" || (*tokens)[1] != "rotated" {
		t.Fatalf("presented %q; the retry must present the rotated token", *tokens)
	}
}

// A 401 for a token that was rotated under the request is tried again with
// the new one. A 401 for the token the file still holds is final.
func TestEnvelope401IsRetriedOnlyWithARotatedToken(t *testing.T) {
	token := writeToken(t, "first")
	srv, tokens := rotatingEnvelopeServer(t, token, http.StatusUnauthorized, true)
	code, stdout, stderr, _ := runLauncher(t, "--envelope-url", srv.URL, "--token-file", token, "--", "cat")
	if code != 0 || stdout != "from the envelope\n" {
		t.Fatalf("exit = %d stdout = %q stderr = %q", code, stdout, stderr)
	}
	if len(*tokens) != 2 || (*tokens)[1] != "rotated" {
		t.Fatalf("presented %q", *tokens)
	}

	token = writeToken(t, "first")
	srv, tokens = rotatingEnvelopeServer(t, token, http.StatusUnauthorized, false)
	code, stdout, stderr, _ = runLauncher(t, "--envelope-url", srv.URL, "--token-file", token, "--", "sh", "-c", "echo ran")
	if code != 125 || stdout != "" {
		t.Fatalf("exit = %d, want 125; stdout = %q stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "401") || !strings.Contains(stderr, "not this time") {
		t.Fatalf("stderr = %q", stderr)
	}
	if len(*tokens) != 1 {
		t.Fatalf("presented %q; a refused token that was not rotated is final", *tokens)
	}
}

// A token file that cannot be read for a retry fails the fetch, and says it
// was the fetch that failed.
func TestATokenThatCannotBeReadAgainFailsTheEnvelopeFetchByName(t *testing.T) {
	token := writeToken(t, "first")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := os.Remove(token); err != nil {
			t.Error(err)
		}
		http.Error(w, "not this replica", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	code, stdout, stderr, _ := runLauncher(t, "--envelope-url", srv.URL, "--token-file", token, "--", "sh", "-c", "echo ran")
	if code != 125 || stdout != "" {
		t.Fatalf("exit = %d, want 125; stdout = %q stderr = %q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "fetching step envelope: reading token: ") {
		t.Fatalf("stderr = %q; the failure must name the envelope fetch", stderr)
	}
}

// The launcher's environment is the step's, which the step's author sets. A
// proxy named there is not used: the token and the envelope go to the web
// alone. Go exempts loopback from the environment's proxies, and reads them
// once per process, so a request to a test server cannot show this; the
// transport itself is read.
func TestTheEnvelopeFetchTakesNoProxyFromTheEnvironment(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.invalid:3128")
	t.Setenv("HTTPS_PROXY", "http://proxy.invalid:3128")
	client, err := newHTTPClient("http://web.ci.svc:8080/runtime/v1/step-envelope", "")
	if err != nil {
		t.Fatal(err)
	}
	transport := client.Transport.(*http.Transport)
	if transport.Proxy != nil {
		t.Error("the transport has a proxy function")
	}
	if !transport.DisableKeepAlives {
		t.Error("the transport keeps connections alive")
	}
}

// A retry opens a new connection, so the Service balances it afresh across
// the web's replicas: the one that answered 503 does not hold this pod's
// envelope, and a kept connection would return every retry to it.
func TestEveryEnvelopeAttemptOpensItsOwnConnection(t *testing.T) {
	var connections, calls atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 3 {
			http.Error(w, "not this replica", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(envelope{Stdin: base64.StdEncoding.EncodeToString([]byte("from the envelope\n"))})
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	code, stdout, stderr, _ := runLauncher(t, "--envelope-url", srv.URL, "--token-file", writeToken(t, "tok"), "--", "cat")
	if code != 0 || stdout != "from the envelope\n" {
		t.Fatalf("exit = %d stdout = %q stderr = %q", code, stdout, stderr)
	}
	if calls.Load() != 4 || connections.Load() != 4 {
		t.Fatalf("%d attempts over %d connections; want each on its own", calls.Load(), connections.Load())
	}
}

func TestEnvelopeConnectionErrorsRetryUntilTimeout(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens any more
	start := time.Now()
	code, _, stderr, _ := runLauncher(t,
		"--envelope-url", url,
		"--envelope-timeout", "60ms",
		"--token-file", writeToken(t, "tok"),
		"--", "true")
	if code != 125 {
		t.Fatalf("exit = %d, want 125 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stderr, "gave up after 60ms") {
		t.Fatalf("stderr = %q", stderr)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took %s", time.Since(start))
	}
}

func TestEnvelopeHTTPSWithCAFile(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(envelope{Stdin: base64.StdEncoding.EncodeToString([]byte("tls\n"))})
	}))
	t.Cleanup(srv.Close)
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	block := &pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}
	if err := os.WriteFile(caPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr, _ := runLauncher(t,
		"--envelope-url", srv.URL,
		"--ca-file", caPath,
		"--token-file", writeToken(t, "tok"),
		"--", "cat")
	if code != 0 || stdout != "tls\n" {
		t.Fatalf("exit = %d stdout = %q stderr = %q", code, stdout, stderr)
	}

	t.Run("untrusted without ca-file", func(t *testing.T) {
		code, _, stderr, _ := runLauncher(t,
			"--envelope-url", srv.URL,
			"--envelope-timeout", "30ms",
			"--token-file", writeToken(t, "tok"),
			"--", "cat")
		if code != 125 || !strings.Contains(stderr, "fetching step envelope") {
			t.Fatalf("exit = %d stderr = %q", code, stderr)
		}
	})
}

// startHelper re-executes the test binary as the launcher with the given
// args, stdout/stderr to a file so a stray grandchild cannot hold a pipe open.
func startHelper(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	logFile, err := os.Create(filepath.Join(t.TempDir(), "helper.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logFile.Close() })
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting helper: %v", err)
	}
	return cmd
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never appeared", path)
}

func waitExit(t *testing.T, cmd *exec.Cmd, within time.Duration) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			return 0
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return statusExitCode(exitErr.Sys().(syscall.WaitStatus))
		}
		t.Fatalf("waiting for the launcher: %v", err)
		return -1
	case <-time.After(within):
		_ = cmd.Process.Kill()
		t.Fatalf("launcher did not exit within %s", within)
		return -1
	}
}

func TestSIGTERMIsForwardedToTheChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGTERM on windows")
	}
	ready := filepath.Join(t.TempDir(), "ready")
	termPath := filepath.Join(t.TempDir(), "term")
	cmd := startHelper(t,
		"--termination-message", termPath,
		"--kill-grace", "10s",
		"--", "sh", "-c", `trap "exit 3" TERM; touch "$0"; sleep 30 & wait`, ready)
	waitForFile(t, ready)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := waitExit(t, cmd, 5*time.Second); code != 3 {
		t.Fatalf("launcher exit = %d, want 3 (the child's trap)", code)
	}
	if msg := readTermination(t, termPath); msg.Exit != 3 || msg.StoppedBy != int(syscall.SIGTERM) {
		t.Fatalf("termination message = %+v, want exit 3 and stopped_by SIGTERM", msg)
	}
}

// A command that traps the pod's termination signal and exits 0 leaves an
// exit no different from a command that finished. Only the launcher knows it
// was told to stop, and the record says so; the exit stays the command's own.
func TestACommandStoppedBySIGTERMThatExitsZeroIsRecordedAsStopped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGTERM on windows")
	}
	ready := filepath.Join(t.TempDir(), "ready")
	termPath := filepath.Join(t.TempDir(), "term")
	cmd := startHelper(t,
		"--termination-message", termPath,
		"--kill-grace", "10s",
		"--", "sh", "-c", `trap "exit 0" TERM; touch "$0"; sleep 30 & wait`, ready)
	waitForFile(t, ready)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := waitExit(t, cmd, 5*time.Second); code != 0 {
		t.Fatalf("launcher exit = %d, want the command's own 0", code)
	}
	if msg := readTermination(t, termPath); msg.Exit != 0 || msg.StoppedBy != int(syscall.SIGTERM) {
		t.Fatalf("termination message = %+v, want exit 0 and stopped_by SIGTERM", msg)
	}
}

// A command nothing signalled is not marked: the field is absent from its
// record, as it is from a launcher that predates it.
func TestACommandThatEndsOfItsOwnAccordIsNotRecordedAsStopped(t *testing.T) {
	termPath := filepath.Join(t.TempDir(), "term")
	if code := Run([]string{"--termination-message", termPath, "--", "sh", "-c", "exit 0"}, nil, io.Discard, io.Discard); code != 0 {
		t.Fatalf("exit = %d", code)
	}
	raw, err := os.ReadFile(termPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "stopped_by") {
		t.Fatalf("record = %s: a command nothing signalled is marked stopped", raw)
	}
}

// A command that has exited is finished, whatever it left in its process
// group: a termination signal waiting when the launcher finds the exit ended
// nothing, and naming it would have a drain repeat completed work. The member
// left behind is what makes the group signallable.
func TestASignalFoundWithTheCommandsExitIsNotRecordedAsStoppingIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no signals on windows")
	}
	for range 20 {
		// The shell holds the pipe (fd 3), and what it leaves behind does not.
		command := exec.Command("sh", "-c", `sleep 5 >/dev/null 2>&1 3>&- & exit 0`)
		command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		alive, held, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		command.ExtraFiles = []*os.File{held}
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		// Whatever fails first. A test killed before this leaves a sleep that
		// ends by itself.
		t.Cleanup(func() { _ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL) })
		held.Close()
		if _, err := io.ReadAll(alive); err != nil {
			t.Fatal(err)
		}
		alive.Close()
		// The pipe closes a moment before the exit is there to collect.
		time.Sleep(10 * time.Millisecond)

		sigs := make(chan os.Signal, 1)
		sigs <- syscall.SIGTERM
		status, stoppedBy := superviseCommand(sigs, command.Process.Pid, 10*time.Second)
		if statusExitCode(status) != 0 || stoppedBy != 0 {
			t.Fatalf("a command that had exited 0 is reported as exit %d stopped by %v", statusExitCode(status), stoppedBy)
		}
	}
}

func TestKillGraceEscalatesToSIGKILL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no signals on windows")
	}
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := startHelper(t,
		"--termination-message", filepath.Join(t.TempDir(), "term"),
		"--kill-grace", "200ms",
		"--", "sh", "-c", `trap "" TERM; touch "$0"; sleep 30`, ready)
	waitForFile(t, ready)

	start := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := waitExit(t, cmd, 5*time.Second); code != 128+9 {
		t.Fatalf("launcher exit = %d, want 137", code)
	}
	if time.Since(start) < 150*time.Millisecond {
		t.Fatalf("exited after %s, before the grace period", time.Since(start))
	}
}

// An orphan the command leaves behind is reaped by the launcher, which is
// what a pod's PID 1 owes everything below it: a zombie would answer
// kill(pid, 0) as alive for as long as the pod lived.
func TestOrphansAreReaped(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the launcher is a child subreaper on Linux only")
	}
	// The inner shell's parent is the launcher. After the orphan has exited
	// and had time to be reaped, no zombie child of the launcher may remain.
	script := `(sleep 0.2 &); sleep 0.8; z=0; for s in /proc/[0-9]*/status; do ` +
		`if grep -q "^PPid:[[:space:]]*$PPID\$" "$s" 2>/dev/null && grep -q "^State:[[:space:]]*Z" "$s" 2>/dev/null; then z=1; fi; done; exit $z`
	code := Run([]string{"--", "sh", "-c", script}, nil, io.Discard, os.Stderr)
	if code != 0 {
		t.Fatalf("exit %d: a zombie child of the launcher remained", code)
	}
}
