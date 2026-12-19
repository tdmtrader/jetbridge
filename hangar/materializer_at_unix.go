//go:build linux || darwin

package hangar

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func openAbsoluteDirectoryNoFollow(name string) (*os.File, error) {
	name = filepath.Clean(name)
	if !filepath.IsAbs(name) {
		return nil, errors.New("path must be absolute")
	}
	fd, err := unix.Open(string(filepath.Separator), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	current := os.NewFile(uintptr(fd), string(filepath.Separator))
	for _, segment := range strings.Split(strings.TrimPrefix(name, string(filepath.Separator)), string(filepath.Separator)) {
		if segment == "" {
			continue
		}
		if !validFilesystemComponent(segment) {
			current.Close()
			return nil, errors.New("unsafe absolute directory segment")
		}
		nextFD, openErr := unix.Openat(int(current.Fd()), segment, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if openErr != nil {
			current.Close()
			return nil, openErr
		}
		next := os.NewFile(uintptr(nextFD), segment)
		current.Close()
		current = next
	}
	return current, nil
}

func sameOpenAbsoluteDirectory(name string, opened *os.File) (bool, error) {
	fresh, err := openAbsoluteDirectoryNoFollow(name)
	if err != nil {
		return false, err
	}
	defer fresh.Close()
	var first, second unix.Stat_t
	if err := unix.Fstat(int(opened.Fd()), &first); err != nil {
		return false, err
	}
	if err := unix.Fstat(int(fresh.Fd()), &second); err != nil {
		return false, err
	}
	return first.Dev == second.Dev && first.Ino == second.Ino && first.Mode&unix.S_IFMT == second.Mode&unix.S_IFMT, nil
}

func openDirectoryAt(parent *os.File, name string, create bool, mode uint32) (*os.File, error) {
	if !validFilesystemComponent(name) {
		return nil, errors.New("unsafe directory segment")
	}
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil && create && errors.Is(err, unix.ENOENT) {
		if mkdirErr := unix.Mkdirat(int(parent.Fd()), name, mode); mkdirErr != nil && !errors.Is(mkdirErr, unix.EEXIST) {
			return nil, mkdirErr
		}
		fd, err = unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	}
	if err != nil {
		return nil, err
	}
	opened := os.NewFile(uintptr(fd), name)
	same, sameErr := sameOpenEntryAt(parent, name, opened)
	if sameErr != nil || !same {
		opened.Close()
		return nil, fmt.Errorf("directory changed while opening: %w", sameErr)
	}
	return opened, nil
}

func sameOpenEntryAt(parent *os.File, name string, opened *os.File) (bool, error) {
	var named, descriptor unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	if err := unix.Fstat(int(opened.Fd()), &descriptor); err != nil {
		return false, err
	}
	return named.Dev == descriptor.Dev && named.Ino == descriptor.Ino && named.Mode&unix.S_IFMT == descriptor.Mode&unix.S_IFMT, nil
}

func randomDirectoryAt(parent *os.File, prefix string) (string, *os.File, error) {
	var random [16]byte
	for attempt := 0; attempt < 128; attempt++ {
		if _, err := rand.Read(random[:]); err != nil {
			return "", nil, err
		}
		name := prefix + hex.EncodeToString(random[:])
		if err := unix.Mkdirat(int(parent.Fd()), name, 0700); err != nil {
			if errors.Is(err, unix.EEXIST) {
				continue
			}
			return "", nil, err
		}
		opened, err := openDirectoryAt(parent, name, false, 0)
		if err != nil {
			_ = unix.Unlinkat(int(parent.Fd()), name, unix.AT_REMOVEDIR)
			return "", nil, err
		}
		return name, opened, nil
	}
	return "", nil, errors.New("exhausted private stage names")
}

func openRegularAt(root *os.File, relative string) (*os.File, error) {
	components := strings.Split(relative, "/")
	current, err := duplicateFile(root)
	if err != nil {
		return nil, err
	}
	for _, segment := range components[:len(components)-1] {
		next, err := openDirectoryAt(current, segment, false, 0)
		current.Close()
		if err != nil {
			return nil, err
		}
		current = next
	}
	name := components[len(components)-1]
	fd, err := unix.Openat(int(current.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	current.Close()
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), relative)
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, errors.Join(err, errors.New("staged path is not regular"))
	}
	return file, nil
}

func duplicateFile(file *os.File) (*os.File, error) {
	fd, err := unix.Dup(int(file.Fd()))
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), file.Name()), nil
}

func writeExclusiveFileAt(directory *os.File, name string, contents []byte, mode uint32) error {
	fd, err := unix.Openat(int(directory.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), name)
	_, writeErr := file.Write(contents)
	chmodErr := unix.Fchmod(fd, mode)
	syncErr := error(nil)
	if writeErr == nil && chmodErr == nil {
		syncErr = file.Sync()
	}
	closeErr := file.Close()
	return errors.Join(writeErr, syncErr, chmodErr, closeErr)
}

func renameNoReplaceAt(parent *os.File, oldName, newName string) error {
	return renameNoReplaceBetween(parent, oldName, parent, newName)
}

func renameIntoSealedDirectory(source *os.File, sourceName string, destination *os.File, destinationName string) (bool, error) {
	err := renameNoReplaceBetween(source, sourceName, destination, destinationName)
	return err == nil, err
}

func removeOpenedDirectoryContents(ctx context.Context, directory *os.File) error {
	entries, err := readOpenedEntries(directory)
	if err != nil {
		return err
	}
	for _, name := range entries {
		if err := removeTreeAt(ctx, directory, name); err != nil {
			return err
		}
	}
	return nil
}

func removeTreeAt(ctx context.Context, parent *os.File, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var stat unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		return nil
	} else if err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return unix.Unlinkat(int(parent.Fd()), name, 0)
	}
	directory, err := openDirectoryAt(parent, name, false, 0)
	if err != nil {
		return err
	}
	if err := unix.Fchmod(int(directory.Fd()), 0700); err != nil {
		directory.Close()
		return err
	}
	removeErr := removeOpenedDirectoryContents(ctx, directory)
	closeErr := directory.Close()
	if removeErr != nil || closeErr != nil {
		return errors.Join(removeErr, closeErr)
	}
	return unix.Unlinkat(int(parent.Fd()), name, unix.AT_REMOVEDIR)
}

func readlinkAt(parent int, name string) (string, error) {
	for size := 256; size <= 8192; size *= 2 {
		buffer := make([]byte, size)
		length, err := unix.Readlinkat(parent, name, buffer)
		if err != nil {
			return "", err
		}
		if length < len(buffer) {
			return string(buffer[:length]), nil
		}
	}
	return "", errors.New("symlink target too long")
}
