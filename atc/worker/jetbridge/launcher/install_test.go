package launcher

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// testAnchor is a certificate for the install tests to write; what it says
// does not matter to them.
const testAnchor = `-----BEGIN CERTIFICATE-----
MIIBvTCCAW+gAwIBAgIQM2HBXPea0vLoRzqsaRgPQTAFBgMrZXAwJDEiMCAGA1UE
AxMZSmV0QnJpZGdlIHN0ZXAgY2hhbm5lbCBDQTAgFw0yNjAxMDEwMDAwMDBaGA85
OTk5MTIzMTIzNTk1OVowJDEiMCAGA1UEAxMZSmV0QnJpZGdlIHN0ZXAgY2hhbm5l
bCBDQTAqMAUGAytlcAMhAJLqW2lWD6hz0NmD/6IXSSWi5ulVxOo25MRuleA9ryOh
o4G0MIGxMA4GA1UdDwEB/wQEAwICBDASBgNVHRMBAf8ECDAGAQH/AgEAMB0GA1Ud
DgQWBBRcIoKG2OV6cb2lE/8Oes9t3jZXeTBsBgNVHR4BAf8EYjBgoCwwKoIoamIt
Y29uY291cnNlLWpldGJyaWRnZS13ZWItc3RlcC5jaWNkLnN2Y6EwMAqHCAAAAAAA
AAAAMCKHIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAMAUGAytlcANB
AH/UtSJ2K3Q6sanQijf3vZG2aQ2eF4AsIl/QGEL8Ox++28/lqQXGPVW6Pk3UHQ2/
d9eg2asb91MPQ7D0KR3xrQM=
-----END CERTIFICATE-----
`

// runInstall runs the launcher as its init container does, under a umask
// that would hide what it writes from every other user if it were heeded.
func runInstall(t *testing.T, args ...string) (int, string) {
	t.Helper()
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	var stderr bytes.Buffer
	code := Run(append([]string{InstallMode}, args...), nil, nil, &stderr)
	return code, stderr.String()
}

func mode(t *testing.T, path string) fs.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode()
}

// The launcher init runs the launcher, which copies itself: the copy is this
// binary, and any user can read and run it.
func TestInstallCopiesTheLauncherForEveryUserToRun(t *testing.T) {
	to := filepath.Join(t.TempDir(), "jb-launcher")
	if code, stderr := runInstall(t, "--to="+to); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(to)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the copy is %d bytes and differs from this binary's %d", len(got), len(want))
	}
	if got := mode(t, to).Perm(); got != 0o555 {
		t.Errorf("the copy's mode is %o, want 555", got)
	}
	// And it runs: as the launcher, since the helper marker is set.
	copied := exec.Command(to, "--termination-message", "", "--", "true")
	copied.Env = append(os.Environ(), helperEnv+"=1")
	if out, err := copied.CombinedOutput(); err != nil {
		t.Fatalf("running the copy: %v: %s", err, out)
	}

	// A second run replaces a copy already there, read-only as it is.
	if code, stderr := runInstall(t, "--to="+to); code != 0 {
		t.Fatalf("installing over a copy: exit %d: %s", code, stderr)
	}
}

// The trust anchor arrives in the init container's environment and leaves as
// a file every user can read and none can write.
func TestInstallWritesTheTrustAnchorItWasGiven(t *testing.T) {
	dir := t.TempDir()
	to, anchor := filepath.Join(dir, "jb-launcher"), filepath.Join(dir, "step-ca.pem")
	t.Setenv(TrustAnchorEnv, testAnchor)
	if code, stderr := runInstall(t, "--to="+to, "--trust-anchor-file="+anchor); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	got, err := os.ReadFile(anchor)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != testAnchor {
		t.Fatalf("the file holds %q, want the anchor byte for byte", got)
	}
	if got := mode(t, anchor).Perm(); got != 0o444 {
		t.Errorf("the anchor's mode is %o, want 444", got)
	}

	// Without the flag nothing is written, whatever the environment holds.
	other := t.TempDir()
	if code, stderr := runInstall(t, "--to="+filepath.Join(other, "jb-launcher")); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if entries, _ := os.ReadDir(other); len(entries) != 1 {
		t.Errorf("an install with no anchor file wrote %d files, want the launcher alone", len(entries))
	}
}

// An anchor that is not one fails the init, so the pod never starts a main
// container that could not verify the web.
func TestInstallRefusesAnAnchorThatHoldsNoCertificate(t *testing.T) {
	for name, value := range map[string]string{
		"empty":     "",
		"not PEM":   "the anchor",
		"a key":     "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n",
		"truncated": testAnchor[:len(testAnchor)/2],
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			anchor := filepath.Join(dir, "step-ca.pem")
			t.Setenv(TrustAnchorEnv, value)
			code, stderr := runInstall(t, "--to="+filepath.Join(dir, "jb-launcher"), "--trust-anchor-file="+anchor)
			if code != exitUsage || !strings.Contains(stderr, "$"+TrustAnchorEnv+" holds no PEM certificate") {
				t.Fatalf("exit %d, stderr %q", code, stderr)
			}
			if _, err := os.Stat(anchor); err == nil {
				t.Error("an anchor file was written")
			}
		})
	}
}

// The answer directory is the kubelet's, root-owned; a resource command may
// run as any user and writes its answer there.
func TestInstallOpensADirectoryToEveryUser(t *testing.T) {
	dir := t.TempDir()
	answer := filepath.Join(dir, "answer")
	if err := os.Mkdir(answer, 0o700); err != nil {
		t.Fatal(err)
	}
	if code, stderr := runInstall(t, "--to="+filepath.Join(dir, "jb-launcher"), "--open-dir="+answer); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if got := mode(t, answer); got.Perm() != 0o777 || got&os.ModeSticky == 0 {
		t.Errorf("the directory's mode is %v, want every user to write and the sticky bit", got)
	}

	code, stderr := runInstall(t, "--to="+filepath.Join(dir, "jb-launcher"), "--open-dir="+filepath.Join(dir, "absent"))
	if code != exitUsage || !strings.Contains(stderr, "opening") {
		t.Errorf("a directory that is not there: exit %d, stderr %q", code, stderr)
	}
}

func TestInstallNeedsADestinationAndTakesNoCommand(t *testing.T) {
	dir := t.TempDir()
	for name, args := range map[string][]string{
		"no destination":  nil,
		"a command":       {"--to=" + filepath.Join(dir, "jb-launcher"), "--", "true"},
		"an unknown flag": {"--to=" + filepath.Join(dir, "jb-launcher"), "--envelope-url=http://web"},
		"nowhere to copy": {"--to=" + filepath.Join(dir, "absent", "jb-launcher")},
	} {
		if code, stderr := runInstall(t, args...); code != exitUsage || !strings.Contains(stderr, "jb-launcher install") {
			t.Errorf("%s: exit %d, stderr %q", name, code, stderr)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("a refused install wrote %v", entries)
	}
}

// A step's command may be called install. The runtime puts "--" before every
// command, and behind it the word is the command's name, not the mode.
func TestACommandCalledInstallIsRunAsACommand(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "ran")
	script := "#!/bin/sh\necho \"$@\" > " + marker + "\n"
	if err := os.WriteFile(filepath.Join(bin, "install"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	code, _, stderr, _ := runLauncher(t, "--", "install", "--to="+filepath.Join(dir, "copied"))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	ran, err := os.ReadFile(marker)
	if err != nil || !strings.Contains(string(ran), "--to=") {
		t.Fatalf("the command called install did not run with its arguments: %q (%v)", ran, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "copied")); err == nil {
		t.Error("the launcher installed itself instead of running the command")
	}
}
