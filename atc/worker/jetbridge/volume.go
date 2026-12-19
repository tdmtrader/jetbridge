package jetbridge

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagerctx"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/compression"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/metric"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/tracing"
	"github.com/klauspost/compress/gzip"
)

// Compile-time check that Volume satisfies runtime.Volume.
var _ runtime.Volume = (*Volume)(nil)

// PodExecutor abstracts exec-ing commands inside a Kubernetes Pod container.
// This allows unit tests to inject a fake without needing a real K8s API server.
// ExecAttrs carries semantic context about an ExecInPod invocation for
// recording as span attributes on the k8s.spdy.exec trace span.
type ExecAttrs struct {
	Purpose         string // e.g. "step-command", "artifact-upload", "cache-upload", "stream-in", "stream-out", "gc-cleanup"
	ArtifactKey     string // artifact store key, when applicable
	VolumeMountPath string // volume mount path, when applicable
	// Accepted, when set, is called once the kubelet has accepted the exec:
	// it upgraded the connection, after which it starts the command. Before
	// it, nothing of the command ran.
	Accepted func()
}

type PodExecutor interface {
	ExecInPod(
		ctx context.Context,
		namespace, podName, containerName string,
		command []string,
		stdin io.Reader,
		stdout, stderr io.Writer,
		tty bool,
		attrs ExecAttrs,
	) error
}

// ExecExitError is returned by PodExecutor when the executed process exits
// with a non-zero status. The ExitCode field holds the process exit code.
type ExecExitError struct {
	ExitCode int
}

func (e *ExecExitError) Error() string {
	return fmt.Sprintf("process exited with code %d", e.ExitCode)
}

// volumeRow is a volume's database row, when it has one, and the cache
// initialisations both volume kinds forward to it. A volume without a row (a
// stub, a deferred volume, a daemon volume made from an IP) initialises
// nothing. Volume wraps each in an operation-duration metric and
// DaemonSetVolume does not, as before.
type volumeRow struct {
	dbVolume db.CreatedVolume
}

func (r volumeRow) InitializeResourceCache(_ context.Context, cache db.ResourceCache) (*db.UsedWorkerResourceCache, error) {
	if r.dbVolume == nil {
		return nil, nil
	}
	return r.dbVolume.InitializeResourceCache(cache)
}

func (r volumeRow) InitializeStreamedResourceCache(_ context.Context, cache db.ResourceCache, sourceWorkerResourceCacheID int) (*db.UsedWorkerResourceCache, error) {
	if r.dbVolume == nil {
		return nil, nil
	}
	return r.dbVolume.InitializeStreamedResourceCache(cache, sourceWorkerResourceCacheID)
}

func (r volumeRow) InitializeTaskCache(_ context.Context, identity atc.TaskCacheIdentity, stepName string, path string, _ bool) error {
	if r.dbVolume == nil {
		return nil
	}
	return r.dbVolume.InitializeTaskCache(identity, stepName, path)
}

// Volume implements runtime.Volume backed by a path inside a Kubernetes Pod.
// Data is streamed in/out by exec-ing tar inside the Pod container.
type Volume struct {
	volumeRow
	handle        string
	workerName    string
	executor      PodExecutor
	podName       string
	namespace     string
	containerName string
	mountPath     string
}

// NewVolume creates a Volume backed by a path inside a Kubernetes Pod.
func NewVolume(
	dbVolume db.CreatedVolume,
	executor PodExecutor,
	podName, namespace, containerName, mountPath string,
) *Volume {
	return &Volume{
		volumeRow:     volumeRow{dbVolume: dbVolume},
		executor:      executor,
		podName:       podName,
		namespace:     namespace,
		containerName: containerName,
		mountPath:     mountPath,
	}
}

// NewStubVolume creates a Volume that acts as a placeholder for resource
// cache tracking. It does not require a db.CreatedVolume since K8s volumes
// are ephemeral emptyDirs managed by the Pod lifecycle.
func NewStubVolume(handle, workerName, mountPath string) *Volume {
	return &Volume{
		handle:     handle,
		workerName: workerName,
		mountPath:  mountPath,
	}
}

// NewDeferredVolume creates a Volume with an executor but without a pod name.
// The pod name is set later via SetPodName when the pod is created in
// Container.Run(). This supports the pattern where FindOrCreateContainer
// creates volumes before the pod exists.
func NewDeferredVolume(handle, workerName string, executor PodExecutor, namespace, containerName, mountPath string) *Volume {
	return &Volume{
		handle:        handle,
		workerName:    workerName,
		executor:      executor,
		namespace:     namespace,
		containerName: containerName,
		mountPath:     mountPath,
	}
}

// SetPodName sets the pod name on a deferred volume. This is called when
// the pod is created in Container.Run(), enabling StreamIn/StreamOut.
func (v *Volume) SetPodName(podName string) {
	v.podName = podName
}

// PodName returns the pod name this volume is bound to, or empty if not yet set.
func (v *Volume) PodName() string {
	return v.podName
}

// MountPath returns the path where this volume is mounted in the container.
func (v *Volume) MountPath() string {
	return v.mountPath
}

// HasExecutor reports whether this Volume has a PodExecutor configured,
// meaning StreamIn/StreamOut can function. Stub volumes without an executor
// cannot perform data streaming.
func (v *Volume) HasExecutor() bool {
	return v.executor != nil
}

func (v *Volume) Handle() string {
	if v.dbVolume != nil {
		return v.dbVolume.Handle()
	}
	return v.handle
}

func (v *Volume) Source() string {
	if v.dbVolume != nil {
		return v.dbVolume.WorkerName()
	}
	return v.workerName
}

func (v *Volume) DBVolume() db.CreatedVolume {
	return v.dbVolume
}

// StreamIn copies data into the Pod by exec-ing `tar xf -` at the target path.
// When compression is non-nil and not raw, the incoming stream is decompressed
// before being piped to tar.
func (v *Volume) StreamIn(ctx context.Context, path string, enc compression.Compression, limitInMB float64, reader io.Reader) error {
	start := time.Now()
	defer func() { metric.RecordVolumeOperationDuration(ctx, time.Since(start), "stream_in") }()

	if v.executor == nil {
		return fmt.Errorf("cannot stream in: volume %s has no executor (stub volume cannot perform I/O)", v.handle)
	}

	logger := lagerctx.FromContext(ctx).Session("volume-stream-in", lager.Data{
		"pod":        v.podName,
		"mount-path": v.mountPath,
		"path":       path,
	})

	ctx, span := tracing.StartSpan(ctx, "k8s.volume.stream-in", tracing.Attrs{
		"pod-name": v.podName,
		"path":     v.resolvedPath(path),
	})
	var spanErr error
	defer func() { tracing.End(span, spanErr) }()

	targetPath := v.resolvedPath(path)

	// If the caller passed a compression encoding, decompress the stream
	// before feeding it to tar. The Streamer sends compressed tar streams
	// and expects StreamIn to decompress them.
	actualReader := reader
	if enc != nil {
		rc, ok := reader.(io.ReadCloser)
		if !ok {
			rc = io.NopCloser(reader)
		}
		decompressed, err := enc.NewReader(rc)
		if err != nil {
			spanErr = err
			return fmt.Errorf("stream in: create decompressor: %w", err)
		}
		defer decompressed.Close()
		actualReader = decompressed
	}

	// The mount root always exists, so an upload to it is a bare tar: no
	// shell in the image is needed, which keeps a distroless volume target
	// working as it always has. A nested destination is created first,
	// including for an empty archive; the path travels as an argument,
	// never as shell source, since artifact paths may carry whitespace or
	// shell metacharacters.
	cmd := streamInCommand(v.mountPath, targetPath)

	// The exec transport copies stdin on a goroutine of its own and, when
	// the reader fails, closes the remote stdin and tells nobody. tar then
	// sees an archive that merely ended: cut inside a member it exits
	// non-zero, cut between members it exits zero. Either way the source's
	// failure is the cause, so it is kept here and outranks tar's verdict.
	source := &streamInSource{reader: actualReader}
	complaint := &tailBuffer{limit: streamInStderrTail}

	err := v.executor.ExecInPod(ctx, v.namespace, v.podName, v.containerName, cmd, source, nil, complaint, false,
		ExecAttrs{Purpose: "stream-in", VolumeMountPath: v.mountPath})
	if sourceErr := source.failure(); sourceErr != nil {
		logger.Error("failed-to-read-stream-in-source", sourceErr)
		spanErr = sourceErr
		if err != nil {
			return fmt.Errorf("stream in: read source: %w (tar in the pod: %w)", sourceErr, err)
		}
		return fmt.Errorf("stream in: read source: %w", sourceErr)
	}
	if err != nil {
		logger.Error("failed-to-stream-in", err, lager.Data{"stderr": complaint.String()})
		spanErr = err
		if said := strings.TrimSpace(complaint.String()); said != "" {
			return fmt.Errorf("stream in via exec: %w: %s", err, said)
		}
		return fmt.Errorf("stream in via exec: %w", err)
	}

	return nil
}

// streamInStderrTail bounds how much of tar's stderr an error carries. tar
// names every member it could not write; the last lines say why it stopped.
const streamInStderrTail = 1024

// streamInSource remembers the first failure of the reader feeding a
// StreamIn. The exec transport reads it on another goroutine.
type streamInSource struct {
	reader io.Reader

	mu  sync.Mutex
	err error
}

func (s *streamInSource) Read(p []byte) (int, error) {
	n, err := s.reader.Read(p)
	if err != nil && err != io.EOF {
		s.mu.Lock()
		if s.err == nil {
			s.err = err
		}
		s.mu.Unlock()
	}
	return n, err
}

func (s *streamInSource) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// tailBuffer keeps the last limit bytes written to it.
type tailBuffer struct {
	limit int

	mu   sync.Mutex
	tail []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tail = append(b.tail, p...)
	if over := len(b.tail) - b.limit; over > 0 {
		b.tail = append(b.tail[:0], b.tail[over:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.tail)
}

// StreamOut extracts data from the Pod by exec-ing `tar cf -` at the target path.
// When compression is non-nil, the tar stream is compressed before being
// returned to the caller. This satisfies the runtime.Artifact contract
// which requires StreamOut to return a compressed tar stream.
//
// DEPRECATED FOR ARTIFACT READS. This method execs into the pod the volume is
// bound to (v.podName), which breaks as soon as the reaper deletes that pod
// after the step's exit-status annotation is written (see
// atc/worker/jetbridge/reaper.go and atc/worker/jetbridge/exec_process.go, annotateExitStatus).
//
// Step producers wrap their output volumes via Worker.ArtifactFromVolume
// before registering in build.Repository, so downstream StreamOut calls
// dispatch to *DaemonSetVolume.StreamOut (HTTP to the node's DaemonSet pod)
// instead of this exec-backed implementation.
//
// This method remains only to satisfy the runtime.Volume interface and to
// support unit tests that exercise the exec path directly. A production worker
// never reaches it for an artifact read: validateK8sRuntime
// (atc/atccmd/run_flags.go) refuses a web whose K8s runtime has no artifact
// daemon host path, so every production worker has the storage backend that
// does the wrapping; only a test's worker has none.
func (v *Volume) StreamOut(ctx context.Context, path string, enc compression.Compression) (io.ReadCloser, error) {
	if v.executor == nil {
		return nil, fmt.Errorf("cannot stream out: volume %s has no executor (stub volume cannot perform I/O)", v.handle)
	}

	logger := lagerctx.FromContext(ctx).Session("volume-stream-out", lager.Data{
		"pod":        v.podName,
		"mount-path": v.mountPath,
		"path":       path,
	})

	ctx, span := tracing.StartSpan(ctx, "k8s.volume.stream-out", tracing.Attrs{
		"pod-name": v.podName,
		"path":     v.resolvedPath(path),
	})

	// For root path ("."/empty), tar the entire mount directory.
	// For sub-paths, tar relative to the mount root so that both files
	// and directories work correctly (tar cf - -C /mount file.yml).
	var cmd []string
	if path == "." || path == "" {
		cmd = []string{"tar", "cf", "-", "-C", v.mountPath, "."}
	} else {
		cmd = []string{"tar", "cf", "-", "-C", v.mountPath, path}
	}

	pr, pw := io.Pipe()

	needsCompression := enc != nil

	go func() {
		var tarDest io.Writer = pw
		var compressor io.WriteCloser

		if needsCompression {
			compressor = newCompressWriter(pw)
			tarDest = compressor
		}

		err := v.executor.ExecInPod(ctx, v.namespace, v.podName, v.containerName, cmd, nil, tarDest, nil, false,
			ExecAttrs{Purpose: "stream-out", VolumeMountPath: v.mountPath})
		if err != nil {
			logger.Error("failed-to-stream-out", err)
		}

		// Close the compressor first to flush any buffered data and write
		// the compression footer, then close the pipe.
		if compressor != nil {
			if closeErr := compressor.Close(); closeErr != nil && err == nil {
				err = closeErr
			}
		}

		// End the span in the goroutine that owns it to avoid a data race
		// with the caller's deferred span cleanup.
		tracing.End(span, err)
		pw.CloseWithError(err)
	}()

	return pr, nil
}

// newCompressWriter wraps w in the one stream codec, gzip, which is what the
// Streamer's compression.Compression decodes on the other side.
func newCompressWriter(w io.Writer) io.WriteCloser {
	return gzip.NewWriter(w)
}

func (v *Volume) resolvedPath(path string) string {
	if path == "." || path == "" {
		return v.mountPath
	}
	return filepath.Join(v.mountPath, path)
}

func (v *Volume) InitializeResourceCache(ctx context.Context, cache db.ResourceCache) (*db.UsedWorkerResourceCache, error) {
	start := time.Now()
	defer func() { metric.RecordVolumeOperationDuration(ctx, time.Since(start), "initialize") }()
	return v.volumeRow.InitializeResourceCache(ctx, cache)
}

func (v *Volume) InitializeStreamedResourceCache(ctx context.Context, cache db.ResourceCache, sourceWorkerResourceCacheID int) (*db.UsedWorkerResourceCache, error) {
	start := time.Now()
	defer func() { metric.RecordVolumeOperationDuration(ctx, time.Since(start), "initialize") }()
	return v.volumeRow.InitializeStreamedResourceCache(ctx, cache, sourceWorkerResourceCacheID)
}

func (v *Volume) InitializeTaskCache(ctx context.Context, identity atc.TaskCacheIdentity, stepName string, path string, privileged bool) error {
	start := time.Now()
	defer func() { metric.RecordVolumeOperationDuration(ctx, time.Since(start), "initialize") }()
	return v.volumeRow.InitializeTaskCache(ctx, identity, stepName, path, privileged)
}

// streamInCommand is the argv StreamIn execs to unpack a tar stream at
// target. Only a destination below the mount root needs creating, and only
// that form needs sh.
func streamInCommand(mountPath, target string) []string {
	if target == mountPath {
		return []string{"tar", "xf", "-", "-C", target}
	}
	return []string{"sh", "-c", `mkdir -p -- "$1" && exec tar xf - -C "$1"`, "stream-in", target}
}
