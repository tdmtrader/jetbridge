package atccmd

import (
	"crypto/tls"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"

	"github.com/concourse/concourse/hangar"
	"github.com/concourse/concourse/hangar/disk"
	"github.com/concourse/concourse/hangar/diskserver"
	"github.com/concourse/concourse/hangar/objectstore"
)

// An upgrade restarts the web and the output store at once, and the store's
// identity probe is refused while its pod restarts. These open a real disk
// store over HTTPS, through the web's own construction of its deleting passes.

func TestTheWebWaitsAMinuteForTheOutputStoreEverySecond(t *testing.T) {
	if outputStoreWait != time.Minute || outputStorePoll != time.Second {
		t.Fatalf("the web opens the output store for %s every %s, want a minute every second", outputStoreWait, outputStorePoll)
	}
}

func TestTheWebOpensTheOutputStoreOnceItAnswers(t *testing.T) {
	shorten(t, 10*time.Second)
	store := newOutputStore(t, "test-store")
	addr := refusingAddr(t)
	time.AfterFunc(200*time.Millisecond, func() { store.serveAt(t, addr) })
	logger := lagertest.NewTestLogger("web")

	components, err := HangarOutputDeleteComponentsForTest(store.command(t, "https://"+addr, "test-store"), logger)
	if err != nil {
		t.Fatalf("opening a store that came back: %v", err)
	}
	if len(components) != 2 {
		t.Fatalf("got %d components, want the reclaim pass and the orphan sweep", len(components))
	}
	if refused := openedAgain(logger); refused == 0 {
		t.Fatal("the store was opened at the first try: nothing refused it")
	}
}

func TestTheWebExitsWhenTheOutputStoreIsNotReachedWithinTheWait(t *testing.T) {
	shorten(t, 100*time.Millisecond)
	store := newOutputStore(t, "test-store")
	logger := lagertest.NewTestLogger("web")

	begun := time.Now()
	_, err := HangarOutputDeleteComponentsForTest(store.command(t, "https://"+refusingAddr(t), "test-store"), logger)
	if !errors.Is(err, objectstore.ErrInfrastructure) || !strings.HasPrefix(err.Error(), "opening the output store: ") {
		t.Fatalf("got %v, want the store's infrastructure failure", err)
	}
	if waited := time.Since(begun); waited < outputStoreWait || waited > outputStoreWait+time.Second {
		t.Fatalf("gave up after %s, want the wait of %s", waited, outputStoreWait)
	}
	if openedAgain(logger) < 2 {
		t.Fatal("the store was not opened again")
	}
}

func TestTheWebExitsAtOnceWhenTheOutputStoreAnswersAndRefuses(t *testing.T) {
	shorten(t, 10*time.Second)
	for name, refuse := range map[string]struct {
		storeID string
		token   func(string) string
		is      error
	}{
		"store ID mismatch": {storeID: "other-store", token: func(t string) string { return t }, is: hangar.ErrConflict},
		"wrong credential":  {storeID: "test-store", token: func(string) string { return strings.Repeat("x", 32) }, is: objectstore.ErrUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			store := newOutputStore(t, "test-store")
			addr := refusingAddr(t)
			store.serveAt(t, addr)
			store.token = refuse.token
			logger := lagertest.NewTestLogger("web")

			_, err := HangarOutputDeleteComponentsForTest(store.command(t, "https://"+addr, refuse.storeID), logger)
			if !errors.Is(err, refuse.is) {
				t.Fatalf("got %v, want %v", err, refuse.is)
			}
			if asked := store.probes.Load(); asked != 1 {
				t.Fatalf("the store was asked %d times, want 1", asked)
			}
		})
	}
}

func shorten(t *testing.T, wait time.Duration) {
	wasWait, wasPoll := outputStoreWait, outputStorePoll
	outputStoreWait, outputStorePoll = wait, 10*time.Millisecond
	t.Cleanup(func() { outputStoreWait, outputStorePoll = wasWait, wasPoll })
}

// refusingAddr is a local address nothing listens on.
func refusingAddr(t *testing.T) string {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func openedAgain(logger *lagertest.TestLogger) int {
	again := 0
	for _, log := range logger.Logs() {
		if strings.HasSuffix(log.Message, "opening-output-store-again") {
			again++
		}
	}
	return again
}

type outputStore struct {
	handler http.Handler
	cert    tls.Certificate
	ca      string
	tokens  map[string]string
	token   func(string) string
	probes  atomic.Int32
}

func newOutputStore(t *testing.T, id string) *outputStore {
	root := t.TempDir()
	if err := disk.Initialize(root, id); err != nil {
		t.Fatal(err)
	}
	store, err := disk.Open(root, id, 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	tokens := map[string]string{"publisher": strings.Repeat("p", 32), "inventory": strings.Repeat("v", 32), "reclaimer": strings.Repeat("r", 32)}
	handler, err := diskserver.New(store, diskserver.Config{StoreID: id, OutputNamespace: "outputs", Credentials: tokens, MaxConcurrent: 4})
	if err != nil {
		t.Fatal(err)
	}
	// The certificate the store will serve, known before it serves.
	issuer := httptest.NewTLSServer(http.NotFoundHandler())
	issuer.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: issuer.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	s := &outputStore{cert: issuer.TLS.Certificates[0], ca: ca, tokens: tokens, token: func(t string) string { return t }}
	s.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/identity" {
			s.probes.Add(1)
		}
		handler.ServeHTTP(w, r)
	})
	return s
}

// serveAt starts the store listening at addr.
func (s *outputStore) serveAt(t *testing.T, addr string) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Error(err)
		return
	}
	server := httptest.NewUnstartedServer(s.handler)
	server.Listener = listener
	server.TLS = &tls.Config{Certificates: []tls.Certificate{s.cert}}
	server.StartTLS()
	t.Cleanup(server.Close)
}

func (s *outputStore) command(t *testing.T, endpoint, storeID string) *RunCommand {
	dir := t.TempDir()
	token := func(role string) string {
		path := filepath.Join(dir, role)
		if err := os.WriteFile(path, []byte(s.token(s.tokens[role])), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cmd := &RunCommand{}
	cmd.Kubernetes.OutputPlaneEnabled = true
	cmd.Kubernetes.OutputStore = "disk"
	cmd.Kubernetes.OutputEndpoint = endpoint
	cmd.Kubernetes.OutputStoreID = storeID
	cmd.Kubernetes.OutputStoreCACert = s.ca
	cmd.Kubernetes.OutputDeleteTimeout = 5 * time.Second
	cmd.Kubernetes.OutputListTokenFile = token("inventory")
	cmd.Kubernetes.OutputDeleteTokenFile = token("reclaimer")
	cmd.Kubernetes.OutputBucket = "outputs"
	cmd.Kubernetes.OutputPrefix = "deployment"
	cmd.Kubernetes.OutputTenant = "tenant-a"
	cmd.Kubernetes.OutputPublicationGrace = 192 * time.Hour
	cmd.Kubernetes.OutputCaptureDeadline = 24 * time.Hour
	return cmd
}
