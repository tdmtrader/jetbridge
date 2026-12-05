package launcher

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const (
	exitUsage      = 125 // launcher-internal failure, also bad usage
	exitNotExec    = 126
	exitNotFound   = 127
	exitSignalBase = 128

	maxErrorBody = 1024
)

// Retry schedule for the envelope fetch. Variables so tests can shrink them.
var (
	retryBase = time.Second
	retryCap  = 10 * time.Second
)

// httpAttemptTimeout bounds one request to the envelope URL.
const httpAttemptTimeout = 30 * time.Second

// envelope is the body the envelope URL answers with.
type envelope struct {
	Stdin string `json:"stdin"`
}

// terminationMessage is the one JSON line left for web after the child exits.
type terminationMessage struct {
	Exit        int       `json:"exit"`
	StartedAt   time.Time `json:"started_at"`
	FinishedAt  time.Time `json:"finished_at"`
	StdoutBytes int64     `json:"stdout_bytes"`
	// EnvelopeNeverReceived says the launcher was sent for an envelope and
	// exited without one, so the command never ran. Exit is then the
	// launcher's own code: 125, or 128 plus the signal that ended the fetch.
	EnvelopeNeverReceived bool `json:"envelope_never_received,omitempty"`
	// StoppedBy is the first termination signal the launcher forwarded to
	// the command before it collected the command's exit: the command was
	// told to stop, whatever exit it then chose. Absent when none was
	// forwarded, so the command ended of its own accord. Exit is the
	// command's own either way.
	StoppedBy int `json:"stopped_by,omitempty"`
}

// Run is main without the process: it parses args, fetches the envelope,
// runs the command and returns the launcher's exit code. With InstallMode as
// its first argument it sets a step pod up instead (install.go). stdout and stderr
// are what the child inherits (an *os.File is handed over as-is, anything
// else is piped). The launcher's own stdin is never given to the child: the
// child reads the envelope's stdin, or /dev/null when there is none.
func Run(args []string, _ io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == InstallMode {
		return install(args[1:], stderr)
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "jb-launcher: "+format+"\n", a...)
		return exitUsage
	}

	fs := flag.NewFlagSet("jb-launcher", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: jb-launcher [flags] -- <command> [args...]")
		fs.PrintDefaults()
	}
	envelopeURL := fs.String("envelope-url", "", "URL to POST to for the step envelope (optional)")
	tokenFile := fs.String("token-file", "/var/run/jetbridge/token", "file holding the bearer token sent to --envelope-url")
	caFile := fs.String("ca-file", "", "PEM certificates to verify an https --envelope-url against, in place of the system roots: the step channel trust anchor")
	envelopeTimeout := fs.Duration("envelope-timeout", 10*time.Minute, "how long to keep retrying the envelope fetch; a web restarting mid-step registers the envelope again when it resumes the step")
	stdoutFile := fs.String("stdout-file", "", "write the command's stdout to this file instead of inheriting")
	termPath := fs.String("termination-message", "/dev/termination-log", "where to write the JSON exit record")
	killGrace := fs.Duration("kill-grace", 25*time.Second, "time between forwarding SIGTERM/SIGINT and SIGKILLing the process group")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitUsage
		}
		return fail("%v", err)
	}
	setupFrom := time.Now()
	// A launcher sent for an envelope that exits without one leaves a record
	// saying so, whatever the reason: the web may have recorded the command's
	// start and never served it (the gate refused a retry, the answer was
	// lost), and this record is the only witness that the command never ran.
	// The exit is the launcher's own: 125, or 128 plus the signal that ended
	// the fetch.
	neverReceived := func(code int, format string, a ...any) int {
		fmt.Fprintf(stderr, "jb-launcher: "+format+"\n", a...)
		writeTerminationMessage(*termPath, terminationMessage{Exit: code, StartedAt: setupFrom, FinishedAt: time.Now(), EnvelopeNeverReceived: true})
		return code
	}
	command := fs.Args()
	if len(command) == 0 {
		fs.Usage()
		if *envelopeURL != "" {
			return neverReceived(exitUsage, "no command given")
		}
		return fail("no command given")
	}

	// Past the envelope the web has recorded the command's start, so a
	// failure to set the command up leaves the record a command that did not
	// run leaves, with the launcher's own code. Before it, a launcher with no
	// envelope to fetch has started nothing the web knows of and writes
	// nothing.
	notRun := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "jb-launcher: "+format+"\n", a...)
		writeTerminationMessage(*termPath, terminationMessage{Exit: exitUsage, StartedAt: setupFrom, FinishedAt: time.Now()})
		return exitUsage
	}

	// Install the handlers before anything else, so the pod's termination
	// signal never kills the launcher by default action. Until the envelope
	// is received a signal ends the wait for it -- the token read, the fetch,
	// a backoff between attempts -- and leaves the never-received record
	// (envelopeSigs); after it, the signal is queued on sigs until the
	// command's group exists to forward it to. Both channels are told of
	// every signal, and both are registered here, at once: a signal between
	// two registrations would reach only one of them.
	// SIGHUP is left at its default: an ignored disposition is inherited
	// across exec, and a command that inherits SIGHUP ignored behaves
	// differently from one run from a shell (a test that traps SIGHUP, say).
	// Nothing hangs up on a step pod's main container anyway.
	sigs := make(chan os.Signal, 2)
	var envelopeSigs chan os.Signal
	if *envelopeURL != "" {
		envelopeSigs = make(chan os.Signal, 1)
		signal.Notify(envelopeSigs, syscall.SIGTERM, syscall.SIGINT)
	}
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigs)

	var childStdin io.Reader
	if *envelopeURL != "" {
		stdinBytes, signalled, err := receiveEnvelope(envelopeSigs, *tokenFile, *envelopeURL, *caFile, *envelopeTimeout)
		if signalled != nil {
			return neverReceived(exitSignalBase+int(*signalled), "waiting for the step envelope: stopped by %v", *signalled)
		}
		if err != nil {
			return neverReceived(exitUsage, "%v", err)
		}
		setupFrom = time.Now()
		if len(stdinBytes) > 0 {
			// A file, not a pipe: exec.Cmd copies a non-file stdin through
			// a goroutine that only Wait collects, and the launcher reaps
			// its children itself (see below) rather than calling Wait.
			f, err := stdinFile(stdinBytes)
			if err != nil {
				return notRun("staging stdin: %v", err)
			}
			defer f.Close()
			childStdin = f
		}
	}

	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdin = childStdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var outFile *os.File
	if *stdoutFile != "" {
		f, err := os.OpenFile(*stdoutFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return notRun("opening stdout file: %v", err)
		}
		defer f.Close()
		outFile = f
		cmd.Stdout = f
	}

	// The launcher is the pod's PID 1 (and, where the platform allows, the
	// subreaper of everything below it): whatever the command leaves behind
	// is reparented to it and must be reaped, or it stays a zombie for as
	// long as the pod lives -- and a zombie answers kill(pid, 0) as alive.
	becomeSubreaper()

	startedAt := time.Now()
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "jb-launcher: starting %q: %v\n", command[0], err)
		// The command did not run, and that is as much its outcome as an
		// exit is: the record says so, with the code returned.
		code := startExitCode(err)
		writeTerminationMessage(*termPath, terminationMessage{Exit: code, StartedAt: startedAt, FinishedAt: time.Now()})
		return code
	}
	pgid := cmd.Process.Pid // Setpgid makes the child the leader of its own group

	done := make(chan struct{})
	forwarded := make(chan syscall.Signal, 1)
	go func() { forwarded <- forwardSignals(sigs, done, pgid, *killGrace) }()

	status := reapUntil(cmd.Process.Pid)
	close(done)
	stoppedBy := <-forwarded
	finishedAt := time.Now()
	code := statusExitCode(status)

	var stdoutBytes int64
	if outFile != nil {
		if st, err := outFile.Stat(); err == nil {
			stdoutBytes = st.Size()
		}
	}
	writeTerminationMessage(*termPath, terminationMessage{
		Exit:        code,
		StartedAt:   startedAt,
		FinishedAt:  finishedAt,
		StdoutBytes: stdoutBytes,
		StoppedBy:   int(stoppedBy),
	})
	return code
}

// forwardSignals relays SIGTERM/SIGINT to the child's process group and
// SIGKILLs the group if it is still around after grace. It returns when done
// is closed (the child's exit has been collected), with the first signal it
// delivered to the group before that, or 0 when it delivered none.
//
// That signal is the record's stopped_by, and it errs towards "stopped": a
// signal delivered to a command that had already finished its work and not
// yet been reaped counts, since the launcher cannot tell that command from one
// the signal ended. A signal that arrives once the exit is collected is never
// delivered and never counts.
func forwardSignals(sigs <-chan os.Signal, done <-chan struct{}, pgid int, grace time.Duration) syscall.Signal {
	var escalate <-chan time.Time
	var first syscall.Signal
	for {
		select {
		case <-done:
			return first
		case sig := <-sigs:
			if s, ok := sig.(syscall.Signal); ok {
				if err := syscall.Kill(-pgid, s); err == nil && first == 0 {
					first = s
				}
			}
			if escalate == nil {
				escalate = time.After(grace)
			}
		case <-escalate:
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			escalate = nil
		}
	}
}

// startExitCode maps an exec.Cmd.Start error onto the shell convention.
func startExitCode(err error) int {
	switch {
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return exitNotFound
	case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.ENOEXEC), errors.Is(err, syscall.EACCES):
		return exitNotExec
	}
	return exitUsage
}

// reapUntil waits for every child of the launcher, reaping orphans the
// command leaves behind, until the command itself (child) has exited, and
// returns its wait status. A final sweep takes what exited with it.
func reapUntil(child int) syscall.WaitStatus {
	var status syscall.WaitStatus
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, 0, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			// ECHILD with the command unreaped cannot happen; treat it as
			// a signalled death so the step fails rather than hangs.
			status = syscall.WaitStatus(syscall.SIGKILL)
			break
		}
		if pid == child {
			status = ws
			break
		}
	}
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if err != nil || pid <= 0 {
			break
		}
	}
	return status
}

// statusExitCode turns the command's wait status into the launcher's exit
// code: the command's own, or 128 plus the signal that killed it.
func statusExitCode(ws syscall.WaitStatus) int {
	if ws.Signaled() {
		return exitSignalBase + int(ws.Signal())
	}
	if ws.Exited() {
		return ws.ExitStatus()
	}
	return exitUsage
}

// stdinFile stages the envelope's stdin in a temporary file the command
// reads directly.
func stdinFile(content []byte) (*os.File, error) {
	f, err := os.CreateTemp("", "jb-launcher-stdin-")
	if err != nil {
		return nil, err
	}
	_ = os.Remove(f.Name())
	if _, err := f.Write(content); err != nil {
		f.Close()
		return nil, err
	}
	if _, err := f.Seek(0, 0); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// writeTerminationMessage is best-effort: a step must not fail because the
// container runtime's termination log is unwritable.
func writeTerminationMessage(path string, msg terminationMessage) {
	if path == "" {
		return
	}
	line, err := json.Marshal(msg)
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

// receiveEnvelope reads the token and fetches the envelope, ended early by
// the pod's termination signal, delivered on sigs (registered by the caller
// before anything else, and stopped here once the envelope is received or
// given up). A signal that arrived before the fetch began -- during the token
// read -- means the fetch is never made. It reports the signal only when no
// envelope was received: an envelope that arrived with the signal is
// received, the command is started, and the signal (queued on the launcher's
// own channel too) is forwarded to it.
func receiveEnvelope(sigs chan os.Signal, tokenFile, envelopeURL, caFile string, timeout time.Duration) ([]byte, *syscall.Signal, error) {
	defer signal.Stop(sigs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	watched := make(chan os.Signal, 1)
	go func() {
		select {
		case sig := <-sigs:
			cancel()
			watched <- sig
		case <-done:
			watched <- nil
		}
	}()
	stdin, err := fetchEnvelope(ctx, envelopeURL, tokenFile, caFile, timeout)
	close(done)
	sig := <-watched
	if err == nil {
		return stdin, nil, nil
	}
	if s, ok := sig.(syscall.Signal); ok {
		return nil, &s, err
	}
	return nil, nil, err
}

// errTokenRefused is the envelope URL answering 401.
var errTokenRefused = errors.New("the token was refused")

// fetchEnvelope POSTs to envelopeURL until it answers 200, retrying connection
// errors and 5xx with exponential backoff for up to timeout, or until parent
// ends. It returns the decoded stdin bytes.
//
// A certificate that is not accepted is not a connection error to wait out:
// the pod's trust anchor does not change while it lives, so the next attempt
// would be refused the same way. It ends the fetch at once, by name
// (certificateRefusal). So does a redirect, which is never followed: the
// token goes to the URL the runtime named and nowhere a response points.
//
// The token is read from its file for every attempt. The kubelet rotates the
// file, and the token in it lives ten minutes, which is also how long the
// fetch may go on: a token read once would be presented expired by a late
// retry. A 401 is fatal, as any other status is, unless the file holds
// another token than the one refused, which is a rotation that landed under
// the request: that one is tried again with the new token.
func fetchEnvelope(parent context.Context, envelopeURL, tokenFile, caFile string, timeout time.Duration) ([]byte, error) {
	readToken := func() (string, error) {
		raw, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", fmt.Errorf("reading token: %w", err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	token, err := readToken()
	if err != nil {
		return nil, err
	}
	// A signal that arrived during the first read means no request is made.
	if err := parent.Err(); err != nil {
		return nil, fmt.Errorf("fetching step envelope: %w", err)
	}
	client, err := newHTTPClient(envelopeURL, caFile)
	if err != nil {
		return nil, fmt.Errorf("fetching step envelope: %w", err)
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	backoff := retryBase
	for attempt := 1; ; attempt++ {
		stdin, retry, err := fetchEnvelopeOnce(ctx, client, envelopeURL, token)
		if err == nil {
			return stdin, nil
		}
		if refusal := certificateRefusal(err, envelopeURL, caFile != ""); refusal != nil {
			return nil, fmt.Errorf("fetching step envelope: %w", refusal)
		}
		if !retry && !errors.Is(err, errTokenRefused) {
			return nil, fmt.Errorf("fetching step envelope: %w", err)
		}
		if ctx.Err() == nil {
			presented := token
			var readErr error
			if token, readErr = readToken(); readErr != nil {
				return nil, fmt.Errorf("fetching step envelope: %w", readErr)
			}
			if !retry && token == presented {
				return nil, fmt.Errorf("fetching step envelope: %w", err)
			}
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("fetching step envelope: gave up after %s and %d attempt(s): %w", timeout, attempt, err)
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > retryCap {
			backoff = retryCap
		}
	}
}

// fetchEnvelopeOnce makes one request. retry reports whether the failure is
// one the schedule should retry (connection error or 5xx). A 401 is
// errTokenRefused, and a redirect is an answer like any other 3xx: final.
func fetchEnvelopeOnce(ctx context.Context, client *http.Client, envelopeURL, token string) (stdin []byte, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, envelopeURL, strings.NewReader("{}"))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, true, err
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK:
		var env envelope
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&env); err != nil {
			return nil, false, fmt.Errorf("decoding envelope: %w", err)
		}
		if env.Stdin == "" {
			return nil, false, nil
		}
		raw, err := base64.StdEncoding.DecodeString(env.Stdin)
		if err != nil {
			return nil, false, fmt.Errorf("decoding envelope stdin: %w", err)
		}
		return raw, false, nil
	case resp.StatusCode >= 500:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
		return nil, true, fmt.Errorf("%s", resp.Status)
	case resp.StatusCode == http.StatusUnauthorized:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return nil, false, fmt.Errorf("%s: %s (%w)", resp.Status, strings.TrimSpace(string(body)), errTokenRefused)
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
		return nil, false, fmt.Errorf("%s: the step envelope URL redirects, and a redirect is never followed", resp.Status)
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return nil, false, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
}

// certificateRefusal says, of a failed attempt, whether the TLS handshake
// ended because the server's certificate was not accepted, and if so returns
// the error to end the fetch with. anchored says the certificate was held to
// --ca-file, the step channel trust anchor the pod was created with.
func certificateRefusal(err error, rawURL string, anchored bool) error {
	var (
		verification *tls.CertificateVerificationError
		unknown      x509.UnknownAuthorityError
		hostname     x509.HostnameError
		invalid      x509.CertificateInvalidError
	)
	var cause error
	switch {
	case errors.As(err, &verification):
		cause = verification.Err
	case errors.As(err, &unknown):
		cause = unknown
	case errors.As(err, &hostname):
		cause = hostname
	case errors.As(err, &invalid):
		cause = invalid
	default:
		return nil
	}
	host := rawURL
	if parsed, parseErr := url.Parse(rawURL); parseErr == nil {
		host = parsed.Host
	}
	if !anchored {
		return fmt.Errorf("the certificate presented at %s was not accepted by this pod's system roots (%v)", host, cause)
	}
	return fmt.Errorf("the web's certificate was not accepted by this pod's step channel trust anchor (%v): "+
		"the session signing key changed after this step was created, or something else answered at %s", cause, host)
}

// newHTTPClient is the client of one envelope fetch. A CA file is for an
// https URL only: given with any other, the runtime meant the web to be
// verified and named a URL on which it cannot be.
func newHTTPClient(rawURL, caFile string) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Never the environment's proxy. The launcher runs in the step's own
	// container, whose environment the step's author sets, and the pod's
	// token and the step's envelope go to the web and to nothing a variable
	// there names.
	transport.Proxy = nil
	// One connection per attempt. The web that answers 503 is one replica
	// that does not have this pod's envelope yet; a kept connection would
	// take every retry back to it, however many others do.
	transport.DisableKeepAlives = true
	// TLS 1.3 or nothing: the web's step channel offers nothing older.
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS13}
	if caFile != "" {
		if parsed, err := url.Parse(rawURL); err != nil || parsed.Scheme != "https" {
			return nil, errors.New("--ca-file is for an https --envelope-url")
		}
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("reading CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates found in %s", caFile)
		}
		transport.TLSClientConfig.RootCAs = pool
	}
	return &http.Client{
		Transport: transport,
		Timeout:   httpAttemptTimeout,
		// The answer to a redirect is the redirect itself, which the fetch
		// then refuses: nothing is sent to where it points.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}
