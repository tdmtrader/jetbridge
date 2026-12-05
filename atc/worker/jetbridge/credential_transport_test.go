package jetbridge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
	"k8s.io/client-go/kubernetes/fake"
)

// The start's process identity says which pod the producer runs in, and so
// which transport reaches it. Neither is ever tried in the other's place: a
// web without the start's side refuses, naming it. Here each transport that
// is reached answers ErrIncomplete, for it is given no credential (pull) or
// has no executor (exec).
func TestACredentialIsDeliveredByTheTransportOfItsStartsRuntime(t *testing.T) {
	source := NewOutputSource(fake.NewSimpleClientset(), NewConfig("test-ns", ""), nil)
	exec, err := NewExecCredentialTransport(source, "/usr/local/bin/worker", "/dev/shm/auth.sock")
	if err != nil {
		t.Fatal(err)
	}
	store := NewRunCredentials()
	defer store.Close()
	pull, err := NewPullCredentialTransport(source, store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewPullCredentialTransport(nil, store); err == nil {
		t.Error("a pull transport was built with no output source")
	}
	if _, err := NewPullCredentialTransport(source, nil); err == nil {
		t.Error("a pull transport was built with no rendezvous")
	}

	jobStart := executioncontrol.Acknowledgement{ProcessIdentity: executioncontrol.ProcessIdentity(jobIdentityPrefix + "uid-job")}
	pauseStart := executioncontrol.Acknowledgement{ProcessIdentity: "supervisor-v1:/tmp/jb-exact"}
	for _, tc := range []struct {
		name      string
		transport CredentialTransport
		start     executioncontrol.Acknowledgement
		reached   bool
		refusal   string
		logged    string
	}{
		{"a step Job's start, both sides", CredentialTransport{Exec: exec, Pull: pull}, jobStart, true, "", `"transport":"pull"`},
		{"a pause pod's start, both sides", CredentialTransport{Exec: exec, Pull: pull}, pauseStart, true, "", `"transport":"exec"`},
		{"a step Job's start, no pull side", CredentialTransport{Exec: exec}, jobStart, false, "this web serves no Run credential pull", `"transport":"pull"`},
		{"a pause pod's start, no exec side", CredentialTransport{Pull: pull}, pauseStart, false, "this web has no exec credential transport", `"transport":"exec"`},
	} {
		logger := lagertest.NewTestLogger("dispatch")
		tc.transport.Logger = logger
		// No credential: the pull side answers ErrIncomplete before anything
		// else; the exec side, which has no executor, does too.
		err := tc.transport.DeliverCredential(context.Background(), "node-1", tc.start, 7, time.Minute, nil)
		switch {
		case tc.reached && !errors.Is(err, output.ErrIncomplete):
			t.Errorf("%s: %v, want its transport's own refusal", tc.name, err)
		case !tc.reached && (err == nil || !strings.Contains(err.Error(), tc.refusal)):
			t.Errorf("%s: %v, want a refusal naming the missing side", tc.name, err)
		}
		if logged := string(logger.Buffer().Contents()); !strings.Contains(logged, "run-credential-not-delivered") || !strings.Contains(logged, tc.logged) {
			t.Errorf("%s: the failure was logged as %q", tc.name, logged)
		}

		// The preflight goes the same way, and is refused the same way. No
		// lifetime: each side answers ErrIncomplete before anything else.
		logger = lagertest.NewTestLogger("dispatch")
		tc.transport.Logger = logger
		err = tc.transport.PreflightCredential(context.Background(), "node-1", tc.start, 7, 0)
		switch {
		case tc.reached && !errors.Is(err, output.ErrIncomplete):
			t.Errorf("%s: preflight %v, want its transport's own refusal", tc.name, err)
		case !tc.reached && (err == nil || !strings.Contains(err.Error(), tc.refusal)):
			t.Errorf("%s: preflight %v, want a refusal naming the missing side", tc.name, err)
		}
		if logged := string(logger.Buffer().Contents()); !strings.Contains(logged, "run-credential-not-ready") || !strings.Contains(logged, tc.logged) {
			t.Errorf("%s: the preflight's failure was logged as %q", tc.name, logged)
		}
	}

	// A dispatcher with no logger still delivers and still refuses.
	if err := (CredentialTransport{}).DeliverCredential(context.Background(), "node-1", jobStart, 7, time.Minute, nil); err == nil {
		t.Error("a dispatcher with neither side delivered")
	}
	if err := (CredentialTransport{}).PreflightCredential(context.Background(), "node-1", jobStart, 7, time.Minute); err == nil {
		t.Error("a dispatcher with neither side passed a preflight")
	}
}

// The exec transport's helper and socket are the operator's, checked when the
// transport is built: one that exists can always name its command, so a
// misconfiguration never spends a Run's one-use claim.
func TestExecCredentialTransportNamesAnAbsoluteHelperAndSocket(t *testing.T) {
	source := NewOutputSource(fake.NewSimpleClientset(), NewConfig("test-ns", ""), nil)
	for name, tc := range map[string]struct {
		source         *OutputSource
		helper, socket string
	}{
		"no output source":  {nil, "/usr/local/bin/worker", "/dev/shm/auth.sock"},
		"a relative helper": {source, "worker", "/dev/shm/auth.sock"},
		"a relative socket": {source, "/usr/local/bin/worker", "auth.sock"},
		"no helper":         {source, "", "/dev/shm/auth.sock"},
	} {
		if _, err := NewExecCredentialTransport(tc.source, tc.helper, tc.socket); err == nil {
			t.Errorf("%s: a transport was built", name)
		}
	}
	transport, err := NewExecCredentialTransport(source, "/usr/local/bin/worker", "/dev/shm/auth.sock")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/usr/local/bin/worker", "auth-handoff", "--socket", "/dev/shm/auth.sock", "--run-id", "417"}
	if got := transport.Command(417); !slices.Equal(got, want) {
		t.Fatalf("the helper command is %v, want %v", got, want)
	}
}
