//go:build linux || darwin

package hangar

import (
	"errors"
	"io"
	"os"
	"slices"
	"sort"

	"golang.org/x/sys/unix"
)

func sameOpenedTree(expected, actual *os.File, duringEntry func() error) (bool, error) {
	return sameOpenedTreeWithModes(expected, actual, duringEntry, true)
}

func sameOpenedPayload(expected, actual *os.File, duringEntry func() error) (bool, error) {
	return sameOpenedTreeWithModes(expected, actual, duringEntry, false)
}

func sameOpenedTreeWithModes(expected, actual *os.File, duringEntry func() error, compareModes bool) (bool, error) {
	var expectedRootBefore, actualRootBefore unix.Stat_t
	if err := unix.Fstat(int(expected.Fd()), &expectedRootBefore); err != nil {
		return false, err
	}
	if err := unix.Fstat(int(actual.Fd()), &actualRootBefore); err != nil {
		return false, err
	}
	expectedNames, err := readOpenedPayloadEntries(expected)
	if err != nil {
		return false, err
	}
	actualNames, err := readOpenedPayloadEntries(actual)
	if err != nil {
		return false, err
	}
	if !sameOpenedNames(expectedNames, actualNames) {
		return false, nil
	}
	for _, name := range expectedNames {
		var expectedStat, actualStat unix.Stat_t
		if err := unix.Fstatat(int(expected.Fd()), name, &expectedStat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return false, err
		}
		if err := unix.Fstatat(int(actual.Fd()), name, &actualStat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return false, err
		}
		if duringEntry != nil {
			if err := duringEntry(); err != nil {
				return false, err
			}
		}
		if expectedStat.Mode&unix.S_IFMT != actualStat.Mode&unix.S_IFMT || compareModes && expectedStat.Mode&07777 != actualStat.Mode&07777 {
			return false, nil
		}
		switch expectedStat.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			expectedChild, err := openDirectoryAt(expected, name, false, 0)
			if err != nil {
				return false, err
			}
			actualChild, err := openDirectoryAt(actual, name, false, 0)
			if err != nil {
				expectedChild.Close()
				return false, err
			}
			if matches, err := openedFileMatchesStat(expectedChild, &expectedStat); err != nil || !matches {
				expectedChild.Close()
				actualChild.Close()
				return false, err
			}
			if matches, err := openedFileMatchesStat(actualChild, &actualStat); err != nil || !matches {
				expectedChild.Close()
				actualChild.Close()
				return false, err
			}
			same, compareErr := sameOpenedTreeWithModes(expectedChild, actualChild, duringEntry, compareModes)
			expectedStable, expectedStatErr := openedFileMatchesStat(expectedChild, &expectedStat)
			actualStable, actualStatErr := openedFileMatchesStat(actualChild, &actualStat)
			expectedUnchanged, expectedRecheckErr := sameOpenEntryAt(expected, name, expectedChild)
			actualUnchanged, actualRecheckErr := sameOpenEntryAt(actual, name, actualChild)
			closeErr := errors.Join(expectedChild.Close(), actualChild.Close())
			if compareErr != nil || expectedStatErr != nil || actualStatErr != nil || expectedRecheckErr != nil || actualRecheckErr != nil || closeErr != nil {
				return false, errors.Join(compareErr, expectedStatErr, actualStatErr, expectedRecheckErr, actualRecheckErr, closeErr)
			}
			if !same || !expectedStable || !actualStable || !expectedUnchanged || !actualUnchanged {
				return false, nil
			}
		case unix.S_IFREG:
			if expectedStat.Size != actualStat.Size {
				return false, nil
			}
			expectedFD, err := unix.Openat(int(expected.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				return false, err
			}
			actualFD, err := unix.Openat(int(actual.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				unix.Close(expectedFD)
				return false, err
			}
			expectedFile := os.NewFile(uintptr(expectedFD), name)
			actualFile := os.NewFile(uintptr(actualFD), name)
			if matches, err := openedFileMatchesStat(expectedFile, &expectedStat); err != nil || !matches {
				expectedFile.Close()
				actualFile.Close()
				return false, err
			}
			if matches, err := openedFileMatchesStat(actualFile, &actualStat); err != nil || !matches {
				expectedFile.Close()
				actualFile.Close()
				return false, err
			}
			equal, compareErr := equalOpenedFiles(expectedFile, actualFile)
			expectedStable, expectedStatErr := openedFileMatchesStat(expectedFile, &expectedStat)
			actualStable, actualStatErr := openedFileMatchesStat(actualFile, &actualStat)
			expectedUnchanged, expectedRecheckErr := sameOpenEntryAt(expected, name, expectedFile)
			actualUnchanged, actualRecheckErr := sameOpenEntryAt(actual, name, actualFile)
			closeErr := errors.Join(expectedFile.Close(), actualFile.Close())
			if compareErr != nil || expectedStatErr != nil || actualStatErr != nil || expectedRecheckErr != nil || actualRecheckErr != nil || closeErr != nil {
				return false, errors.Join(compareErr, expectedStatErr, actualStatErr, expectedRecheckErr, actualRecheckErr, closeErr)
			}
			if !equal || !expectedStable || !actualStable || !expectedUnchanged || !actualUnchanged {
				return false, nil
			}
		case unix.S_IFLNK:
			expectedTarget, err := readlinkAt(int(expected.Fd()), name)
			if err != nil {
				return false, err
			}
			actualTarget, err := readlinkAt(int(actual.Fd()), name)
			if err != nil {
				return false, err
			}
			if expectedTarget != actualTarget {
				return false, nil
			}
			var expectedAfter, actualAfter unix.Stat_t
			if err := unix.Fstatat(int(expected.Fd()), name, &expectedAfter, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return false, err
			}
			if err := unix.Fstatat(int(actual.Fd()), name, &actualAfter, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return false, err
			}
			if !sameRelevantStat(&expectedStat, &expectedAfter) || !sameRelevantStat(&actualStat, &actualAfter) {
				return false, nil
			}
		default:
			return false, nil
		}
	}
	expectedNamesAfter, err := readOpenedPayloadEntries(expected)
	if err != nil {
		return false, err
	}
	actualNamesAfter, err := readOpenedPayloadEntries(actual)
	if err != nil {
		return false, err
	}
	if !sameOpenedNames(expectedNames, expectedNamesAfter) || !sameOpenedNames(actualNames, actualNamesAfter) || !sameOpenedNames(expectedNamesAfter, actualNamesAfter) {
		return false, nil
	}
	var expectedRootAfter, actualRootAfter unix.Stat_t
	if err := unix.Fstat(int(expected.Fd()), &expectedRootAfter); err != nil {
		return false, err
	}
	if err := unix.Fstat(int(actual.Fd()), &actualRootAfter); err != nil {
		return false, err
	}
	if !sameRelevantStat(&expectedRootBefore, &expectedRootAfter) || !sameRelevantStat(&actualRootBefore, &actualRootAfter) {
		return false, nil
	}
	return true, nil
}

func readOpenedPayloadEntries(directory *os.File) ([]string, error) {
	names, err := readOpenedEntries(directory)
	if err != nil {
		return nil, err
	}
	filtered := make([]string, 0, len(names))
	for _, name := range names {
		if name != materializationReceiptName {
			filtered = append(filtered, name)
		}
	}
	sort.Strings(filtered)
	return filtered, nil
}

func sameOpenedNames(left, right []string) bool {
	return slices.Equal(left, right)
}

func sameRelevantStat(before, after *unix.Stat_t) bool {
	return identityFromStat(before) == identityFromStat(after) &&
		before.Mode == after.Mode &&
		before.Nlink == after.Nlink &&
		before.Uid == after.Uid &&
		before.Gid == after.Gid &&
		before.Rdev == after.Rdev &&
		before.Size == after.Size
}

func openedFileMatchesStat(file *os.File, before *unix.Stat_t) (bool, error) {
	var opened unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &opened); err != nil {
		return false, err
	}
	return sameRelevantStat(before, &opened), nil
}

func equalOpenedFiles(left, right *os.File) (bool, error) {
	leftBuffer := make([]byte, 128*1024)
	rightBuffer := make([]byte, 128*1024)
	for {
		leftRead, leftErr := io.ReadFull(left, leftBuffer)
		rightRead, rightErr := io.ReadFull(right, rightBuffer)
		if leftRead != rightRead || string(leftBuffer[:leftRead]) != string(rightBuffer[:rightRead]) {
			return false, nil
		}
		leftDone := errors.Is(leftErr, io.EOF) || errors.Is(leftErr, io.ErrUnexpectedEOF)
		rightDone := errors.Is(rightErr, io.EOF) || errors.Is(rightErr, io.ErrUnexpectedEOF)
		if leftDone || rightDone {
			return leftDone && rightDone, nil
		}
		if leftErr != nil || rightErr != nil {
			return false, errors.Join(leftErr, rightErr)
		}
	}
}

func openedDirectoryEmpty(directory *os.File) (bool, error) {
	entries, err := readOpenedEntries(directory)
	return len(entries) == 0, err
}
