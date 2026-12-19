package jetbridge

// A REAL artifact daemon with its output plane, as a process, for the ATC-side control specs.
//
// A double could be made to refuse. What it cannot do is say the answer is
// RIGHT: half of what these operations do is a durable record on a node's
// filesystem that no response shows, and the ordering this phase is about --
// gate before record, start before child, outcome before result -- is exactly
// the half a double would invent. So these specs run `cmd/artifact-daemon`,
// its output plane mounted, one process per spec with its own storage root on a
// free port.
//
// No bucket is involved. The control API touches none: it admits executions,
// records starts and outcomes and holds capture step directories, and every one
// of those is a write to the node's own ledger. The daemon is pointed
// at an endpoint nothing answers on, which is honest -- if a control route ever
// reaches for the bucket, these specs fail rather than passing against a store
// somebody stubbed.

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/concourse/concourse/hangar"
)

const (
	harnessNodeUID = "harness-node-1"
)

type outputDaemonHarness struct {
	Endpoint string
	StepsDir string
	// StorageRoot is the daemon's managed storage root: StepsDir's parent and
	// the root the read-only ledger classifier opens.
	StorageRoot string
	// TerminationsDir is the daemon's --pod-terminations-dir: a file named
	// after a Pod UID in it declares that Pod's containers terminated, which is
	// what a standalone daemon's capture seal waits for.
	TerminationsDir string
	Client          *OutputControlClient
	Signer          *hangar.Signer
	// PKI is set for a TLS daemon: what a real OutputSource needs to reach it.
	PKI *harnessControlPKI

	cmd *exec.Cmd
}

var (
	outputDaemonBuild    sync.Once
	outputDaemonBinary   string
	outputDaemonBuildErr error
)

// buildOutputDaemon builds the binary once per test process. It is ~10s cold
// and instant warm, which is why it is not per spec.
func buildOutputDaemon() (string, error) {
	outputDaemonBuild.Do(func() {
		binary := filepath.Join(tempRoot, "artifact-daemon")
		// Stripped: one link per test process, and the artifact daemon links the
		// cloud SDKs, so an unstripped binary per process is gigabytes of scratch.
		build := exec.Command("go", "build", "-ldflags", "-s -w", "-o", binary, "./cmd/artifact-daemon")
		build.Dir = repositoryRoot()
		// The go tool's own work directory goes inside this package's root, so
		// that a build killed by a signal leaves its `go-build*` where this
		// process's cleanup will find it rather than in the user's temp
		// directory forever.
		build.Env = append(os.Environ(), "TMPDIR="+tempRoot)
		if out, err := build.CombinedOutput(); err != nil {
			outputDaemonBuildErr = fmt.Errorf("building the artifact daemon: %w\n%s", err, out)

			return
		}
		outputDaemonBinary = binary
	})

	return outputDaemonBinary, outputDaemonBuildErr
}

func repositoryRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return "."
	}
	for i := 0; i < 8; i++ {
		if _, err := os.Stat(filepath.Join(dir, "cmd", "artifact-daemon")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	return "."
}

// startOutputDaemon brings up one daemon with its own ledger and returns a
// client already bound to it. The output plane is TLS-only, so it is the TLS
// daemon.
func startOutputDaemon() (*outputDaemonHarness, error) { return startOutputDaemonWith(true) }

// startTLSOutputDaemon is the same daemon with its three TLS flags set.
//
// It exists because the node-local capture-hold exemption is a CLIENT
// CERTIFICATE exemption and not a plaintext port: the one listener is wrapped
// in tls.NewListener, so an init container that dials `http://` is answered
// "Client sent an HTTP request to an HTTPS server" and holds nothing. Driving
// the generated script needs a daemon in that shape.
func startTLSOutputDaemon() (*outputDaemonHarness, error) { return startOutputDaemonWith(true) }

func startOutputDaemonWith(secure bool) (*outputDaemonHarness, error) {
	return startOutputDaemonForNode(secure, harnessNodeUID)
}

// startOutputDaemonForNode is the daemon of the node whose UID is nodeUID: it
// refuses an admission that names any other.
func startOutputDaemonForNode(secure bool, nodeUID string) (*outputDaemonHarness, error) {
	binary, err := buildOutputDaemon()
	if err != nil {
		return nil, err
	}

	// Under the package's own root, so that a daemon this harness starts takes
	// its ledger, its steps and its keys with it when the process ends. Nothing
	// removed these, and a suite that starts one per spec left one per spec.
	dir, err := os.MkdirTemp(tempRoot, "control-*")
	if err != nil {
		return nil, err
	}
	for _, sub := range []string{"storage", filepath.Join("storage", "steps"), "scratch", "terminations"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return nil, err
		}
	}
	// The one Hangar key: the daemon verifies every warrant against it and
	// the harness mints every warrant with it.
	secret := make([]byte, hangar.WarrantKeyBytes)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	keyFile := filepath.Join(dir, "hangar.key")
	if err := os.WriteFile(keyFile, secret, 0o600); err != nil {
		return nil, err
	}

	daemon := exec.Command(binary,
		// The endpoint is deliberately one nothing answers on. No control
		// route needs the bucket, and a route that reached for it would fail
		// here rather than pass against a stub.
		"--output-endpoint", "http://127.0.0.1:1",
		"--output-bucket", "jetbridge-harness-output",
		"--output-prefix", "harness/one",
		"--output-tenant", "harness",
		"--hangar-key", keyFile,
		// Every daemon requires a resolve key; nothing here resolves, and the
		// two MACs are domain-separated, so the one file serves both.
		"--resolve-capability-key", keyFile,
		"--execution-control",
		"--node-uid", nodeUID,
		"--storage-path", filepath.Join(dir, "storage"),
		"--output-scratch-dir", filepath.Join(dir, "scratch"),
		// Standalone: no Kubernetes API to read Pods from, so a capture seal
		// waits for a Pod's termination to be declared here.
		"--pod-terminations-dir", filepath.Join(dir, "terminations"),
		"--listen-address", "127.0.0.1",
		// The kernel picks the port as the daemon binds it, and the daemon says
		// which. A port picked here and closed for the daemon to bind later is
		// one any other process on the host can take in between.
		"--port", "0",
	)
	transport := &http.Client{Timeout: 10 * time.Second}
	var pki *harnessControlPKI
	if secure {
		pki, err = writeHarnessControlPKI(dir)
		if err != nil {
			return nil, err
		}
		daemon.Args = append(daemon.Args,
			"--tls-cert", pki.serverCert,
			"--tls-key", pki.serverKey,
			"--tls-ca-cert", pki.caCert)
		transport = pki.client
	}
	scheme := "http"
	if secure {
		scheme = "https"
	}
	address, err := startHarnessDaemon(daemon)
	if err != nil {
		return nil, err
	}
	endpoint := scheme + "://" + address

	if err := waitForReady(transport, endpoint); err != nil {
		_ = daemon.Process.Kill()

		return nil, err
	}

	signer, err := hangar.NewSigner(secret, time.Minute, time.Now)
	if err != nil {
		return nil, err
	}

	return &outputDaemonHarness{
		Endpoint:        endpoint,
		StepsDir:        filepath.Join(dir, "storage", "steps"),
		StorageRoot:     filepath.Join(dir, "storage"),
		TerminationsDir: filepath.Join(dir, "terminations"),
		Signer:          signer,
		PKI:             pki,
		Client:          NewOutputControlClient(endpoint, transport, signer),
		cmd:             daemon,
	}, nil
}

// harnessControlPKI is one throwaway CA, a server certificate for 127.0.0.1 and
// a client certificate for the ATC's own calls.
//
// The init container's calls present NO client certificate -- that is the
// exemption the hold route exists inside -- so the shape this mints is exactly
// production's: an authenticated control plane and an unauthenticated,
// node-local init.
type harnessControlPKI struct {
	caCert     string
	serverCert string
	serverKey  string
	clientCert string
	clientKey  string
	client     *http.Client
}

func writeHarnessControlPKI(dir string) (*harnessControlPKI, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "harness-control-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, err
	}

	issue := func(name string, serial int64, server bool) (certPath, keyPath string, pair tls.Certificate, err error) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return "", "", tls.Certificate{}, err
		}
		template := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: name},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
		}
		if server {
			template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
			template.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
		} else {
			template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		}
		der, err := x509.CreateCertificate(rand.Reader, template, caCert, &key.PublicKey, caKey)
		if err != nil {
			return "", "", tls.Certificate{}, err
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return "", "", tls.Certificate{}, err
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
		certPath = filepath.Join(dir, name+".crt")
		keyPath = filepath.Join(dir, name+".key")
		if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
			return "", "", tls.Certificate{}, err
		}
		if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
			return "", "", tls.Certificate{}, err
		}
		pair, err = tls.X509KeyPair(certPEM, keyPEM)

		return certPath, keyPath, pair, err
	}

	serverCert, serverKey, _, err := issue("harness-control-server", 2, true)
	if err != nil {
		return nil, err
	}
	clientCert, clientKey, clientPair, err := issue("harness-control-client", 3, false)
	if err != nil {
		return nil, err
	}

	caPath := filepath.Join(dir, "control-ca.crt")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)

	return &harnessControlPKI{
		caCert:     caPath,
		serverCert: serverCert,
		serverKey:  serverKey,
		clientCert: clientCert,
		clientKey:  clientKey,
		client: &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{
				MinVersion:   tls.VersionTLS12,
				RootCAs:      pool,
				Certificates: []tls.Certificate{clientPair},
			}},
		},
	}, nil
}

func (harness *outputDaemonHarness) Stop() {
	if harness == nil || harness.cmd == nil || harness.cmd.Process == nil {
		return
	}
	_ = harness.cmd.Process.Kill()
	_, _ = harness.cmd.Process.Wait()
}

// ForNode makes the harness its own OutputControlResolver: one node, one
// daemon, which is what a spec with one Pod has.
func (harness *outputDaemonHarness) ForNode(_ context.Context, _ string) (OutputControl, error) {
	return harness.Client, nil
}

func waitForReady(client *http.Client, endpoint string) error {
	deadline := time.Now().Add(20 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		response, err := client.Get(endpoint + "/readyz")
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return nil
			}
			last = fmt.Errorf("readyz answered %d", response.StatusCode)
		} else {
			last = err
		}
		time.Sleep(50 * time.Millisecond)
	}

	return fmt.Errorf("the output plane never became ready: %w", last)
}

// harnessDaemonBindFailure is what the daemon logs when it cannot bind its
// port; with "address already in use" in the same line, another process holds
// the port.
const harnessDaemonBindFailure = "failed-to-bind-listener"

// errHarnessPortTaken is a daemon that exited because another process held
// the port it was told to bind.
var errHarnessPortTaken = errors.New("the harness daemon's port is held by another process")

// harnessDaemonBanner is the line the daemon prints once it holds its
// listener, followed by the address it bound.
const harnessDaemonBanner = "artifact-daemon listening on "

// startHarnessDaemon starts daemon and returns the address it bound, read from
// the line it prints for that purpose. Everything the daemon writes still goes
// to this process's stderr. A daemon that exits, or says nothing for thirty
// seconds, is an error and is not left running.
func startHarnessDaemon(daemon *exec.Cmd) (string, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return "", err
	}
	daemon.Stdout, daemon.Stderr = writer, os.Stderr
	err = daemon.Start()
	_ = writer.Close()
	if err != nil {
		_ = reader.Close()

		return "", err
	}
	silent := time.AfterFunc(30*time.Second, func() { _ = daemon.Process.Kill() })
	defer silent.Stop()

	lines := bufio.NewReader(reader)
	portTaken := false
	for {
		line, err := lines.ReadString('\n')
		_, _ = os.Stderr.WriteString(line)
		if strings.Contains(line, harnessDaemonBindFailure) && strings.Contains(line, "address already in use") {
			portTaken = true
		}
		if address, ok := strings.CutPrefix(strings.TrimSpace(line), harnessDaemonBanner); ok {
			go func() {
				_, _ = io.Copy(os.Stderr, lines)
				_ = reader.Close()
			}()

			return address, nil
		}
		if err != nil {
			_ = reader.Close()
			_ = daemon.Process.Kill()
			_, _ = daemon.Process.Wait()

			if portTaken {
				return "", errHarnessPortTaken
			}
			return "", fmt.Errorf("the harness daemon ended before it bound a listener: %w", err)
		}
	}
}
