package jetbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"github.com/concourse/concourse/hangar/executioncontrol"
)

// CredentialTransport delivers a Run's credential by the transport the
// retained start's step runtime has. A step Job's pod has no exec and pulls
// the credential (PullCredentialTransport); a pause pod is handed it by exec
// (ExecCredentialTransport). The start says which pod it is, so one web
// serves Runs started under either runtime.
//
// A side this web does not have is refused by name rather than tried the
// other way: a pause pod's command is not asking, and a step Job's pod runs
// no helper.
type CredentialTransport struct {
	// Logger records why a delivery failed. Its caller answers the owner
	// with one fixed error, so this line is where the reason is. It never
	// carries the credential: no transport's error does.
	Logger lager.Logger
	Exec   *ExecCredentialTransport
	Pull   *PullCredentialTransport
}

func (t CredentialTransport) DeliverCredential(ctx context.Context, node string, start executioncontrol.Acknowledgement, runID int, lifetime time.Duration, credential []byte) error {
	var err error
	transport := "exec"
	if _, pulls := stepJobOfIdentity(start.ProcessIdentity); pulls {
		transport = "pull"
		if t.Pull == nil {
			err = errors.New("the Run's producer is a step Job's pod, which pulls its credential, and this web serves no Run credential pull: it does not run the job step runtime")
		} else {
			err = t.Pull.DeliverCredential(ctx, node, start, runID, lifetime, credential)
		}
	} else if t.Exec == nil {
		err = errors.New("the Run's producer is a pause pod, which is handed its credential by exec, and this web has no exec credential transport")
	} else {
		err = t.Exec.DeliverCredential(ctx, node, start, runID, lifetime, credential)
	}
	if err != nil && t.Logger != nil {
		t.Logger.Error("run-credential-not-delivered", err, lager.Data{"run": runID, "node": node, "transport": transport})
	}
	return err
}

// ExecCredentialTransport delivers a Run's credential into a pause pod: it
// execs the worker image's handoff helper in the pod the retained start
// names, with the credential on the helper's stdin, and takes the helper's
// one ready line as the worker's acknowledgement. The helper path and the
// worker's socket are the operator's (ADR-0007), never request data. The
// binding to the pod, and the lifetime it is given, are ExecBoundSession's.
type ExecCredentialTransport struct {
	source         *OutputSource
	helper, socket string
}

// NewExecCredentialTransport refuses a helper or a socket that is not an
// absolute path, so a transport that exists can always name its command.
func NewExecCredentialTransport(source *OutputSource, helper, socket string) (*ExecCredentialTransport, error) {
	if source == nil {
		return nil, errors.New("the exec credential transport needs an output source")
	}
	if !filepath.IsAbs(helper) || !filepath.IsAbs(socket) {
		return nil, errors.New("the credential handoff helper and socket must be absolute paths")
	}
	return &ExecCredentialTransport{source: source, helper: helper, socket: socket}, nil
}

// DeliverCredential returns nil only when the helper printed the ready line
// for runID and the pod was still the start's pod after the exec.
func (t *ExecCredentialTransport) DeliverCredential(ctx context.Context, node string, start executioncontrol.Acknowledgement, runID int, lifetime time.Duration, credential []byte) error {
	var answer helperAnswer
	if err := t.source.ExecBoundSession(ctx, node, start, lifetime, t.Command(runID), bytes.NewReader(credential), &answer); err != nil {
		return err
	}
	// What the helper printed instead is not quoted: it is the pod's to
	// choose, and an error may be logged.
	if string(answer.data) != fmt.Sprintf("{\"run_id\":%d,\"status\":\"ready\"}\n", runID) {
		return errors.New("the handoff helper did not answer ready for this Run")
	}
	return nil
}

// Command is the helper invocation exec'd for runID. The credential is never
// in it: it travels on the helper's stdin.
func (t *ExecCredentialTransport) Command(runID int) []string {
	return []string{t.helper, "auth-handoff", "--socket", t.socket, "--run-id", strconv.Itoa(runID)}
}

// helperAnswer holds the helper's stdout, which is one short line or nothing
// worth keeping.
type helperAnswer struct{ data []byte }

func (w *helperAnswer) Write(p []byte) (int, error) {
	if len(w.data)+len(p) > 128 {
		return 0, io.ErrShortWrite
	}
	w.data = append(w.data, p...)
	return len(p), nil
}
