package main_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The daemon's own port is mTLS, and Prometheus holds neither a client
// certificate nor the daemon's CA, so for as long as /metrics was served only
// there nothing scraped it: count({__name__=~"artifact_daemon_.*"}) was empty
// on the home cluster while every series was being published. --metrics-port
// is the listener a scraper can reach.
//
// The binary runs for real with the chart's TLS flags, so this proves the
// thing the chart relies on: the metrics port answers plain HTTP while the
// daemon's port stays mTLS, and it answers /metrics and nothing else.
func TestMetricsPortServesPlainHTTPBesideTheMTLSPort(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the daemon binary")
	}
	dir := t.TempDir()
	fix := newTLSTestFixture(t)

	bin := filepath.Join(dir, "artifact-daemon")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build daemon: %v\n%s", err, out)
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "resolve.key")
	if err := os.WriteFile(keyPath, key, 0600); err != nil {
		t.Fatal(err)
	}

	// The daemon's own port is one the kernel picks as the daemon binds it,
	// read from the line the daemon prints. --metrics-port=0 opens no
	// listener and the daemon does not print the metrics address, so that
	// port is still picked here and closed for the daemon to bind; a daemon
	// that says it could not bind the metrics listener -- another process
	// took the port in between -- is started again on another. Any other
	// failure to start fails the test with what the daemon said.
	var (
		daemon      *exec.Cmd
		output      lockedBuffer
		address     string
		metricsPort int
	)
	for attempt := 0; ; attempt++ {
		metricsPort = freePort(t)
		said := len(output.String())
		ctx, cancel := context.WithCancel(t.Context())
		daemon = exec.CommandContext(ctx, bin,
			"--storage-path="+filepath.Join(dir, "storage"),
			"--listen-address=127.0.0.1",
			"--port=0",
			"--metrics-port="+strconv.Itoa(metricsPort),
			"--mirror-replicas=0",
			"--resolve-capability-key="+keyPath,
			"--tls-cert="+fix.ServerCertPath,
			"--tls-key="+fix.ServerKeyPath,
			"--tls-ca-cert="+fix.CACertPath,
		)
		stdout, err := daemon.StdoutPipe()
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		daemon.Stderr = &output
		if err := daemon.Start(); err != nil {
			cancel()
			t.Fatal(err)
		}
		started := daemon
		t.Cleanup(func() {
			cancel()
			_ = started.Wait()
		})
		var bound bool
		address, bound = readListeningAddress(stdout, &output, cancel)
		if bound {
			break
		}
		// Wait returns once both streams are copied, so the output is
		// everything this attempt said.
		cancel()
		_ = started.Wait()
		if !strings.Contains(output.String()[said:], metricsBindFailure) {
			t.Fatalf("the daemon did not start\ndaemon output:\n%s", output.String())
		}
		if attempt == 2 {
			t.Fatalf("every metrics port the test picked was taken before the daemon bound it\ndaemon output:\n%s", output.String())
		}
	}

	metricsURL := "http://127.0.0.1:" + strconv.Itoa(metricsPort)
	var body string
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := http.Get(metricsURL + "/metrics")
		if err == nil {
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /metrics on the metrics port: %d\n%s", resp.StatusCode, raw)
			}
			body = string(raw)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("metrics port never answered: %v\ndaemon output:\n%s", err, output.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(body, "artifact_daemon_peer_fetch_total") {
		t.Errorf("metrics port served no artifact_daemon_ families:\n%s", body)
	}

	// Anything else on the metrics port would be a daemon route with the mTLS
	// check taken off. /healthz is exempt on the TLS port and still must not
	// answer here: the listener is for one caller and one question.
	for _, path := range []string{"/healthz", "/artifacts/steps/handle/out", "/resolve-batch"} {
		resp, err := http.Get(metricsURL + path)
		if err != nil {
			t.Fatalf("GET %s on the metrics port: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("metrics port answered %s with %d; it must serve /metrics only", path, resp.StatusCode)
		}
	}

	// The daemon's own port is still TLS: a plain-HTTP scraper gets 400, which
	// is the failure the separate listener exists to avoid.
	resp, err := http.Get("http://" + address + "/metrics")
	if err != nil {
		t.Fatalf("GET plain /metrics on the daemon port: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("plain HTTP on the daemon port got %d; want 400 from a TLS listener", resp.StatusCode)
	}
	mtls := fix.clientWithMTLS(t)
	resp, err = mtls.Get("https://" + address + "/healthz")
	if err != nil {
		t.Fatalf("mTLS /healthz on the daemon port: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("mTLS /healthz on the daemon port got %d", resp.StatusCode)
	}
}

// metricsBindFailure is what the daemon logs when it cannot bind
// --metrics-port.
const metricsBindFailure = "failed-to-bind-metrics-listener"

// daemonListeningBanner is the line the daemon prints once it holds its
// listeners, followed by the address its own port bound.
const daemonListeningBanner = "artifact-daemon listening on "

// readListeningAddress reads the daemon's stdout until the line that names
// the address it bound, copying every line into output. It reports false if
// the daemon's stdout ends first, or if the daemon says nothing for thirty
// seconds, in which case stop is called to end it.
func readListeningAddress(stdout io.Reader, output io.Writer, stop func()) (string, bool) {
	silent := time.AfterFunc(30*time.Second, stop)
	defer silent.Stop()

	lines := bufio.NewReader(stdout)
	for {
		line, err := lines.ReadString('\n')
		_, _ = io.WriteString(output, line)
		if address, ok := strings.CutPrefix(strings.TrimSpace(line), daemonListeningBanner); ok {
			go func() { _, _ = io.Copy(output, lines) }()

			return address, true
		}
		if err != nil {
			return "", false
		}
	}
}

// lockedBuffer is the daemon's output, written by the process's copiers and
// read by the test.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// freePort picks a port for --metrics-port, which has no way to ask the
// kernel for one: the port is closed here and bound by the daemon later, so
// another process can take it in between.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}
