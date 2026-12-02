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
// given its purpose whatever the command, or its command with no purpose.
// (Named for `make test-brine-guards`.)
func TestLocalExecutorGuardNeverRunsAPausePodFinish(t *testing.T) {
	executors := []jetbridge.PodExecutor{localExecutor{}, runWitnessExecutor{}, lostOutcomeExecutor{}}
	t.Run("given the purpose", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		for _, executor := range executors {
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
	})
	t.Run("given the command alone", func(t *testing.T) {
		// PATH names an empty directory, so an executor that failed to refuse
		// cannot find sh and signals nothing: it errors, where a refusal
		// answers nil.
		t.Setenv("PATH", t.TempDir())
		for _, executor := range executors {
			if err := executor.ExecInPod(context.Background(), "ns", "pod", "main",
				[]string{"sh", "-c", "kill -TERM 1"}, nil, nil, nil, false, jetbridge.ExecAttrs{}); err != nil {
				t.Fatalf("%T tried to run the pause pod finish's command: %v", executor, err)
			}
		}
	})
}
