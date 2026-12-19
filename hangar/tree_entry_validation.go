package hangar

import (
	"archive/tar"
	"errors"
	"fmt"
	"path"
	"strings"
)

func validateHeader(hdr *tar.Header) error {
	if err := validateArchivePath(hdr.Name); err != nil {
		return err
	}
	if len(hdr.Xattrs) != 0 {
		return fmt.Errorf("hangar: PAX and extended metadata are not supported for %q", hdr.Name)
	}
	for key, value := range hdr.PAXRecords {
		switch key {
		case "path":
			// archive/tar exposes the effective PAX value in both fields. This
			// equality check detects inconsistent readers; it does not prove what
			// the hidden base header contained. The effective Name was validated
			// above and is the only name we materialize.
			if value != hdr.Name {
				return fmt.Errorf("hangar: inconsistent PAX path metadata for %q", hdr.Name)
			}
		case "linkpath":
			if hdr.Typeflag != tar.TypeSymlink {
				return errors.New("hangar: PAX linkpath is only permitted for symlink entries")
			}
			if value != hdr.Linkname {
				return fmt.Errorf("hangar: inconsistent PAX link metadata for %q", hdr.Name)
			}
		default:
			return fmt.Errorf("hangar: unsupported PAX metadata %q for %q", key, hdr.Name)
		}
	}
	if hdr.Mode&06000 != 0 {
		return fmt.Errorf("hangar: setuid or setgid bits are not permitted for %q", hdr.Name)
	}
	switch hdr.Typeflag {
	case tar.TypeReg, tar.TypeRegA:
		if hdr.Size < 0 {
			return fmt.Errorf("hangar: regular file %q has negative size", hdr.Name)
		}
	case tar.TypeDir, tar.TypeSymlink:
		if hdr.Size != 0 {
			return fmt.Errorf("hangar: non-regular entry %q declares content", hdr.Name)
		}
	default:
		return fmt.Errorf("hangar: unsupported tar entry type %q for %q", hdr.Typeflag, hdr.Name)
	}
	return nil
}

func validateArchivePath(name string) error {
	if name == "" {
		return errors.New("hangar: archive path is empty")
	}
	if int64(len(name)) > maxTreePathBytes {
		return fmt.Errorf("hangar: archive path exceeds %d bytes", maxTreePathBytes)
	}
	if strings.Contains(name, `\`) {
		return fmt.Errorf("hangar: archive path %q contains a backslash", name)
	}
	if path.IsAbs(name) {
		return fmt.Errorf("hangar: archive path %q is absolute", name)
	}
	if containsDriveLikeSegment(name) {
		return fmt.Errorf("hangar: archive path %q is drive-like", name)
	}
	if strings.HasSuffix(name, "/") {
		return fmt.Errorf("hangar: archive path %q has a trailing separator", name)
	}
	for _, segment := range strings.Split(name, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("hangar: archive path %q contains an empty, dot, or traversal segment", name)
		}
	}
	return nil
}

func containsDriveLikeSegment(name string) bool {
	for _, segment := range strings.Split(name, "/") {
		if len(segment) >= 2 && ((segment[0] >= 'a' && segment[0] <= 'z') || (segment[0] >= 'A' && segment[0] <= 'Z')) && segment[1] == ':' {
			return true
		}
	}
	return false
}

func cleanSymlinkTarget(name, target string) (string, error) {
	if target == "" {
		return "", fmt.Errorf("hangar: symlink %q has an empty target", name)
	}
	if int64(len(target)) > maxTreeSymlinkTargetBytes {
		return "", fmt.Errorf("hangar: symlink %q target exceeds %d bytes", name, maxTreeSymlinkTargetBytes)
	}
	if strings.Contains(target, `\`) {
		return "", fmt.Errorf("hangar: symlink %q target contains a backslash", name)
	}
	if path.IsAbs(target) {
		return "", fmt.Errorf("hangar: symlink %q target is absolute", name)
	}
	if containsDriveLikeSegment(target) {
		return "", fmt.Errorf("hangar: symlink %q target is drive-like", name)
	}
	cleaned := path.Clean(target)
	resolved := path.Clean(path.Join(path.Dir(name), cleaned))
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return "", fmt.Errorf("hangar: symlink %q target escapes the archive root", name)
	}
	return cleaned, nil
}
