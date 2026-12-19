package hangar

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	DefaultMaxTreeEntries      int64 = 100_000
	DefaultMaxTreeContentBytes int64 = 10 << 30
	maxTreePathBytes           int64 = 4096
	maxTreeSymlinkTargetBytes  int64 = 4096
)

const tarBlockBytes int64 = 512

// TreeAttributes describe one stored tree: its complete ref, its stored and
// logical sizes, and when the object was created.
type TreeAttributes struct {
	Ref          TreeRef   `json:"ref"`
	StoredBytes  int64     `json:"stored_bytes"`
	LogicalBytes int64     `json:"logical_bytes"`
	CreatedAt    time.Time `json:"created_at"`
}

// TreeLimits are the logical admission limits for a tree archive.
// They are intentionally distinct from the derived physical tar byte bound:
// lowering MaxContentBytes to one byte must reject a two-byte file even though
// both archives fit inside the tar transport envelope.
type TreeLimits struct {
	MaxContentBytes int64
	MaxEntries      int64
}

func (limits TreeLimits) validate() error {
	if limits.MaxContentBytes <= 0 {
		return errors.New("hangar: maximum content bytes must be positive")
	}
	if limits.MaxEntries <= 0 {
		return errors.New("hangar: maximum entries must be positive")
	}
	return nil
}

// ValidateArchiveLimits streams an archive once and enforces the same logical
// entry and regular-content accounting used by Canonicalizer. Implicit parent
// directories count as entries, so a non-canonical nested path cannot evade an
// entry limit by omitting directory headers.
func ValidateArchiveLimits(ctx context.Context, source io.Reader, limits TreeLimits) error {
	if source == nil {
		return errors.New("hangar: archive reader is required")
	}
	if err := limits.validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	reader, err := newArchiveAdmission(ctx, source, limits.MaxContentBytes, limits.MaxEntries)
	if err != nil {
		return err
	}
	materialized := make(map[string]capturedEntry)
	seenHeaders := make(map[string]struct{})
	var contentBytes int64
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("hangar: read admitted archive: %w", err)
		}
		if err := validateHeader(header); err != nil {
			return err
		}
		if _, exists := seenHeaders[header.Name]; exists {
			return fmt.Errorf("hangar: duplicate canonical path %q", header.Name)
		}
		seenHeaders[header.Name] = struct{}{}
		kind := headerKind(header.Typeflag)
		planned, err := planMaterialization(header.Name, kind, materialized)
		if err != nil {
			return err
		}
		if int64(len(materialized)) > limits.MaxEntries-int64(len(planned)) {
			return fmt.Errorf("%w: archive exceeds entry limit of %d", ErrLimitExceeded, limits.MaxEntries)
		}
		for _, entry := range planned {
			materialized[entry.name] = capturedEntry{name: entry.name, kind: extractedDirectory}
		}
		materialized[header.Name] = capturedEntry{name: header.Name, kind: kind}

		if kind == extractedSymlink {
			if _, err := cleanSymlinkTarget(header.Name, header.Linkname); err != nil {
				return err
			}
		}
		if kind != extractedRegular {
			continue
		}
		if contentBytes > limits.MaxContentBytes-header.Size {
			return fmt.Errorf("%w: archive exceeds regular content limit of %d bytes", ErrLimitExceeded, limits.MaxContentBytes)
		}
		contentBytes += header.Size
		copied, err := io.Copy(io.Discard, contextReader{ctx: ctx, reader: reader})
		if err != nil {
			return fmt.Errorf("hangar: read regular content for %q: %w", header.Name, err)
		}
		if copied != header.Size {
			return fmt.Errorf("hangar: regular file %q is truncated: copied %d of %d bytes", header.Name, copied, header.Size)
		}
	}
}

// CanonicalArchiveByteLimit derives a checked transport bound from the
// logical canonicalizer limits. Canonical GNU tar includes headers, padding,
// optional GNU long-name/long-link records, and a two-block trailer in
// addition to regular-file content. The result deliberately overestimates by
// allowing both long-string records and content padding for every entry.
func CanonicalArchiveByteLimit(maxContentBytes, maxEntries int64) (int64, error) {
	if maxContentBytes <= 0 {
		return 0, errors.New("hangar: maximum content bytes must be positive")
	}
	if maxEntries <= 0 {
		return 0, errors.New("hangar: maximum entries must be positive")
	}
	roundBlock := func(value int64) (int64, error) {
		if value < 0 || value > math.MaxInt64-(tarBlockBytes-1) {
			return 0, errors.New("hangar: canonical archive bound overflows")
		}
		return ((value + tarBlockBytes - 1) / tarBlockBytes) * tarBlockBytes, nil
	}
	longNamePayload, err := roundBlock(maxTreePathBytes + 1)
	if err != nil {
		return 0, err
	}
	longLinkPayload, err := roundBlock(maxTreeSymlinkTargetBytes + 1)
	if err != nil {
		return 0, err
	}
	perEntry := tarBlockBytes + tarBlockBytes + longNamePayload + tarBlockBytes + longLinkPayload + (tarBlockBytes - 1)
	if maxEntries > (math.MaxInt64-2*tarBlockBytes)/perEntry {
		return 0, errors.New("hangar: canonical archive bound overflows")
	}
	overhead := maxEntries*perEntry + 2*tarBlockBytes
	if maxContentBytes > math.MaxInt64-overhead {
		return 0, errors.New("hangar: canonical archive bound overflows")
	}
	return maxContentBytes + overhead, nil
}

type archiveAdmission struct {
	reader   *tar.Reader
	physical *physicalArchiveReader
	finished bool
}

func newArchiveAdmission(ctx context.Context, source io.Reader, maxContentBytes, maxEntries int64) (*archiveAdmission, error) {
	limit, err := CanonicalArchiveByteLimit(maxContentBytes, maxEntries)
	if err != nil {
		if maxContentBytes <= 0 || maxEntries <= 0 {
			return nil, err
		}
		// A logical limit near MaxInt64 can overflow once bounded tar overhead
		// is added. Saturating the internal reader cap preserves a finite,
		// non-wrapping admission bound while the public derivation still reports
		// that no exact int64 transport bound can represent the configuration.
		limit = math.MaxInt64
	}
	physical := &physicalArchiveReader{
		reader:    contextReader{ctx: ctx, reader: source},
		remaining: limit,
		limit:     limit,
	}
	return &archiveAdmission{reader: tar.NewReader(physical), physical: physical}, nil
}

func (admission *archiveAdmission) Next() (*tar.Header, error) {
	if admission.finished {
		return nil, io.EOF
	}
	header, err := admission.reader.Next()
	if !errors.Is(err, io.EOF) {
		return header, err
	}
	admission.finished = true
	var trailing [1]byte
	n, probeErr := admission.physical.Read(trailing[:])
	if n != 0 {
		return nil, errors.New("hangar: archive contains trailing data after the tar terminator")
	}
	if errors.Is(probeErr, io.EOF) {
		return nil, io.EOF
	}
	if probeErr != nil {
		return nil, fmt.Errorf("hangar: inspect archive terminator: %w", probeErr)
	}
	return nil, errors.New("hangar: inspect archive terminator: reader made no progress")
}

func (admission *archiveAdmission) Read(buffer []byte) (int, error) {
	return admission.reader.Read(buffer)
}

type physicalArchiveReader struct {
	reader    io.Reader
	remaining int64
	limit     int64
}

func (reader *physicalArchiveReader) Read(buffer []byte) (int, error) {
	if len(buffer) == 0 {
		return 0, nil
	}
	if reader.remaining == 0 {
		var probe [1]byte
		n, err := reader.reader.Read(probe[:])
		if n != 0 {
			return 0, fmt.Errorf("%w: archive exceeds physical byte limit of %d", ErrLimitExceeded, reader.limit)
		}
		return 0, err
	}
	if int64(len(buffer)) > reader.remaining {
		buffer = buffer[:reader.remaining]
	}
	n, err := reader.reader.Read(buffer)
	reader.remaining -= int64(n)
	return n, err
}

// Canonicalizer safely materializes a tar stream and emits its deterministic
// filesystem-tree representation. Zero limits select the secure defaults.
//
// Tree paths form a bytewise POSIX namespace. Tree storage execution
// is supported on Linux and Darwin; Windows is not a storage execution target.
// Host filesystems that alias distinct POSIX names fail closed at extraction.
type Canonicalizer struct {
	MaxEntries      int64
	MaxContentBytes int64

	// TempDir selects the parent of the private capture directory. It is useful
	// for constraining storage and observing cleanup; an empty value uses the
	// operating system's default temporary directory.
	TempDir string

	removeAll             func(string) error
	beforeMaterialize     func(*os.Root, string) error
	beforeSpoolSeal       func(*os.Root, *os.File) error
	afterSpoolSeal        func(*os.Root, *os.File) error
	beforeCanonicalOpen   func(*os.Root, string) error
	beforePreEmitVerify   func(*os.Root) error
	beforePostEmitVerify  func(*os.Root) error
	beforeCaptureBoundary func(*os.Root, string) error
	beforeAnchoredCleanup func(*os.Root) error
}

// CapturedTree owns both its extracted root and canonical archive. Call Close
// when neither is needed; Close is safe to call repeatedly. Capture verifies
// the returned object paths at its success boundary. Same-UID mutation of those
// paths after Capture returns is outside the object-path API guarantee; Close
// still wipes the originally captured directory through its anchored handle.
type CapturedTree struct {
	Root        string
	ArchivePath string
	Digest      Digest
	ByteSize    int64
	FileCount   int64

	privateRoot         string
	closeMu             sync.Mutex
	closed              bool
	rootedWiped         bool
	captureRoot         *os.Root
	materializationRoot *os.Root
	closeRoot           func(*os.Root) error
	removeAll           func(string) error
}

func (t *CapturedTree) Close() error {
	if t == nil {
		return nil
	}
	t.closeMu.Lock()
	defer t.closeMu.Unlock()
	if t.closed || t.privateRoot == "" {
		return nil
	}
	var materializationCloseErr error
	if t.materializationRoot != nil {
		materializationCloseErr = t.materializationRoot.Close()
		t.materializationRoot = nil
	}
	if !t.rootedWiped && t.captureRoot != nil {
		if err := wipeCaptureRoot(t.captureRoot); err != nil {
			return err
		}
		t.rootedWiped = true
	}
	var closeErr error
	if t.captureRoot != nil {
		root := t.captureRoot
		t.captureRoot = nil
		closeRoot := t.closeRoot
		if closeRoot == nil {
			closeRoot = (*os.Root).Close
		}
		closeErr = closeRoot(root)
	}
	removeAll := t.removeAll
	if removeAll == nil {
		removeAll = os.RemoveAll
	}
	removeErr := removeAll(t.privateRoot)
	if removeErr == nil {
		t.closed = true
	}
	return errors.Join(materializationCloseErr, closeErr, removeErr)
}

// Capture extracts rawTar into a private directory, emits a canonical tar next
// to it, and hashes the exact emitted bytes. No caller-visible ownership is
// transferred unless all extraction and canonicalization steps succeed.
// Cancellation between Read calls is cooperative for an arbitrary io.Reader.
// When rawTar is an io.ReadCloser, cancellation closes it to unblock Read; an
// ordinary successful capture does not close caller-owned input.

// CanonicalizerTempPrefix is the prefix of every private capture directory this
// canonicalizer spools into its configured temporary parent.
//
// It is exported because a process that owns the temporary parent has to be
// able to recognise what a KILLED capture left behind: the directory is removed
// by CapturedTree.Close, and a SIGKILL before that leaves an assembled
// canonical.tar in the volume with nothing to sweep it.
const CanonicalizerTempPrefix = "hangar-tree-"

func (c Canonicalizer) Capture(ctx context.Context, rawTar io.Reader) (tree *CapturedTree, err error) {
	if rawTar == nil {
		return nil, errors.New("hangar: tar reader is required")
	}
	maxEntries, maxContent, err := c.limits()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scratchPath, err := resolveConfiguredScratchPath(c.TempDir)
	if err != nil {
		return nil, err
	}

	privateRoot, err := os.MkdirTemp(scratchPath, CanonicalizerTempPrefix)
	if err != nil {
		return nil, fmt.Errorf("hangar: create private capture directory: %w", err)
	}
	removeAll := c.removeAll
	if removeAll == nil {
		removeAll = os.RemoveAll
	}
	var captureRoot *os.Root
	var extractionRoot *os.Root
	var spool *os.File
	var archive *os.File
	defer func() {
		if tree != nil && err == nil {
			return
		}
		tree = nil
		if archive != nil {
			err = errors.Join(err, archive.Close())
		}
		if spool != nil {
			err = errors.Join(err, spool.Close())
		}
		if extractionRoot != nil {
			err = errors.Join(err, extractionRoot.Close())
		}
		if captureRoot != nil {
			if c.beforeAnchoredCleanup != nil {
				err = errors.Join(err, c.beforeAnchoredCleanup(captureRoot))
			}
			err = errors.Join(err, wipeCaptureRoot(captureRoot), captureRoot.Close())
		}
		err = errors.Join(err, removeAll(privateRoot))
	}()
	stopCancelClose := closeReadCloserOnCancel(ctx, rawTar)
	defer stopCancelClose()

	captureRoot, err = os.OpenRoot(privateRoot)
	if err != nil {
		return nil, fmt.Errorf("hangar: anchor private capture directory: %w", err)
	}
	captureInfo, err := captureRoot.Stat(".")
	if err != nil {
		return nil, fmt.Errorf("hangar: stat private capture directory: %w", err)
	}
	if err := captureRoot.Mkdir("root", 0700); err != nil {
		return nil, fmt.Errorf("hangar: create extraction root: %w", err)
	}
	extractionRoot, err = captureRoot.OpenRoot("root")
	if err != nil {
		return nil, fmt.Errorf("hangar: open extraction root: %w", err)
	}
	extractionInfo, err := extractionRoot.Stat(".")
	if err != nil {
		return nil, fmt.Errorf("hangar: stat extraction root: %w", err)
	}
	spool, err = captureRoot.OpenFile("content.spool", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, fmt.Errorf("hangar: create content spool: %w", err)
	}
	if err := spool.Chmod(0600); err != nil {
		return nil, fmt.Errorf("hangar: normalize content spool: %w", err)
	}
	index, err := extractTar(ctx, rawTar, extractionRoot, spool, maxEntries, maxContent, c.beforeMaterialize)
	if err != nil {
		return nil, err
	}
	if c.beforeSpoolSeal != nil {
		if err := c.beforeSpoolSeal(captureRoot, spool); err != nil {
			return nil, fmt.Errorf("hangar: before sealing content spool: %w", err)
		}
	}
	writableSpool := spool
	spool = nil
	spool, err = sealContentSpool(captureRoot, writableSpool, index)
	if err != nil {
		return nil, err
	}
	if c.afterSpoolSeal != nil {
		if err := c.afterSpoolSeal(captureRoot, spool); err != nil {
			return nil, fmt.Errorf("hangar: after sealing content spool: %w", err)
		}
	}
	if err := validateSpoolContents(ctx, spool, index); err != nil {
		return nil, fmt.Errorf("hangar: verify sealed content spool: %w", err)
	}
	if c.beforePreEmitVerify != nil {
		if err := c.beforePreEmitVerify(extractionRoot); err != nil {
			return nil, fmt.Errorf("hangar: before pre-emission verification: %w", err)
		}
	}
	if err := verifyCaptureIndex(ctx, extractionRoot, index, maxEntries); err != nil {
		return nil, fmt.Errorf("hangar: verify captured tree before emission: %w", err)
	}

	archive, err = captureRoot.OpenFile("canonical.tar", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, fmt.Errorf("hangar: create canonical archive: %w", err)
	}
	if err := archive.Chmod(0600); err != nil {
		return nil, fmt.Errorf("hangar: normalize canonical archive: %w", err)
	}
	digest, byteSize, err := writeCanonicalTar(ctx, archive, spool, extractionRoot, index, c.beforeCanonicalOpen)
	if err != nil {
		return nil, err
	}
	archiveInfo, err := archive.Stat()
	if err != nil {
		return nil, fmt.Errorf("hangar: stat canonical archive: %w", err)
	}
	if err := archive.Close(); err != nil {
		return nil, fmt.Errorf("hangar: close canonical archive: %w", err)
	}
	archive = nil
	if c.beforePostEmitVerify != nil {
		if err := c.beforePostEmitVerify(extractionRoot); err != nil {
			return nil, fmt.Errorf("hangar: before post-emission verification: %w", err)
		}
	}
	if err := verifyCaptureIndex(ctx, extractionRoot, index, maxEntries); err != nil {
		return nil, fmt.Errorf("hangar: verify captured tree after emission: %w", err)
	}
	if err := spool.Close(); err != nil {
		return nil, fmt.Errorf("hangar: close content spool: %w", err)
	}
	spool = nil
	if c.beforeCaptureBoundary != nil {
		if err := c.beforeCaptureBoundary(captureRoot, privateRoot); err != nil {
			return nil, fmt.Errorf("hangar: before capture boundary verification: %w", err)
		}
	}
	if err := verifyCaptureBoundary(captureRoot, captureInfo, extractionRoot, extractionInfo, archiveInfo, privateRoot); err != nil {
		return nil, err
	}
	if err := verifyCaptureIndex(ctx, extractionRoot, index, maxEntries); err != nil {
		return nil, fmt.Errorf("hangar: verify captured tree at success boundary: %w", err)
	}
	if err := verifyCanonicalArchive(ctx, captureRoot, archiveInfo, privateRoot, byteSize, digest); err != nil {
		return nil, fmt.Errorf("hangar: verify returned canonical archive: %w", err)
	}
	rootPath := filepath.Join(privateRoot, "root")
	archivePath := filepath.Join(privateRoot, "canonical.tar")
	tree = &CapturedTree{
		Root:                rootPath,
		ArchivePath:         archivePath,
		Digest:              digest,
		ByteSize:            byteSize,
		FileCount:           int64(len(index.entries)),
		privateRoot:         privateRoot,
		captureRoot:         captureRoot,
		materializationRoot: extractionRoot,
		removeAll:           removeAll,
	}
	captureRoot = nil
	extractionRoot = nil
	return tree, nil
}

func closeReadCloserOnCancel(ctx context.Context, reader io.Reader) func() {
	closer, ok := reader.(io.ReadCloser)
	if !ok {
		return func() {}
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		_ = closer.Close()
	})
	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			if !stop() {
				<-done
			}
		})
	}
}

func (c Canonicalizer) limits() (int64, int64, error) {
	maxEntries := c.MaxEntries
	if maxEntries == 0 {
		maxEntries = DefaultMaxTreeEntries
	}
	if maxEntries < 0 {
		return 0, 0, errors.New("hangar: maximum entries must be positive")
	}
	maxContent := c.MaxContentBytes
	if maxContent == 0 {
		maxContent = DefaultMaxTreeContentBytes
	}
	if maxContent < 0 {
		return 0, 0, errors.New("hangar: maximum content bytes must be positive")
	}
	return maxEntries, maxContent, nil
}

// ValidateTempDir verifies that a configured tree scratch parent exists
// and cannot be replaced or populated by an unrelated local user. An empty
// value preserves the Canonicalizer's legacy os.TempDir behavior.
func ValidateTempDir(tempDir string) error {
	if tempDir == "" {
		return nil
	}
	info, err := os.Stat(tempDir)
	if err != nil {
		return fmt.Errorf("hangar: inspect trusted temporary parent %q: %w", tempDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("hangar: trusted temporary parent %q is not a directory", tempDir)
	}
	if info.Mode().Perm()&0022 != 0 && info.Mode()&os.ModeSticky == 0 {
		return fmt.Errorf("hangar: trusted temporary parent %q is group- or other-writable without the sticky bit", tempDir)
	}
	return nil
}

func resolveConfiguredScratchPath(scratchPath string) (string, error) {
	if scratchPath == "" {
		scratchPath = os.TempDir()
	}
	absolute, err := filepath.Abs(scratchPath)
	if err != nil {
		return "", fmt.Errorf("hangar: resolve temporary parent %q: %w", scratchPath, err)
	}
	if err := ValidateTempDir(absolute); err != nil {
		return "", err
	}
	return absolute, nil
}

func wipeCaptureRoot(root *os.Root) error {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return fmt.Errorf("hangar: list anchored capture directory for cleanup: %w", err)
	}
	var cleanupErr error
	for _, entry := range entries {
		if err := root.RemoveAll(entry.Name()); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("hangar: remove anchored capture path %q: %w", entry.Name(), err))
		}
	}
	return cleanupErr
}

type extractedKind uint8

const (
	extractedRegular extractedKind = iota + 1
	extractedDirectory
	extractedSymlink
)

type capturedEntry struct {
	name        string
	kind        extractedKind
	mode        int64
	target      string
	size        int64
	spoolOffset int64
	contentHash [sha256.Size]byte
	info        fs.FileInfo
}

type captureIndex struct {
	entries   map[string]capturedEntry
	spoolSize int64
}

func extractTar(
	ctx context.Context,
	rawTar io.Reader,
	root *os.Root,
	spool *os.File,
	maxEntries int64,
	maxContent int64,
	beforeMaterialize func(*os.Root, string) error,
) (*captureIndex, error) {
	tr, err := newArchiveAdmission(ctx, rawTar, maxContent, maxEntries)
	if err != nil {
		return nil, err
	}
	seenHeaders := make(map[string]struct{})
	index := &captureIndex{entries: make(map[string]capturedEntry)}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return index, nil
		}
		if err != nil {
			return nil, fmt.Errorf("hangar: read tar header: %w", err)
		}
		if err := validateHeader(hdr); err != nil {
			return nil, err
		}
		name := hdr.Name
		if _, exists := seenHeaders[name]; exists {
			return nil, fmt.Errorf("hangar: duplicate canonical path %q", name)
		}
		seenHeaders[name] = struct{}{}
		kind := headerKind(hdr.Typeflag)
		planned, err := planMaterialization(name, kind, index.entries)
		if err != nil {
			return nil, err
		}
		if int64(len(index.entries))+int64(len(planned)) > maxEntries {
			return nil, fmt.Errorf("%w: archive exceeds entry limit of %d", ErrLimitExceeded, maxEntries)
		}
		for _, plannedEntry := range planned {
			if plannedEntry.name == name {
				continue
			}
			entry, err := materializeDirectory(root, plannedEntry.name, beforeMaterialize)
			if err != nil {
				return nil, fmt.Errorf("hangar: extract implicit directory %q: %w", plannedEntry.name, err)
			}
			index.entries[entry.name] = entry
		}

		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			entry, err := extractRegular(ctx, tr, root, spool, hdr, maxContent, index.spoolSize, beforeMaterialize)
			if err != nil {
				return nil, err
			}
			index.entries[name] = entry
			index.spoolSize += entry.size
		case tar.TypeDir:
			isNew := isPlanned(planned, name)
			if isNew {
				entry, err := materializeDirectory(root, name, beforeMaterialize)
				if err != nil {
					return nil, fmt.Errorf("hangar: extract directory %q: %w", name, err)
				}
				index.entries[name] = entry
			} else {
				info, err := normalizeExistingDirectory(root, name)
				if err != nil {
					return nil, fmt.Errorf("hangar: extract directory %q: %w", name, err)
				}
				captured := index.entries[name]
				if !os.SameFile(captured.info, info) {
					return nil, fmt.Errorf("hangar: implicit directory %q changed before explicit header", name)
				}
			}
		case tar.TypeSymlink:
			target, err := cleanSymlinkTarget(name, hdr.Linkname)
			if err != nil {
				return nil, err
			}
			if beforeMaterialize != nil {
				if err := beforeMaterialize(root, name); err != nil {
					return nil, fmt.Errorf("hangar: before materializing %q: %w", name, err)
				}
			}
			if err := validateHostParents(root, name); err != nil {
				return nil, err
			}
			if err := ensureUnmaterialized(root, name); err != nil {
				return nil, err
			}
			if err := root.Symlink(target, name); err != nil {
				if errors.Is(err, fs.ErrExist) {
					return nil, hostEquivalentCollision(name, err)
				}
				return nil, fmt.Errorf("hangar: create symlink %q: %w", name, err)
			}
			info, err := root.Lstat(name)
			if err != nil {
				return nil, fmt.Errorf("hangar: stat symlink %q: %w", name, err)
			}
			index.entries[name] = capturedEntry{
				name: name, kind: extractedSymlink, mode: 0777, target: target, info: info,
			}
		}
	}
}

func isPlanned(planned []materialization, name string) bool {
	return slices.ContainsFunc(planned, func(entry materialization) bool {
		return entry.name == name
	})
}

type materialization struct {
	name string
}

func headerKind(typeflag byte) extractedKind {
	switch typeflag {
	case tar.TypeReg, tar.TypeRegA:
		return extractedRegular
	case tar.TypeDir:
		return extractedDirectory
	case tar.TypeSymlink:
		return extractedSymlink
	default:
		panic("validated tar type is unsupported")
	}
}

func planMaterialization(name string, kind extractedKind, materialized map[string]capturedEntry) ([]materialization, error) {
	segments := strings.Split(name, "/")
	planned := make([]materialization, 0, len(segments))
	for i := 1; i < len(segments); i++ {
		parent := strings.Join(segments[:i], "/")
		if existing, found := materialized[parent]; found {
			if existing.kind == extractedSymlink {
				return nil, fmt.Errorf("hangar: path %q has symlink parent %q", name, parent)
			}
			if existing.kind != extractedDirectory {
				return nil, fmt.Errorf("hangar: path %q has non-directory parent %q", name, parent)
			}
			continue
		}
		planned = append(planned, materialization{name: parent})
	}
	if existing, found := materialized[name]; found {
		if existing.kind == extractedDirectory && kind == extractedDirectory {
			return planned, nil
		}
		return nil, fmt.Errorf("hangar: path %q conflicts with an already materialized path", name)
	}
	return append(planned, materialization{name: name}), nil
}

func ensureUnmaterialized(root *os.Root, name string) error {
	_, err := root.Lstat(name)
	if err == nil {
		return hostEquivalentCollision(name, fs.ErrExist)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("hangar: inspect unmaterialized path %q: %w", name, err)
}

func hostEquivalentCollision(name string, err error) error {
	return fmt.Errorf("hangar: host-equivalent collision at POSIX path %q: %w", name, err)
}

func materializeDirectory(root *os.Root, name string, beforeMaterialize func(*os.Root, string) error) (capturedEntry, error) {
	if beforeMaterialize != nil {
		if err := beforeMaterialize(root, name); err != nil {
			return capturedEntry{}, fmt.Errorf("hangar: before materializing %q: %w", name, err)
		}
	}
	if err := validateHostParents(root, name); err != nil {
		return capturedEntry{}, err
	}
	if err := ensureUnmaterialized(root, name); err != nil {
		return capturedEntry{}, err
	}
	if err := root.Mkdir(name, 0755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return capturedEntry{}, hostEquivalentCollision(name, err)
		}
		return capturedEntry{}, err
	}
	info, err := normalizeExistingDirectory(root, name)
	if err != nil {
		return capturedEntry{}, err
	}
	return capturedEntry{name: name, kind: extractedDirectory, mode: 0755, info: info}, nil
}

func validateHostParents(root *os.Root, name string) error {
	segments := strings.Split(name, "/")
	for i := 1; i < len(segments); i++ {
		parent := strings.Join(segments[:i], "/")
		info, err := root.Lstat(parent)
		if err != nil {
			return fmt.Errorf("hangar: inspect parent %q for %q: %w", parent, name, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("hangar: path %q has symlink parent %q", name, parent)
		}
		if !info.IsDir() {
			return fmt.Errorf("hangar: path %q has non-directory parent %q", name, parent)
		}
	}
	return nil
}

func normalizeExistingDirectory(root *os.Root, name string) (fs.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("path is not the materialized directory")
	}
	directory, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	openedInfo, statErr := directory.Stat()
	if statErr == nil && (!openedInfo.IsDir() || !os.SameFile(info, openedInfo)) {
		statErr = errors.New("directory changed while opening")
	}
	chmodErr := error(nil)
	if statErr == nil {
		chmodErr = directory.Chmod(0755)
	}
	if err := errors.Join(statErr, chmodErr, directory.Close()); err != nil {
		return nil, err
	}
	return openedInfo, nil
}

func extractRegular(
	ctx context.Context,
	tr io.Reader,
	root *os.Root,
	spool *os.File,
	hdr *tar.Header,
	maxContent int64,
	spoolOffset int64,
	beforeMaterialize func(*os.Root, string) error,
) (capturedEntry, error) {
	remaining := maxContent - spoolOffset
	if remaining < 0 {
		return capturedEntry{}, fmt.Errorf("%w: archive exceeds regular content limit of %d bytes", ErrLimitExceeded, maxContent)
	}
	if hdr.Size > remaining {
		return capturedEntry{}, fmt.Errorf("%w: archive exceeds regular content limit of %d bytes", ErrLimitExceeded, maxContent)
	}
	if beforeMaterialize != nil {
		if err := beforeMaterialize(root, hdr.Name); err != nil {
			return capturedEntry{}, fmt.Errorf("hangar: before materializing %q: %w", hdr.Name, err)
		}
	}
	if err := validateHostParents(root, hdr.Name); err != nil {
		return capturedEntry{}, err
	}
	if err := ensureUnmaterialized(root, hdr.Name); err != nil {
		return capturedEntry{}, err
	}
	file, err := root.OpenFile(hdr.Name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return capturedEntry{}, hostEquivalentCollision(hdr.Name, err)
		}
		return capturedEntry{}, fmt.Errorf("hangar: create regular file %q: %w", hdr.Name, err)
	}
	info, statErr := file.Stat()
	if statErr == nil && !info.Mode().IsRegular() {
		statErr = errors.New("created descriptor is not a regular file")
	}
	mode := os.FileMode(0644)
	if hdr.Mode&0111 != 0 {
		mode = 0755
	}
	chmodErr := error(nil)
	if statErr == nil {
		chmodErr = file.Chmod(mode)
	}
	if err := errors.Join(statErr, chmodErr); err != nil {
		return capturedEntry{}, errors.Join(fmt.Errorf("hangar: validate regular file %q: %w", hdr.Name, err), file.Close())
	}
	currentOffset, err := spool.Seek(0, io.SeekCurrent)
	if err != nil {
		return capturedEntry{}, errors.Join(fmt.Errorf("hangar: inspect content spool offset: %w", err), file.Close())
	}
	if currentOffset != spoolOffset {
		return capturedEntry{}, errors.Join(fmt.Errorf("hangar: content spool offset changed from %d to %d", spoolOffset, currentOffset), file.Close())
	}

	reader := io.Reader(contextReader{ctx: ctx, reader: tr})
	if remaining != int64(^uint64(0)>>1) {
		reader = io.LimitReader(reader, remaining+1)
	}
	contentHasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(file, spool, contentHasher), reader)
	finalInfo, statErr := file.Stat()
	closeErr := file.Close()
	if copyErr != nil {
		return capturedEntry{}, fmt.Errorf("hangar: extract regular file %q: %w", hdr.Name, errors.Join(copyErr, statErr, closeErr))
	}
	if err := errors.Join(statErr, closeErr); err != nil {
		return capturedEntry{}, fmt.Errorf("hangar: close regular file %q: %w", hdr.Name, err)
	}
	if written > remaining {
		return capturedEntry{}, fmt.Errorf("%w: archive exceeds regular content limit of %d bytes", ErrLimitExceeded, maxContent)
	}
	if written != hdr.Size {
		return capturedEntry{}, fmt.Errorf("hangar: regular file %q is truncated: copied %d of %d bytes", hdr.Name, written, hdr.Size)
	}
	entry := capturedEntry{
		name: hdr.Name, kind: extractedRegular, mode: int64(mode), size: written,
		spoolOffset: spoolOffset, info: finalInfo,
	}
	copy(entry.contentHash[:], contentHasher.Sum(nil))
	return entry, nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.reader.Read(p)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return n, ctxErr
	}
	return n, err
}
