package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// errSymlinkComponent marks descendNoFollow's refusal of a symlink, so a
// caller that answers it as a refusal can tell it from a missing component.
var errSymlinkComponent = errors.New("is a symlink")

// descendNoFollow walks a path through the store from start, one component at
// a time, each opened relative to the handle on its parent, refusing any
// component that is a symlink and pinning each level by identity before
// descending into it. Destinations, source trees and the locations GET and
// HEAD serve go through it.
//
// os.Root alone is not this rule. It refuses a link that leaves the root but
// follows one that stays inside it, on every method, and the store root spans
// every build's outputs.
//
// With create, components that do not exist are made, and the directories
// made are returned deepest last — on failure too, so the caller can remove
// them. It returns start itself when dir has no components; the caller closes
// any other handle it is given.
func descendNoFollow(start *os.Root, dir string, create bool) (_ *os.Root, created []string, _ error) {
	current := start
	closeCurrent := func() {
		if current != start {
			current.Close()
		}
	}

	var walked string
	for _, component := range strings.Split(filepath.ToSlash(dir), "/") {
		if component == "" || component == "." {
			continue
		}
		walked = path.Join(walked, component)

		info, lstatErr := current.Lstat(component)
		if create && errors.Is(lstatErr, fs.ErrNotExist) {
			if mkErr := current.Mkdir(component, 0o755); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
				closeCurrent()
				return nil, created, fmt.Errorf("create %q: %w", component, mkErr)
			} else if mkErr == nil {
				created = append(created, walked)
			}
			info, lstatErr = current.Lstat(component)
		}
		if lstatErr != nil {
			closeCurrent()
			return nil, created, fmt.Errorf("look up %q: %w", component, lstatErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			closeCurrent()
			return nil, created, fmt.Errorf(
				"component %q %w; a path through the store must be real, or the name that was asked for and the directory that is reached are different places",
				component, errSymlinkComponent,
			)
		}
		if !info.IsDir() {
			closeCurrent()
			return nil, created, fmt.Errorf("component %q is not a directory", component)
		}

		next, openErr := openVerifiedDir(current, component, info)
		closeCurrent()
		if openErr != nil {
			return nil, created, openErr
		}
		current = next
	}
	return current, created, nil
}

// openVerifiedDir opens name, a directory directly inside parent, and requires
// the opened directory to be the inode info describes. info is the caller's
// Lstat of name, already checked to be a real directory.
//
// The identity check closes the window between that Lstat and this open: if
// name became a symlink in between, OpenRoot follows it (os.Root does, for a
// link that stays inside it) and opens a different inode, which is refused.
func openVerifiedDir(parent *os.Root, name string, info fs.FileInfo) (*os.Root, error) {
	next, err := parent.OpenRoot(name)
	if err != nil {
		return nil, fmt.Errorf("open %q: %w", name, err)
	}
	opened, err := next.Stat(".")
	if err != nil {
		next.Close()
		return nil, fmt.Errorf("stat %q: %w", name, err)
	}
	if !os.SameFile(info, opened) {
		next.Close()
		return nil, fmt.Errorf("component %q changed while it was being opened", name)
	}
	return next, nil
}

// openVerifiedFile is openVerifiedDir for a regular file: it opens name inside
// dir for reading and requires the opened file to be the inode info, the
// caller's Lstat of name, describes. A file replaced by a symlink after that
// Lstat opens the link's target, a different inode, and is refused.
//
// O_NONBLOCK so that a fifo swapped in at the name opens at once instead of
// waiting for a writer, and is then refused; it changes nothing for a regular
// file. A device node swapped in is likewise opened, briefly, before the
// refusal.
func openVerifiedFile(dir *os.Root, name string, info fs.FileInfo) (*os.File, error) {
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !os.SameFile(info, opened) {
		f.Close()
		return nil, fmt.Errorf("file %q changed while it was being opened", name)
	}
	return f, nil
}
