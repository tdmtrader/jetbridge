package hangar

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

func verifyCaptureBoundary(
	captureRoot *os.Root,
	captureInfo fs.FileInfo,
	extractionRoot *os.Root,
	extractionInfo fs.FileInfo,
	archiveInfo fs.FileInfo,
	privateRoot string,
) error {
	anchoredCaptureInfo, err := captureRoot.Stat(".")
	if err != nil {
		return fmt.Errorf("hangar: verify capture path identity through anchored handle: %w", err)
	}
	pathCaptureInfo, err := os.Lstat(privateRoot)
	if err != nil {
		return fmt.Errorf("hangar: verify capture path identity at %q: %w", privateRoot, err)
	}
	if !os.SameFile(captureInfo, anchoredCaptureInfo) || !os.SameFile(captureInfo, pathCaptureInfo) {
		return errors.New("hangar: capture path identity changed before success")
	}

	anchoredExtractionInfo, err := extractionRoot.Stat(".")
	if err != nil {
		return fmt.Errorf("hangar: verify extraction path identity through anchored handle: %w", err)
	}
	captureExtractionInfo, err := captureRoot.Lstat("root")
	if err != nil {
		return fmt.Errorf("hangar: verify extraction path identity through capture root: %w", err)
	}
	pathExtractionInfo, err := os.Lstat(filepath.Join(privateRoot, "root"))
	if err != nil {
		return fmt.Errorf("hangar: verify extraction path identity at object path: %w", err)
	}
	if !os.SameFile(extractionInfo, anchoredExtractionInfo) ||
		!os.SameFile(extractionInfo, captureExtractionInfo) ||
		!os.SameFile(extractionInfo, pathExtractionInfo) {
		return errors.New("hangar: extraction path identity changed before success")
	}

	anchoredArchiveInfo, err := captureRoot.Lstat("canonical.tar")
	if err != nil {
		return fmt.Errorf("hangar: verify archive path identity through capture root: %w", err)
	}
	pathArchiveInfo, err := os.Lstat(filepath.Join(privateRoot, "canonical.tar"))
	if err != nil {
		return fmt.Errorf("hangar: verify archive path identity at object path: %w", err)
	}
	if !os.SameFile(archiveInfo, anchoredArchiveInfo) ||
		!os.SameFile(archiveInfo, pathArchiveInfo) {
		return errors.New("hangar: archive path identity changed before success")
	}
	return nil
}

func verifyCanonicalArchive(
	ctx context.Context,
	captureRoot *os.Root,
	originalInfo fs.FileInfo,
	privateRoot string,
	byteSize int64,
	digest Digest,
) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	validateInfo := func(location string, info fs.FileInfo) error {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("hangar: canonical archive type at %s is %v, want regular", location, info.Mode())
		}
		if info.Mode().Perm() != 0600 {
			return fmt.Errorf("hangar: canonical archive mode at %s is %v, want 0600", location, info.Mode().Perm())
		}
		if info.Size() != byteSize {
			return fmt.Errorf("hangar: canonical archive byte size at %s is %d, want %d", location, info.Size(), byteSize)
		}
		if !os.SameFile(originalInfo, info) {
			return fmt.Errorf("hangar: canonical archive path identity at %s changed before success", location)
		}
		return nil
	}
	if err := validateInfo("created descriptor", originalInfo); err != nil {
		return err
	}
	anchoredBefore, err := captureRoot.Lstat("canonical.tar")
	if err != nil {
		return fmt.Errorf("hangar: inspect canonical archive path identity before reading: %w", err)
	}
	if err := validateInfo("anchored path before reading", anchoredBefore); err != nil {
		return err
	}
	archivePath := filepath.Join(privateRoot, "canonical.tar")
	pathBefore, err := os.Lstat(archivePath)
	if err != nil {
		return fmt.Errorf("hangar: inspect canonical archive object path identity before reading: %w", err)
	}
	if err := validateInfo("object path before reading", pathBefore); err != nil {
		return err
	}

	archive, err := captureRoot.Open("canonical.tar")
	if err != nil {
		return fmt.Errorf("hangar: reopen canonical archive read-only: %w", err)
	}
	defer func() {
		err = errors.Join(err, archive.Close())
	}()
	descriptorBefore, err := archive.Stat()
	if err != nil {
		return fmt.Errorf("hangar: stat canonical archive descriptor before reading: %w", err)
	}
	if err := validateInfo("reopened descriptor before reading", descriptorBefore); err != nil {
		return err
	}
	anchoredOpened, err := captureRoot.Lstat("canonical.tar")
	if err != nil {
		return fmt.Errorf("hangar: recheck canonical archive path identity before reading: %w", err)
	}
	if err := validateInfo("anchored path after reopening", anchoredOpened); err != nil {
		return err
	}
	pathOpened, err := os.Lstat(archivePath)
	if err != nil {
		return fmt.Errorf("hangar: recheck canonical archive object path identity before reading: %w", err)
	}
	if err := validateInfo("object path after reopening", pathOpened); err != nil {
		return err
	}

	hasher := sha256.New()
	readSize, readErr := io.Copy(hasher, contextReader{ctx: ctx, reader: archive})
	if readErr != nil {
		return fmt.Errorf("hangar: hash canonical archive: %w", readErr)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	descriptorAfter, err := archive.Stat()
	if err != nil {
		return fmt.Errorf("hangar: stat canonical archive descriptor after reading: %w", err)
	}
	if err := validateInfo("reopened descriptor after reading", descriptorAfter); err != nil {
		return err
	}
	anchoredAfter, err := captureRoot.Lstat("canonical.tar")
	if err != nil {
		return fmt.Errorf("hangar: recheck canonical archive path identity after reading: %w", err)
	}
	if err := validateInfo("anchored path after reading", anchoredAfter); err != nil {
		return err
	}
	pathAfter, err := os.Lstat(archivePath)
	if err != nil {
		return fmt.Errorf("hangar: recheck canonical archive object path identity after reading: %w", err)
	}
	if err := validateInfo("object path after reading", pathAfter); err != nil {
		return err
	}
	if readSize != byteSize {
		return fmt.Errorf("hangar: canonical archive byte size read is %d, want %d", readSize, byteSize)
	}
	actualDigest := Digest(fmt.Sprintf("sha256:%x", hasher.Sum(nil)))
	if actualDigest != digest {
		return fmt.Errorf("hangar: canonical archive digest is %q, want %q", actualDigest, digest)
	}
	return nil
}

func verifyCaptureIndex(ctx context.Context, root *os.Root, index *captureIndex, maxEntries int64) error {
	seen := make(map[string]struct{}, len(index.entries))
	err := fs.WalkDir(root.FS(), ".", func(name string, dirEntry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if int64(len(seen)) >= maxEntries {
			return fmt.Errorf("%w: canonical tree exceeds entry limit of %d", ErrLimitExceeded, maxEntries)
		}
		expected, found := index.entries[name]
		if !found {
			return fmt.Errorf("unexpected path %q", name)
		}
		info, err := dirEntry.Info()
		if err != nil {
			return err
		}
		if err := verifyCapturedEntry(ctx, root, expected, info); err != nil {
			return err
		}
		seen[name] = struct{}{}
		return nil
	})
	if err != nil {
		return err
	}
	if len(seen) != len(index.entries) {
		missing := make([]string, 0)
		for name := range index.entries {
			if _, found := seen[name]; !found {
				missing = append(missing, name)
			}
		}
		sort.Strings(missing)
		return fmt.Errorf("captured paths disappeared: %q", missing)
	}
	return nil
}

func verifyCapturedEntry(ctx context.Context, root *os.Root, expected capturedEntry, info fs.FileInfo) error {
	changed := func(detail string) error {
		return fmt.Errorf("path %q changed during capture: %s", expected.name, detail)
	}
	if !os.SameFile(expected.info, info) {
		return changed("filesystem identity differs")
	}
	switch expected.kind {
	case extractedRegular:
		if !info.Mode().IsRegular() {
			return changed("kind is no longer regular")
		}
		if info.Size() != expected.size {
			return changed("regular size differs")
		}
		if int64(info.Mode().Perm()) != expected.mode {
			return changed("regular mode differs")
		}
		if err := verifyRegularContent(ctx, root, expected); err != nil {
			return err
		}
	case extractedDirectory:
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return changed("kind is no longer directory")
		}
		if int64(info.Mode().Perm()) != expected.mode {
			return changed("directory mode differs")
		}
	case extractedSymlink:
		if info.Mode()&os.ModeSymlink == 0 {
			return changed("kind is no longer symlink")
		}
		if info.Mode().Perm() != expected.info.Mode().Perm() {
			return changed("symlink mode differs")
		}
		target, err := root.Readlink(expected.name)
		if err != nil {
			return changed(err.Error())
		}
		cleaned, err := cleanSymlinkTarget(expected.name, target)
		if err != nil {
			return changed(err.Error())
		}
		if cleaned != expected.target {
			return changed("symlink target differs")
		}
	default:
		return changed("unknown captured kind")
	}
	return nil
}

func verifyRegularContent(ctx context.Context, root *os.Root, expected capturedEntry) error {
	changed := func(detail string) error {
		return fmt.Errorf("path %q changed during capture: %s", expected.name, detail)
	}
	file, err := root.Open(expected.name)
	if err != nil {
		return changed(err.Error())
	}
	openedInfo, statErr := file.Stat()
	if statErr == nil && !os.SameFile(expected.info, openedInfo) {
		statErr = changed("regular descriptor identity differs")
	}
	if statErr == nil && !openedInfo.Mode().IsRegular() {
		statErr = changed("opened descriptor is no longer regular")
	}
	if statErr == nil && openedInfo.Size() != expected.size {
		statErr = changed("opened regular size differs")
	}
	if statErr == nil && int64(openedInfo.Mode().Perm()) != expected.mode {
		statErr = changed("opened regular mode differs")
	}
	if statErr != nil {
		return errors.Join(statErr, file.Close())
	}

	hasher := sha256.New()
	written, readErr := io.Copy(hasher, contextReader{ctx: ctx, reader: file})
	finalInfo, finalStatErr := file.Stat()
	closeErr := file.Close()
	if readErr != nil {
		return fmt.Errorf("hangar: verify regular content %q: %w", expected.name, errors.Join(readErr, finalStatErr, closeErr))
	}
	if err := errors.Join(finalStatErr, closeErr); err != nil {
		return fmt.Errorf("hangar: finish verifying regular content %q: %w", expected.name, err)
	}
	if !os.SameFile(expected.info, finalInfo) || !os.SameFile(openedInfo, finalInfo) {
		return changed("regular descriptor identity changed while reading")
	}
	if !finalInfo.Mode().IsRegular() || finalInfo.Size() != expected.size || int64(finalInfo.Mode().Perm()) != expected.mode {
		return changed("regular metadata changed while reading")
	}
	if written != expected.size {
		return changed("regular content size differs")
	}
	var actualHash [sha256.Size]byte
	copy(actualHash[:], hasher.Sum(nil))
	if actualHash != expected.contentHash {
		return changed("regular content differs")
	}
	return nil
}
