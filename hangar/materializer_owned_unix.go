//go:build linux || darwin

package hangar

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

type materializationEntryIdentity struct {
	device uint64
	inode  uint64
	kind   uint32
}

type ownedMaterializationEntry struct {
	name     string
	identity materializationEntryIdentity
	children []ownedMaterializationEntry
}

func identityFromStat(stat *unix.Stat_t) materializationEntryIdentity {
	return materializationEntryIdentity{device: uint64(stat.Dev), inode: uint64(stat.Ino), kind: uint32(stat.Mode & unix.S_IFMT)}
}

func captureOwnedMaterializationEntry(parent *os.File, name string) (ownedMaterializationEntry, error) {
	var stat unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return ownedMaterializationEntry{}, err
	}
	owned := ownedMaterializationEntry{name: name, identity: identityFromStat(&stat)}
	if owned.identity.kind != unix.S_IFDIR {
		return owned, nil
	}
	directory, err := openDirectoryAt(parent, name, false, 0)
	if err != nil {
		return ownedMaterializationEntry{}, err
	}
	defer directory.Close()
	names, err := readOpenedEntries(directory)
	if err != nil {
		return ownedMaterializationEntry{}, err
	}
	for _, childName := range names {
		child, err := captureOwnedMaterializationEntry(directory, childName)
		if err != nil {
			return ownedMaterializationEntry{}, err
		}
		owned.children = append(owned.children, child)
	}
	if same, err := owned.sameAt(parent); err != nil || !same {
		return ownedMaterializationEntry{}, errors.Join(err, errors.New("owned directory changed while recording"))
	}
	return owned, nil
}

func (owned ownedMaterializationEntry) sameAt(parent *os.File) (bool, error) {
	var stat unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), owned.name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	return owned.identity == identityFromStat(&stat), nil
}

func validateOwnedMaterializationDestination(destination *os.File, owned []ownedMaterializationEntry) (bool, error) {
	var rootStat unix.Stat_t
	if err := unix.Fstat(int(destination.Fd()), &rootStat); err != nil {
		return false, err
	}
	if rootStat.Mode&unix.S_IFMT != unix.S_IFDIR || rootStat.Mode&07777 != 0555 {
		return false, nil
	}
	names, err := readOpenedEntries(destination)
	if err != nil {
		return false, err
	}
	if len(names) != len(owned) {
		return false, nil
	}
	byName := make(map[string]ownedMaterializationEntry, len(owned))
	for _, entry := range owned {
		byName[entry.name] = entry
	}
	for _, name := range names {
		entry, found := byName[name]
		if !found {
			return false, nil
		}
		same, err := validateOwnedMaterializationEntry(destination, entry)
		if err != nil || !same {
			return false, err
		}
	}
	return true, nil
}

func validateOwnedMaterializationEntry(parent *os.File, owned ownedMaterializationEntry) (bool, error) {
	var stat unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), owned.name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	if owned.identity != identityFromStat(&stat) {
		return false, nil
	}
	if owned.identity.kind == unix.S_IFDIR && stat.Mode&07777 != 0555 || owned.identity.kind == unix.S_IFREG && uint32(stat.Mode)&07777 != sealedFileMode(uint32(stat.Mode)) {
		return false, nil
	}
	if owned.identity.kind != unix.S_IFDIR {
		return true, nil
	}
	directory, err := openDirectoryAt(parent, owned.name, false, 0)
	if err != nil {
		return false, err
	}
	defer directory.Close()
	return validateOwnedMaterializationDestination(directory, owned.children)
}

func cleanupOwnedMaterializationEntries(destination *os.File, owned []ownedMaterializationEntry) error {
	var cleanupErr error
	for index := len(owned) - 1; index >= 0; index-- {
		cleanupErr = errors.Join(cleanupErr, cleanupOwnedMaterializationEntry(destination, owned[index]))
	}
	return cleanupErr
}

func cleanupOwnedMaterializationEntry(parent *os.File, owned ownedMaterializationEntry) error {
	same, err := owned.sameAt(parent)
	if errors.Is(err, unix.ENOENT) || !same {
		return nil
	}
	if err != nil {
		return err
	}
	if owned.identity.kind != unix.S_IFDIR {
		return unix.Unlinkat(int(parent.Fd()), owned.name, 0)
	}
	directory, err := openDirectoryAt(parent, owned.name, false, 0)
	if err != nil {
		return err
	}
	_ = unix.Fchmod(int(directory.Fd()), 0700)
	cleanupErr := cleanupOwnedMaterializationEntries(directory, owned.children)
	closeErr := directory.Close()
	if cleanupErr != nil || closeErr != nil {
		return errors.Join(cleanupErr, closeErr)
	}
	err = unix.Unlinkat(int(parent.Fd()), owned.name, unix.AT_REMOVEDIR)
	if errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST) {
		return nil
	}
	return err
}
