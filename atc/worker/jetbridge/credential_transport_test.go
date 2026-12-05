package jetbridge

import (
	"slices"
	"testing"

	"k8s.io/client-go/kubernetes/fake"
)

// The exec transport's helper and socket are the operator's, checked when the
// transport is built: one that exists can always name its command, so a
// misconfiguration never spends a Run's one-use claim.
func TestExecCredentialTransportNamesAnAbsoluteHelperAndSocket(t *testing.T) {
	source := NewOutputSource(fake.NewSimpleClientset(), NewConfig("test-ns", ""), nil)
	for name, tc := range map[string]struct {
		source         *OutputSource
		helper, socket string
	}{
		"no output source":  {nil, "/usr/local/bin/worker", "/dev/shm/auth.sock"},
		"a relative helper": {source, "worker", "/dev/shm/auth.sock"},
		"a relative socket": {source, "/usr/local/bin/worker", "auth.sock"},
		"no helper":         {source, "", "/dev/shm/auth.sock"},
	} {
		if _, err := NewExecCredentialTransport(tc.source, tc.helper, tc.socket); err == nil {
			t.Errorf("%s: a transport was built", name)
		}
	}
	transport, err := NewExecCredentialTransport(source, "/usr/local/bin/worker", "/dev/shm/auth.sock")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/usr/local/bin/worker", "auth-handoff", "--socket", "/dev/shm/auth.sock", "--run-id", "417"}
	if got := transport.Command(417); !slices.Equal(got, want) {
		t.Fatalf("the helper command is %v, want %v", got, want)
	}
}
