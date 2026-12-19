package hangar

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"
)

func writeCanonicalTar(
	ctx context.Context,
	archive *os.File,
	spool *os.File,
	root *os.Root,
	index *captureIndex,
	beforeCanonicalOpen func(*os.Root, string) error,
) (Digest, int64, error) {
	hash := sha256.New()
	counted := &countingWriter{writer: io.MultiWriter(archive, hash)}
	tw := tar.NewWriter(counted)

	writeErr := writeCanonicalEntries(ctx, tw, spool, root, sortedCaptureEntries(index), beforeCanonicalOpen)
	tarCloseErr := tw.Close()
	writeErr = errors.Join(writeErr, tarCloseErr)
	if writeErr != nil {
		return "", 0, fmt.Errorf("hangar: write canonical archive: %w", writeErr)
	}
	digest := Digest(fmt.Sprintf("sha256:%x", hash.Sum(nil)))
	if err := digest.Validate(); err != nil {
		return "", 0, err
	}
	return digest, counted.count, nil
}

func sortedCaptureEntries(index *captureIndex) []capturedEntry {
	entries := make([]capturedEntry, 0, len(index.entries))
	for _, entry := range index.entries {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	return entries
}

func writeCanonicalEntries(
	ctx context.Context,
	tw *tar.Writer,
	spool *os.File,
	root *os.Root,
	entries []capturedEntry,
	beforeCanonicalOpen func(*os.Root, string) error,
) error {
	epoch := time.Unix(0, 0).UTC()
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr := &tar.Header{
			Name:       entry.name,
			Uid:        0,
			Gid:        0,
			Uname:      "",
			Gname:      "",
			ModTime:    epoch,
			AccessTime: epoch,
			ChangeTime: epoch,
			// FormatGNU is part of physical tree identity. Changing the
			// serializer or its header format requires an identity migration.
			Format: tar.FormatGNU,
		}
		switch entry.kind {
		case extractedRegular:
			if beforeCanonicalOpen != nil {
				if err := beforeCanonicalOpen(root, entry.name); err != nil {
					return fmt.Errorf("before canonical spool read %q: %w", entry.name, err)
				}
			}
			hdr.Typeflag = tar.TypeReg
			hdr.Mode = entry.mode
			hdr.Size = entry.size
		case extractedDirectory:
			hdr.Typeflag = tar.TypeDir
			hdr.Mode = entry.mode
		case extractedSymlink:
			hdr.Typeflag = tar.TypeSymlink
			hdr.Mode = entry.mode
			hdr.Linkname = entry.target
		default:
			return fmt.Errorf("unsupported captured file type for %q", entry.name)
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if entry.kind != extractedRegular {
			continue
		}
		section := io.NewSectionReader(spool, entry.spoolOffset, entry.size)
		contentHasher := sha256.New()
		written, err := io.Copy(tw, contextReader{ctx: ctx, reader: io.TeeReader(section, contentHasher)})
		if err != nil {
			return err
		}
		if written != entry.size {
			return fmt.Errorf("hangar: content spool is truncated for %q", entry.name)
		}
		var actualHash [sha256.Size]byte
		copy(actualHash[:], contentHasher.Sum(nil))
		if actualHash != entry.contentHash {
			return fmt.Errorf("hangar: spool content differs for %q during canonical emission", entry.name)
		}
	}
	return nil
}

type countingWriter struct {
	writer io.Writer
	count  int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	w.count += int64(n)
	return n, err
}
