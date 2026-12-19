package main

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
)

// treeEntry is one entry below the location a source-tree walk starts from.
type treeEntry struct {
	// rel is the entry's slash-separated path relative to the walked location.
	rel string
	// info is the entry's Lstat, taken through the handle on its parent
	// directory when the walk reached it.
	info fs.FileInfo
	// link is a symlink's target, read through the same parent handle.
	link string
	// file is a regular file opened through the parent handle and pinned to
	// info's inode. The walk closes it after visit returns.
	file *os.File
}

// maxTreeWalkDepth bounds how many directories deep below its location a
// source-tree walk goes. Each level holds one open handle for the rest of the
// walk, and the depth is whatever the step pod that wrote the tree made it, so
// without a bound a deep enough tree exhausts the daemon's descriptors. A path
// is at most 4096 bytes on Linux, so no tree the step could itself address by
// path is deeper than this.
const maxTreeWalkDepth = 4096

// errTreeTooDeep is the refusal of a tree deeper than maxTreeWalkDepth.
var errTreeTooDeep = errors.New("source tree is too deep to walk")

// lstatLocation reaches loc's parent with descendNoFollow and Lstats loc
// through it. A symlink at any component of loc is a refusal (ErrRefused),
// never followed; a missing component stays an fs.ErrNotExist. The caller
// closes parent unless it is root.
func lstatLocation(root *os.Root, loc string) (parent *os.Root, info fs.FileInfo, err error) {
	parent, _, err = descendNoFollow(root, filepath.Dir(loc), false)
	if err != nil {
		if errors.Is(err, errSymlinkComponent) {
			return nil, nil, refused("location %q: %w", loc, err)
		}
		return nil, nil, fmt.Errorf("location %q: %w", loc, err)
	}
	closeParent := func() {
		if parent != root {
			parent.Close()
		}
	}

	info, err = parent.Lstat(filepath.Base(loc))
	if err != nil {
		closeParent()
		return nil, nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		closeParent()
		return nil, nil, refused("location %q is a symlink; a tree is never walked or served through one", loc)
	}
	return parent, info, nil
}

// statLocation is what GET and HEAD stat a location with: the walk's rule, so
// a location tarTree would refuse is refused before a 200 goes out rather
// than in the middle of the stream.
func statLocation(root *os.Root, loc string) (fs.FileInfo, error) {
	parent, info, err := lstatLocation(root, loc)
	if err != nil {
		return nil, err
	}
	if parent != root {
		parent.Close()
	}
	return info, nil
}

// walkTree visits every entry below loc in root, in fs.WalkDir's order
// (pre-order, names sorted bytewise), without ever traversing a symlink.
//
// It replaces fs.WalkDir over root.FS(), which classified each entry from its
// parent's listing and then reopened it BY PATH through an adapter that follows
// in-root symlinks. The source tree is writable by the step pod that produced
// it, so a directory listed as a directory could be a symlink by the time it
// was reopened, and the walk then read whatever the link named elsewhere in
// the node-wide store as if it were that directory's contents.
//
// Here every directory is opened relative to the handle on its parent and
// pinned by identity to the Lstat that classified it (descendNoFollow's rule,
// applied to the location and then to each directory below it), and every
// entry is classified by a fresh Lstat at the moment it is visited. A symlink
// is reported as a symlink, never descended into; one that appears where a
// directory or file was listed is caught by the identity check. Special files
// are reported for the visitor to skip.
//
// A location whose final component is a non-directory is an empty tree, as it
// was under fs.WalkDir. A location with a symlink at ANY component is refused.
//
// ctx is checked once for the location and once per entry, where fs.WalkDir's
// callback ran.
func walkTree(ctx context.Context, root *os.Root, loc string, visit func(treeEntry) error) error {
	return treeWalk{}.walk(ctx, root, loc, visit)
}

// treeWalk holds a walk's test seams. The zero value is the production walk.
type treeWalk struct {
	// beforeOpen, when set, runs between the Lstat that classifies a
	// directory or regular file and the open that reads it, so a test can
	// change the entry in exactly that window.
	beforeOpen func(rel string)
	// maxDepth, when positive, replaces maxTreeWalkDepth.
	maxDepth int
}

func (w treeWalk) walk(ctx context.Context, root *os.Root, loc string, visit func(treeEntry) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parent, info, err := lstatLocation(root, loc)
	if err != nil {
		return err
	}
	if parent != root {
		defer parent.Close()
	}
	if !info.IsDir() {
		return nil
	}
	dir, err := openVerifiedDir(parent, filepath.Base(loc), info)
	if err != nil {
		return fmt.Errorf("walk %q: %w", loc, err)
	}
	defer dir.Close()
	return w.walkTreeDir(ctx, dir, "", 0, visit)
}

// walkTreeDir walks dir, which is depth directories below the walk's location.
func (w treeWalk) walkTreeDir(ctx context.Context, dir *os.Root, rel string, depth int, visit func(treeEntry) error) error {
	maxDepth := maxTreeWalkDepth
	if w.maxDepth > 0 {
		maxDepth = w.maxDepth
	}

	listing, err := dir.Open(".")
	if err != nil {
		return err
	}
	names, err := listing.Readdirnames(-1)
	listing.Close()
	if err != nil {
		return err
	}
	slices.Sort(names)

	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := dir.Lstat(name)
		if err != nil {
			return err
		}
		entry := treeEntry{rel: path.Join(rel, name), info: info}

		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			if entry.link, err = dir.Readlink(name); err != nil {
				return err
			}
			if err := visit(entry); err != nil {
				return err
			}

		case info.IsDir():
			if depth+1 > maxDepth {
				return refused("%w: %q is more than %d directories below the walked location",
					errTreeTooDeep, entry.rel, maxDepth)
			}
			if err := visit(entry); err != nil {
				return err
			}
			if w.beforeOpen != nil {
				w.beforeOpen(entry.rel)
			}
			sub, err := openVerifiedDir(dir, name, info)
			if err != nil {
				return err
			}
			err = w.walkTreeDir(ctx, sub, entry.rel, depth+1, visit)
			sub.Close()
			if err != nil {
				return err
			}

		case info.Mode().IsRegular():
			if w.beforeOpen != nil {
				w.beforeOpen(entry.rel)
			}
			if entry.file, err = openVerifiedFile(dir, name, info); err != nil {
				return err
			}
			err = visit(entry)
			entry.file.Close()
			if err != nil {
				return err
			}

		default:
			if err := visit(entry); err != nil {
				return err
			}
		}
	}
	return nil
}

// copyTree copies srcRoot/srcName into dstRoot, replacing an exec of `cp -R`
// plus `chmod -R a+rX`. Modes come from plusRX rather than being preserved: the
// daemon holds CAP_DAC_OVERRIDE but not CAP_CHOWN, and `cp -p` as root treats
// the chown failure as fatal.
//
// The source is walked by walkTree, which never traverses a symlink; links are
// copied as links.
//
// ctx is checked per entry: the resolve path runs this while holding a
// node-wide semaphore slot, and a caller that has gone away must free the
// slot rather than finish a copy nobody will read.
func copyTree(ctx context.Context, srcRoot *os.Root, srcName string, dstRoot *os.Root) error {
	return walkTree(ctx, srcRoot, srcName, func(e treeEntry) error {
		switch {
		case e.info.IsDir():
			return dstRoot.Mkdir(e.rel, plusRX(e.info.Mode().Perm(), true))

		case e.info.Mode()&fs.ModeSymlink != 0:
			// `cp -R` copied these verbatim. The daemon must not: dest is a
			// container mount, so an outward link resolves against the
			// container's filesystem, not ours. Extraction already refuses
			// absolute targets, so anything that arrived by stream-in passes
			// this for free; it bites only trees written straight through the
			// hostPath mount.
			if err := validateSymlinkTarget(e.rel, e.link); err != nil {
				return err
			}
			return dstRoot.Symlink(e.link, e.rel)

		case !e.info.Mode().IsRegular():
			return nil // devices, sockets, fifos: never in an artifact

		default:
			out, err := dstRoot.OpenFile(e.rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, plusRX(e.info.Mode().Perm(), false))
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, e.file); err != nil {
				out.Close()
				return err
			}
			return out.Close()
		}
	})
}

// tarTree writes a tar archive of root/loc.
//
// The daemon's only tar producer. Two existed — one walking a handle and one
// walking an ambient path, disagreeing about directory entries and file modes —
// which is the "two pieces of code disagreeing about what a path means" shape
// this package exists to remove.
//
// The tree is walked by walkTree, which never traverses a symlink: links are
// emitted as links, and a directory that becomes a link mid-walk is not
// descended into.
//
// Symlinks are VALIDATED, so the daemon refuses to emit an archive its own
// extractor would refuse to accept. Absolute targets name the producing
// machine's filesystem; carried into a consumer they resolve against that
// consumer's namespace instead.
//
// Directory entries ARE emitted, so empty directories survive transport.
func tarTree(w io.Writer, root *os.Root, loc RelKey) error {
	tw := tar.NewWriter(w)

	err := walkTree(context.Background(), root, osName(loc), func(e treeEntry) error {
		hdr := &tar.Header{
			Name:    e.rel,
			Mode:    int64(e.info.Mode().Perm()),
			ModTime: e.info.ModTime(),
		}

		switch {
		case e.info.IsDir():
			hdr.Typeflag = tar.TypeDir
			return tw.WriteHeader(hdr)

		case e.info.Mode()&fs.ModeSymlink != 0:
			if err := validateSymlinkTarget(e.rel, e.link); err != nil {
				return err
			}
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = e.link
			return tw.WriteHeader(hdr)

		case !e.info.Mode().IsRegular():
			return nil

		default:
			hdr.Typeflag = tar.TypeReg
			hdr.Size = e.info.Size()
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			_, err := io.Copy(tw, e.file)
			return err
		}
	})
	if err != nil {
		// Deliberately skip tw.Close(): the terminator would make a truncated
		// stream parse as a complete archive.
		return err
	}
	return tw.Close()
}
