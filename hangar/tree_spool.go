package hangar

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
)

func sealContentSpool(root *os.Root, writable *os.File, index *captureIndex) (*os.File, error) {
	closeWritable := func(cause error) (*os.File, error) {
		return nil, errors.Join(cause, writable.Close())
	}
	writableInfo, err := writable.Stat()
	if err != nil {
		return closeWritable(fmt.Errorf("hangar: stat writable content spool: %w", err))
	}
	if !writableInfo.Mode().IsRegular() || writableInfo.Mode().Perm() != 0600 {
		return closeWritable(fmt.Errorf("hangar: writable content spool has unexpected type or mode %v", writableInfo.Mode()))
	}
	pathInfo, err := root.Lstat("content.spool")
	if err != nil {
		return closeWritable(fmt.Errorf("hangar: inspect content spool path identity: %w", err))
	}
	if !os.SameFile(writableInfo, pathInfo) {
		return closeWritable(errors.New("hangar: content spool path identity changed before sealing"))
	}
	if err := validateSpoolLayout(index, writableInfo.Size()); err != nil {
		return closeWritable(err)
	}
	if err := writable.Close(); err != nil {
		return nil, fmt.Errorf("hangar: close writable content spool: %w", err)
	}

	sealed, err := root.Open("content.spool")
	if err != nil {
		return nil, fmt.Errorf("hangar: reopen content spool read-only: %w", err)
	}
	closeSealed := func(cause error) (*os.File, error) {
		return nil, errors.Join(cause, sealed.Close())
	}
	sealedInfo, err := sealed.Stat()
	if err != nil {
		return closeSealed(fmt.Errorf("hangar: stat sealed content spool: %w", err))
	}
	sealedPathInfo, err := root.Lstat("content.spool")
	if err != nil {
		return closeSealed(fmt.Errorf("hangar: recheck content spool path identity: %w", err))
	}
	if !os.SameFile(writableInfo, sealedInfo) || !os.SameFile(writableInfo, sealedPathInfo) {
		return closeSealed(errors.New("hangar: content spool path identity changed while sealing"))
	}
	if !sealedInfo.Mode().IsRegular() || sealedInfo.Mode().Perm() != 0600 {
		return closeSealed(fmt.Errorf("hangar: sealed content spool has unexpected type or mode %v", sealedInfo.Mode()))
	}
	if err := validateSpoolLayout(index, sealedInfo.Size()); err != nil {
		return closeSealed(err)
	}
	if err := root.Remove("content.spool"); err != nil {
		return closeSealed(fmt.Errorf("hangar: unlink sealed content spool: %w", err))
	}
	if _, err := root.Lstat("content.spool"); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			err = errors.New("path still exists")
		}
		return closeSealed(fmt.Errorf("hangar: verify sealed content spool is unlinked: %w", err))
	}
	return sealed, nil
}

func validateSpoolLayout(index *captureIndex, actualSize int64) error {
	if index == nil {
		return errors.New("hangar: content spool index is required")
	}
	if actualSize < 0 || index.spoolSize < 0 || index.spoolSize != actualSize {
		return fmt.Errorf("hangar: content spool size is %d, want %d", actualSize, index.spoolSize)
	}
	regulars := make([]capturedEntry, 0, len(index.entries))
	for _, entry := range index.entries {
		if entry.kind == extractedRegular {
			regulars = append(regulars, entry)
			continue
		}
		if entry.spoolOffset != 0 || entry.size != 0 {
			return fmt.Errorf("hangar: non-regular path %q claims content spool bytes", entry.name)
		}
	}
	sortSpoolEntries(regulars)
	expectedOffset := int64(0)
	for _, entry := range regulars {
		if entry.spoolOffset < 0 || entry.size < 0 {
			return fmt.Errorf("hangar: content spool section for %q is outside bounds", entry.name)
		}
		if entry.spoolOffset != expectedOffset {
			return fmt.Errorf("hangar: content spool section for %q has a gap or overlap at offset %d, want %d", entry.name, entry.spoolOffset, expectedOffset)
		}
		if entry.spoolOffset > actualSize || entry.size > actualSize-entry.spoolOffset {
			return fmt.Errorf("hangar: content spool section for %q exceeds bounds", entry.name)
		}
		expectedOffset += entry.size
	}
	if expectedOffset != actualSize {
		return fmt.Errorf("hangar: content spool sections cover %d bytes, want %d", expectedOffset, actualSize)
	}
	return nil
}

func validateSpoolContents(ctx context.Context, spool *os.File, index *captureIndex) error {
	initialInfo, err := spool.Stat()
	if err != nil {
		return fmt.Errorf("hangar: stat content spool: %w", err)
	}
	if !initialInfo.Mode().IsRegular() || initialInfo.Mode().Perm() != 0600 {
		return fmt.Errorf("hangar: content spool has unexpected type or mode %v", initialInfo.Mode())
	}
	if err := validateSpoolLayout(index, initialInfo.Size()); err != nil {
		return err
	}
	for _, entry := range sortedSpoolEntries(index) {
		if err := ctx.Err(); err != nil {
			return err
		}
		hasher := sha256.New()
		section := io.NewSectionReader(spool, entry.spoolOffset, entry.size)
		written, err := io.Copy(hasher, contextReader{ctx: ctx, reader: section})
		if err != nil {
			return fmt.Errorf("hangar: read content spool section for %q: %w", entry.name, err)
		}
		if written != entry.size {
			return fmt.Errorf("hangar: content spool section for %q is truncated", entry.name)
		}
		var actualHash [sha256.Size]byte
		copy(actualHash[:], hasher.Sum(nil))
		if actualHash != entry.contentHash {
			return fmt.Errorf("hangar: spool content differs for %q", entry.name)
		}
	}
	finalInfo, err := spool.Stat()
	if err != nil {
		return fmt.Errorf("hangar: restat content spool: %w", err)
	}
	if !os.SameFile(initialInfo, finalInfo) {
		return errors.New("hangar: content spool descriptor identity changed during verification")
	}
	return validateSpoolLayout(index, finalInfo.Size())
}

func sortedSpoolEntries(index *captureIndex) []capturedEntry {
	regulars := make([]capturedEntry, 0, len(index.entries))
	for _, entry := range index.entries {
		if entry.kind == extractedRegular {
			regulars = append(regulars, entry)
		}
	}
	sortSpoolEntries(regulars)
	return regulars
}

func sortSpoolEntries(regulars []capturedEntry) {
	sort.Slice(regulars, func(i, j int) bool {
		if regulars[i].spoolOffset != regulars[j].spoolOffset {
			return regulars[i].spoolOffset < regulars[j].spoolOffset
		}
		if regulars[i].size != regulars[j].size {
			return regulars[i].size < regulars[j].size
		}
		return regulars[i].name < regulars[j].name
	})
}
