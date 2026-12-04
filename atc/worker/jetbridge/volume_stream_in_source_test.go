package jetbridge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

// tarLikeExecutor stands in for the two things between StreamIn and the pod:
// client-go's stdin copier, which closes the remote stdin when the local
// reader fails and reports the failure to nobody, and the tar that then
// sees an archive that simply ended.
type tarLikeExecutor struct {
	// exit is what tar made of the input it was given; zero is a tar that
	// accepted an archive cut at a member boundary.
	exit   int
	stderr string
	read   bytes.Buffer
}

func (e *tarLikeExecutor) ExecInPod(_ context.Context, _, _, _ string, _ []string,
	stdin io.Reader, _, stderr io.Writer, _ bool, _ ExecAttrs) error {
	_, _ = io.Copy(&e.read, stdin)
	if e.stderr != "" && stderr != nil {
		_, _ = io.WriteString(stderr, e.stderr)
	}
	if e.exit != 0 {
		return &ExecExitError{ExitCode: e.exit}
	}
	return nil
}

// brokenSource delivers its bytes and then fails, as a StreamOut pipe does
// when the exec or the HTTP body behind it dies mid-archive.
func brokenSource(delivered string, err error) io.Reader {
	return io.MultiReader(strings.NewReader(delivered), errReader{err})
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func streamInTo(executor PodExecutor, source io.Reader) error {
	volume := NewDeferredVolume("handle", "worker", executor, "ns", "main", "/mnt/data")
	volume.SetPodName("pod")
	return volume.StreamIn(context.Background(), ".", nil, 0, source)
}

func TestStreamInFailsWhenItsSourceBrokeThoughTarAcceptedWhatArrived(t *testing.T) {
	sourceErr := errors.New("exec stream: error reading from error stream")
	executor := &tarLikeExecutor{}

	err := streamInTo(executor, brokenSource("half an archive", sourceErr))

	if err == nil {
		t.Fatalf("StreamIn reported success for a source that failed after %q: the volume holds a truncated artifact nobody was told about", executor.read.String())
	}
	if !errors.Is(err, sourceErr) {
		t.Fatalf("expected the source's failure, got %v", err)
	}
}

func TestStreamInReportsItsBrokenSourceRatherThanTarsExit(t *testing.T) {
	sourceErr := errors.New("exec stream: error reading from error stream")
	executor := &tarLikeExecutor{exit: 1, stderr: "tar: short read\n"}

	err := streamInTo(executor, brokenSource("", sourceErr))

	if !errors.Is(err, sourceErr) {
		t.Fatalf("expected the source's failure, which is the cause; got only its symptom: %v", err)
	}
	var exit *ExecExitError
	if !errors.As(err, &exit) || exit.ExitCode != 1 {
		t.Fatalf("expected tar's exit to stay on the error, got %v", err)
	}
}

func TestStreamInSaysWhatTarSaidWhenTarFails(t *testing.T) {
	executor := &tarLikeExecutor{exit: 1, stderr: "tar: can't open 'result.json': No space left on device\n"}

	err := streamInTo(executor, strings.NewReader("an archive"))

	var exit *ExecExitError
	if !errors.As(err, &exit) || exit.ExitCode != 1 {
		t.Fatalf("expected tar's exit, got %v", err)
	}
	if !strings.HasPrefix(err.Error(), "stream in via exec: process exited with code 1") {
		t.Fatalf("expected the established prefix, got %q", err)
	}
	if !strings.Contains(err.Error(), "No space left on device") {
		t.Fatalf("expected tar's own words, got %q", err)
	}
}

func TestStreamInKeepsOnlyTheEndOfALongComplaint(t *testing.T) {
	executor := &tarLikeExecutor{exit: 1, stderr: strings.Repeat("tar: noise\n", 4096) + "tar: the last line\n"}

	err := streamInTo(executor, strings.NewReader("an archive"))

	if err == nil || len(err.Error()) > 4096 {
		t.Fatalf("expected a bounded error, got %d bytes", len(err.Error()))
	}
	if !strings.Contains(err.Error(), "tar: the last line") {
		t.Fatalf("expected the end of tar's output, got %q", err)
	}
}

func TestStreamInOfAnIntactSourceSucceeds(t *testing.T) {
	executor := &tarLikeExecutor{}

	if err := streamInTo(executor, strings.NewReader("an archive")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if executor.read.String() != "an archive" {
		t.Fatalf("tar received %q", executor.read.String())
	}
}
