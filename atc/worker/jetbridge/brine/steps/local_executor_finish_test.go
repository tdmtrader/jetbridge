package steps

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/concourse/concourse/atc/worker/jetbridge"
)

// localExecutor runs execs as host processes, and the exec that ends a
// finished Run task's pause container is `kill -TERM 1`: on a CI host that
// signals the task's launcher, and the brine job dies. It must never run it,
// whatever the command says. (Named for `make test-brine-guards`.)
func TestLocalExecutorGuardNeverRunsAPausePodFinish(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	for _, executor := range []jetbridge.PodExecutor{
		localExecutor{},
		runWitnessExecutor{},
		lostOutcomeExecutor{},
	} {
		err := executor.ExecInPod(context.Background(), "ns", "pod", "main",
			[]string{"sh", "-c", "touch " + marker}, nil, nil, nil, false,
			jetbridge.ExecAttrs{Purpose: jetbridge.PausePodFinishPurpose})
		if err != nil {
			t.Fatalf("%T refused a pause pod finish with an error: %v", executor, err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%T ran a pause pod finish on the host", executor)
		}
	}
}
