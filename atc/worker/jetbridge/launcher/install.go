package launcher

import (
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

const (
	// InstallMode is the first argument that makes the launcher set a step
	// pod up instead of running a command: what the launcher init container
	// runs, from the jetbridge image.
	//
	//	jb-launcher install --to=<path> [--trust-anchor-file=<path>] [--open-dir=<dir>]
	//
	// The runtime always puts "--" before a step's command, so a command
	// that is itself called install is never taken for the mode.
	InstallMode = "install"

	// TrustAnchorEnv is the variable the launcher init is given the step
	// channel trust anchor in, as PEM, when --trust-anchor-file names where
	// to write it.
	TrustAnchorEnv = "JB_STEP_CA"
)

// install does the launcher init container's work with no shell and no tool
// of the image's: it copies this binary to --to, where the step's main
// container runs it; writes the step channel trust anchor it was given in its
// environment to --trust-anchor-file; and opens --open-dir to every user.
//
// What it writes is for the step's main container, which may run as any
// user and must not be able to change it. So the binary is left readable and
// executable by all, and the anchor readable by all and writable by none; the
// rest is the runtime's, which mounts the directory read-only in main.
func install(args []string, stderr io.Writer) int {
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "jb-launcher install: "+format+"\n", a...)
		return exitUsage
	}
	flags := flag.NewFlagSet("jb-launcher install", flag.ContinueOnError)
	flags.SetOutput(stderr)
	to := flags.String("to", "", "copy this binary here, executable by every user (required)")
	anchorFile := flags.String("trust-anchor-file", "", "write the PEM in $"+TrustAnchorEnv+" here, readable by every user and writable by none")
	openDir := flags.String("open-dir", "", "let every user create files in this directory, and remove only their own")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitUsage
		}
		return fail("%v", err)
	}
	if *to == "" || flags.NArg() != 0 {
		return fail("usage: jb-launcher install --to=<path> [--trust-anchor-file=<path>] [--open-dir=<dir>]")
	}

	self, err := os.Executable()
	if err != nil {
		return fail("finding this binary: %v", err)
	}
	binary, err := os.Open(self)
	if err != nil {
		return fail("opening this binary: %v", err)
	}
	defer binary.Close()
	if err := writeNew(*to, 0o555, binary); err != nil {
		return fail("copying the launcher: %v", err)
	}

	if *anchorFile != "" {
		anchor := os.Getenv(TrustAnchorEnv)
		// A file that held no certificate would make the launcher, and a
		// Run's worker, fail later and less plainly.
		if !x509.NewCertPool().AppendCertsFromPEM([]byte(anchor)) {
			return fail("$%s holds no PEM certificate to write to %s", TrustAnchorEnv, *anchorFile)
		}
		if err := writeNew(*anchorFile, 0o444, strings.NewReader(anchor)); err != nil {
			return fail("writing the step channel trust anchor: %v", err)
		}
	}

	if *openDir != "" {
		// The mode a shared temporary directory has: os.ModeSticky is the
		// bit, which the octal 01777 is not in Go's FileMode.
		if err := os.Chmod(*openDir, 0o777|os.ModeSticky); err != nil {
			return fail("opening %s to every user: %v", *openDir, err)
		}
	}
	return 0
}

// writeNew writes content to a new file at path with exactly mode, whatever
// the umask, replacing a file already there.
func writeNew(path string, mode fs.FileMode, content io.Reader) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, content); err != nil {
		file.Close()
		return err
	}
	if err := file.Chmod(mode); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}
