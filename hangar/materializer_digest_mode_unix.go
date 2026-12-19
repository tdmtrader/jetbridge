//go:build linux || darwin

package hangar

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"time"

	"golang.org/x/sys/unix"
)

type openedCanonicalEntry struct {
	name   string
	kind   uint32
	mode   int64
	size   int64
	target string
}

func canonicalDigestOpenedTree(ctx context.Context, root *os.File) (Digest, error) {
	entries := make([]openedCanonicalEntry, 0)
	if err := collectOpenedCanonicalEntries(ctx, root, "", &entries); err != nil {
		return "", err
	}
	sort.Slice(entries, func(left, right int) bool { return entries[left].name < entries[right].name })
	hash := sha256.New()
	writer := tar.NewWriter(hash)
	epoch := time.Unix(0, 0).UTC()
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			_ = writer.Close()
			return "", err
		}
		header := &tar.Header{
			Name: entry.name, Mode: entry.mode, Size: entry.size, Linkname: entry.target,
			Uid: 0, Gid: 0, ModTime: epoch, AccessTime: epoch, ChangeTime: epoch, Format: tar.FormatGNU,
		}
		switch entry.kind {
		case unix.S_IFDIR:
			header.Typeflag = tar.TypeDir
		case unix.S_IFREG:
			header.Typeflag = tar.TypeReg
		case unix.S_IFLNK:
			header.Typeflag = tar.TypeSymlink
		default:
			_ = writer.Close()
			return "", errors.New("hangar: unsupported staged entry type")
		}
		if err := writer.WriteHeader(header); err != nil {
			_ = writer.Close()
			return "", err
		}
		if entry.kind != unix.S_IFREG {
			continue
		}
		file, err := openRegularAt(root, entry.name)
		if err != nil {
			_ = writer.Close()
			return "", err
		}
		copied, copyErr := io.CopyN(writer, &contextReader{ctx: ctx, reader: file}, entry.size)
		var trailing [1]byte
		trailingCount, trailingErr := file.Read(trailing[:])
		closeErr := file.Close()
		if copyErr != nil || copied != entry.size || trailingCount != 0 || !errors.Is(trailingErr, io.EOF) || closeErr != nil {
			_ = writer.Close()
			return "", errors.Join(copyErr, trailingErr, closeErr, errorUnless(copied == entry.size && trailingCount == 0, "staged file changed while hashing"))
		}
	}
	if err := writer.Close(); err != nil {
		return "", err
	}
	return Digest(fmt.Sprintf("sha256:%x", hash.Sum(nil))), nil
}

func collectOpenedCanonicalEntries(ctx context.Context, directory *os.File, prefix string, entries *[]openedCanonicalEntry) error {
	names, err := readOpenedEntries(directory)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		entryName := name
		if prefix != "" {
			entryName = path.Join(prefix, name)
		}
		var stat unix.Stat_t
		if err := unix.Fstatat(int(directory.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		entry := openedCanonicalEntry{name: entryName, kind: uint32(stat.Mode & unix.S_IFMT), mode: int64(stat.Mode & 0777)}
		switch entry.kind {
		case unix.S_IFDIR:
			child, err := openDirectoryAt(directory, name, false, 0)
			if err != nil {
				return err
			}
			*entries = append(*entries, entry)
			collectErr := collectOpenedCanonicalEntries(ctx, child, entryName, entries)
			unchanged, recheckErr := sameOpenEntryAt(directory, name, child)
			closeErr := child.Close()
			if collectErr != nil || recheckErr != nil || !unchanged || closeErr != nil {
				return errors.Join(collectErr, recheckErr, closeErr, errorUnless(unchanged, "staged directory changed while hashing"))
			}
		case unix.S_IFREG:
			entry.size = stat.Size
			*entries = append(*entries, entry)
		case unix.S_IFLNK:
			target, err := readlinkAt(int(directory.Fd()), name)
			if err != nil {
				return err
			}
			entry.target = target
			entry.mode = 0777
			*entries = append(*entries, entry)
		default:
			return errors.New("hangar: unsupported staged entry type")
		}
	}
	return nil
}

func sealOpenedTreeContents(directory *os.File) error {
	entries, err := readOpenedEntries(directory)
	if err != nil {
		return err
	}
	for _, name := range entries {
		var stat unix.Stat_t
		if err := unix.Fstatat(int(directory.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		switch stat.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			child, err := openDirectoryAt(directory, name, false, 0)
			if err != nil {
				return err
			}
			sealErr := sealOpenedTreeContents(child)
			if sealErr == nil {
				sealErr = unix.Fchmod(int(child.Fd()), 0555)
			}
			if sealErr == nil {
				sealErr = unix.Fsync(int(child.Fd()))
			}
			closeErr := child.Close()
			if sealErr != nil || closeErr != nil {
				return errors.Join(sealErr, closeErr)
			}
		case unix.S_IFREG:
			fd, err := unix.Openat(int(directory.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				return err
			}
			file := os.NewFile(uintptr(fd), name)
			chmodErr := unix.Fchmod(fd, sealedFileMode(uint32(stat.Mode)))
			syncErr := error(nil)
			if chmodErr == nil {
				syncErr = unix.Fsync(fd)
			}
			unchanged, recheckErr := sameOpenEntryAt(directory, name, file)
			closeErr := file.Close()
			if chmodErr != nil || syncErr != nil || recheckErr != nil || !unchanged || closeErr != nil {
				return errors.Join(chmodErr, syncErr, recheckErr, errorUnless(unchanged, "sealed file changed identity"), closeErr)
			}
		case unix.S_IFLNK:
			if _, err := readlinkAt(int(directory.Fd()), name); err != nil {
				return err
			}
		default:
			return errors.New("hangar: unsupported entry while sealing")
		}
	}
	return nil
}

// sealedFileMode is the mode a materialized regular file is sealed with:
// read-only, keeping the executable bit the canonical tree records (it holds
// regular files at 0644 or 0755 only).
func sealedFileMode(mode uint32) uint32 {
	if mode&0111 != 0 {
		return 0555
	}
	return 0444
}

func makeOpenedTreeWritable(directory *os.File) error {
	_ = unix.Fchmod(int(directory.Fd()), 0700)
	entries, err := readOpenedEntries(directory)
	if err != nil {
		return err
	}
	for _, name := range entries {
		var stat unix.Stat_t
		if err := unix.Fstatat(int(directory.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if stat.Mode&unix.S_IFMT == unix.S_IFDIR {
			child, err := openDirectoryAt(directory, name, false, 0)
			if err != nil {
				return err
			}
			writableErr := makeOpenedTreeWritable(child)
			closeErr := child.Close()
			if writableErr != nil || closeErr != nil {
				return errors.Join(writableErr, closeErr)
			}
		}
	}
	return nil
}
