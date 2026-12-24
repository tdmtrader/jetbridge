package jetbridge

// The exec that ends a finished Run task's pause container is `kill -TERM 1`.
// In a Pod, PID 1 is the pause shell. On a host it is whatever that host runs
// as PID 1: in the pipeline's test tasks, the task's launcher, which forwards
// the signal to the task, and the test job dies. So no executor that runs
// execs on the host may ever run it -- and this file is what makes a new one
// say so.

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// executorsThatRunNothingOnTheHost are the ExecInPod implementations in the
// repository that do not consult IsPausePodFinish, keyed
// "<directory from the repository root>:<receiver type>", each with why it
// may not. Anything else that implements ExecInPod must refuse the finish.
var executorsThatRunNothingOnTheHost = map[string]string{
	"atc/worker/jetbridge:SPDYExecutor":                    "the production executor: it execs into a real Pod, whose PID 1 is the pause shell",
	"atc/worker/jetbridge:countingExecutor":                "counts calls and returns nil",
	"atc/worker/jetbridge:completedOutputExecutor":         "returns a fixed exit and runs nothing",
	"atc/worker/jetbridge:cancelledOutputExecutor":         "waits for cancellation and runs nothing",
	"atc/worker/jetbridge:exitedOutputExecutor":            "waits for cancellation and runs nothing",
	"atc/worker/jetbridge:undeliveredExecutor":             "waits for cancellation and runs nothing",
	"atc/worker/jetbridge:destroyingExecutor":              "writes a line to stdout and runs nothing",
	"atc/worker/jetbridge:cancellingExecutor":              "records calls and runs nothing",
	"atc/worker/jetbridge:mainOutputExecutor":              "writes a line to stdout and runs nothing",
	"atc/worker/jetbridge:idleExecutor":                    "returns nil",
	"atc/worker/jetbridge:fakeExecExecutor":                "records calls; its spec funcs never see the command",
	"atc/worker/jetbridge:severingExecutor":                "wraps the live tier's SPDY executor, which execs into a real Pod",
	"atc/worker/jetbridge:stoppedResourceExecutor":         "runs only cancel-resource on the host and refuses every other purpose",
	"atc/worker/jetbridge:lastWordsExecutor":               "writes a line to stdout and runs nothing",
	"atc/worker/jetbridge:tarLikeExecutor":                 "drains stdin, returns a fixed exit and runs nothing",
	"atc/worker/jetbridge:endedPodExecutor":                "records the purpose, refuses every exec and runs nothing",
	"atc/worker/jetbridge:scriptedExecutor":                "counts calls, returns a scripted error and runs nothing",
	"atc/worker/jetbridge/brine/steps:runWitnessExecutor":  "hands every exec to localExecutor, which refuses the finish",
	"atc/worker/jetbridge/brine/steps:lostOutcomeExecutor": "hands every exec to localExecutor, which refuses the finish",
}

// guardSkippedDirs are trees that hold no ExecInPod of ours.
var guardSkippedDirs = map[string]bool{"vendor": true, "node_modules": true, ".git": true, ".claude": true}

// Walks the whole repository from its root -- the root module and the nested
// brine module (atc/worker/jetbridge/brine, its own go.mod) alike -- for every
// method named ExecInPod, in test and production files.
func TestEveryHostExecutorRefusesThePausePodFinish(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("%s is not the repository root: %v", root, err)
	}
	found := map[string]bool{}
	var missing []string
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != root && guardSkippedDirs[entry.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Contains(source, []byte("ExecInPod(")) {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, source, 0)
		if err != nil {
			return err
		}
		dir, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Name.Name != "ExecInPod" || fn.Body == nil {
				continue
			}
			key := filepath.ToSlash(dir) + ":" + receiverName(fn.Recv.List[0].Type)
			found[key] = true
			refuses := false
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				if ident, ok := node.(*ast.Ident); ok && ident.Name == "IsPausePodFinish" {
					refuses = true
				}
				return !refuses
			})
			if !refuses && executorsThatRunNothingOnTheHost[key] == "" {
				missing = append(missing, key+" ("+filepath.Base(path)+")")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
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
	// The two host executors it exists for, one in each module: a walk that
	// missed either proves nothing.
	for _, key := range []string{"atc/worker/jetbridge/brine/steps:localExecutor", "atc/worker/jetbridge:hostPodExecutor"} {
		if !found[key] {
			t.Fatalf("the walk did not find %s; it proves nothing (found %v)", key, found)
		}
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

// The host executors themselves run no pause pod finish: not given its
// purpose, whatever the command, and not given its command with no purpose.
func TestTheHostExecutorsRunNoPausePodFinish(t *testing.T) {
	for name, executor := range map[string]PodExecutor{
		"hostPodExecutor":           &hostPodExecutor{},
		"stoppedSupervisorExecutor": &stoppedSupervisorExecutor{},
		"lateAnswerExecutor":        &lateAnswerExecutor{},
		"restartedWebExecutor":      &restartedWebExecutor{},
		"controlExecutor":           &controlExecutor{run: func(int) error { return nil }},
	} {
		t.Run(name+" given the purpose", func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "ran")
			_ = executor.ExecInPod(t.Context(), "ns", "pod", mainContainerName,
				[]string{"sh", "-c", "touch " + marker}, nil, nil, nil, false, ExecAttrs{Purpose: PausePodFinishPurpose})
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("the executor ran a pause pod finish on the host")
			}
		})
		t.Run(name+" given the command alone", func(t *testing.T) {
			// The literal command, with no purpose. PATH names an empty
			// directory, so an executor that failed to refuse cannot find sh
			// and signals nothing: it errors, where a refusal answers nil.
			t.Setenv("PATH", t.TempDir())
			if err := executor.ExecInPod(t.Context(), "ns", "pod", mainContainerName,
				[]string{"sh", "-c", "kill -TERM 1"}, nil, nil, nil, false, ExecAttrs{}); err != nil {
				t.Fatalf("the executor tried to run the pause pod finish's command: %v", err)
			}
		})
	}
}
