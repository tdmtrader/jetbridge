package jetbridge

// The exec that ends a finished Run task's pause container is `kill -TERM 1`.
// In a Pod, PID 1 is the pause shell. On a host it is whatever that host runs
// as PID 1: in the pipeline's test tasks, the task's launcher, which forwards
// the signal to the task, and the test job dies. So no executor that runs
// execs on the host may ever run it -- and this file is what makes a new one
// say so.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// executorsThatRunNothingOnTheHost are the ExecInPod implementations in this
// package's tests and in the brine steps that do not consult IsPausePodFinish,
// keyed "<directory>:<receiver type>", each with why it may not. Anything else
// that implements ExecInPod must refuse the finish itself.
var executorsThatRunNothingOnTheHost = map[string]string{
	".:countingExecutor":              "counts calls and returns nil",
	".:completedOutputExecutor":       "returns a fixed exit and runs nothing",
	".:cancelledOutputExecutor":       "waits for cancellation and runs nothing",
	".:exitedOutputExecutor":          "waits for cancellation and runs nothing",
	".:undeliveredExecutor":           "waits for cancellation and runs nothing",
	".:destroyingExecutor":            "writes a line to stdout and runs nothing",
	".:cancellingExecutor":            "records calls and runs nothing",
	".:mainOutputExecutor":            "writes a line to stdout and runs nothing",
	".:idleExecutor":                  "returns nil",
	".:fakeExecExecutor":              "records calls; its spec funcs never see the command",
	".:severingExecutor":              "wraps the live tier's SPDY executor, which execs into a real Pod",
	".:stoppedResourceExecutor":       "runs only cancel-resource on the host and refuses every other purpose",
	"brine/steps:runWitnessExecutor":  "hands every exec to localExecutor, which refuses the finish",
	"brine/steps:lostOutcomeExecutor": "hands every exec to localExecutor, which refuses the finish",
}

func TestEveryHostExecutorRefusesThePausePodFinish(t *testing.T) {
	found := map[string]bool{}
	var missing []string
	for _, dir := range []string{".", "brine/steps"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, ".go") {
				continue
			}
			// This package's own production code holds the one real executor;
			// the brine steps are all test code.
			if dir == "." && !strings.HasSuffix(name, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv == nil || fn.Name.Name != "ExecInPod" || fn.Body == nil {
					continue
				}
				key := dir + ":" + receiverName(fn.Recv.List[0].Type)
				found[key] = true
				refuses := false
				ast.Inspect(fn.Body, func(node ast.Node) bool {
					if ident, ok := node.(*ast.Ident); ok && ident.Name == "IsPausePodFinish" {
						refuses = true
					}
					return !refuses
				})
				if !refuses && executorsThatRunNothingOnTheHost[key] == "" {
					missing = append(missing, key+" ("+name+")")
				}
			}
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("these ExecInPod implementations neither refuse IsPausePodFinish nor say why they run nothing on the host:\n  %s",
			strings.Join(missing, "\n  "))
	}
	for key := range executorsThatRunNothingOnTheHost {
		if !found[key] {
			t.Errorf("%s is listed as running nothing on the host, but no such ExecInPod exists: drop it from the list", key)
		}
	}
	if !found["brine/steps:localExecutor"] || !found[".:hostPodExecutor"] {
		t.Fatalf("the scan found neither host executor it exists for; it proves nothing (found %v)", found)
	}
}

func receiverName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return receiverName(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.IndexExpr:
		return receiverName(e.X)
	}
	return "?"
}

// The host executors themselves: given the finish's purpose, whatever the
// command, they run nothing.
func TestTheHostExecutorsRunNoPausePodFinish(t *testing.T) {
	for name, executor := range map[string]PodExecutor{
		"hostPodExecutor":           &hostPodExecutor{},
		"stoppedSupervisorExecutor": &stoppedSupervisorExecutor{},
		"lateAnswerExecutor":        &lateAnswerExecutor{},
		"restartedWebExecutor":      &restartedWebExecutor{},
		"controlExecutor":           &controlExecutor{run: func(int) error { return nil }},
	} {
		t.Run(name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "ran")
			_ = executor.ExecInPod(t.Context(), "ns", "pod", mainContainerName,
				[]string{"sh", "-c", "touch " + marker}, nil, nil, nil, false, ExecAttrs{Purpose: PausePodFinishPurpose})
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("the executor ran a pause pod finish on the host")
			}
		})
	}
}
