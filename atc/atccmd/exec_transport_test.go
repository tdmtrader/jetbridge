package atccmd

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	"github.com/concourse/concourse/atc/worker/jetbridge"
	"github.com/concourse/concourse/hangar"
)

// reaperExecTransport reads the exec transport a Reaper was handed. The field
// is unexported, so the test reads it by reflection; a rename fails here,
// loudly, rather than passing.
func reaperExecTransport(t *testing.T, reaper *jetbridge.Reaper) jetbridge.PodExecutor {
	t.Helper()
	field := reflect.ValueOf(reaper).Elem().FieldByName("executor")
	if !field.IsValid() {
		t.Fatal("jetbridge.Reaper has no executor field; update reaperExecTransport")
	}
	if field.IsNil() {
		return nil
	}
	return reflect.NewAt(field.Type(), field.Addr().UnsafePointer()).Elem().Interface().(jetbridge.PodExecutor)
}

// A web on the job step runtime constructs no exec transport, anywhere: not
// for the reaper, the workers, the output source or the Run credential
// delivery. That is what lets its Role carry no pods/exec
// (deploy/chart/templates/rbac.yaml). A web on exec constructs one and hands
// the same one to all four.
//
// Every holder is looked at under both runtimes, so a holder this test failed
// to find fails it under exec rather than passing under job.
func TestOnlyAWebOnTheExecStepRuntimeHoldsAnExecTransport(t *testing.T) {
	for _, tc := range []struct {
		runtime string
		holds   bool
	}{
		{jetbridge.StepRuntimeExec, true},
		{jetbridge.StepRuntimeJob, false},
	} {
		t.Run(tc.runtime, func(t *testing.T) {
			cmd := jetbridgeCommand(t)
			cmd.Kubernetes.StepRuntime = tc.runtime
			cmd.Kubernetes.LauncherImage = "registry.example/jetbridge:1"
			cmd.Kubernetes.OutputPlaneEnabled = true
			signer, err := hangar.NewSigner(bytes.Repeat([]byte{0x57}, 32), 15*time.Minute, nil)
			if err != nil {
				t.Fatal(err)
			}
			cmd.hangarSigner = signer

			rt, err := cmd.jetbridgeConfig()
			if err != nil {
				t.Fatalf("assemble: %v", err)
			}
			if rt.config.StepRuntime != tc.runtime {
				t.Fatalf("assembled the %q step runtime, want %q", rt.config.StepRuntime, tc.runtime)
			}
			factory, _, err := cmd.workerFactory(lagertest.NewTestLogger("worker-factory"), nil, nil, nil)
			if err != nil {
				t.Fatalf("worker factory: %v", err)
			}
			components, err := cmd.jetbridgeComponents(lagertest.NewTestLogger("test"), nil, nil, nil)
			if err != nil {
				t.Fatalf("runtime components: %v", err)
			}
			source := cmd.hangarOutputSource
			if source == nil {
				t.Fatal("the wiring built no output source: this test looks at nothing")
			}
			delivery, err := cmd.credentialTransport(lagertest.NewTestLogger("delivery"), source)
			if err != nil {
				t.Fatalf("Run credential delivery: %v", err)
			}

			holders := map[string]bool{
				"the runtime":                 rt.execTransport != nil,
				"the reaper":                  reaperExecTransport(t, findReaper(t, components)) != nil,
				"the worker factory":          factory.K8sExecutor != nil,
				"the output source":           source.HasExecTransport(),
				"the Run credential delivery": delivery.Exec != nil,
			}
			for holder, holds := range holders {
				if holds != tc.holds {
					t.Errorf("under %s, %s holds an exec transport: %t, want %t", tc.runtime, holder, holds, tc.holds)
				}
			}
			if tc.holds {
				if reaperExecTransport(t, findReaper(t, components)) != rt.execTransport || factory.K8sExecutor != rt.execTransport {
					t.Error("the reaper or the workers hold an exec transport of their own, not the web's one")
				}
			}
			// The pull is the other side of the same choice.
			if pulls := delivery.Pull != nil; pulls == tc.holds {
				t.Errorf("under %s, the Run credential is pulled: %t", tc.runtime, pulls)
			}
		})
	}
}

// The exec transport is constructed in one place, the one that decides
// whether this web holds one. A second construction anywhere in the binary
// would be an exec transport a web on job holds after all, which its Role
// does not allow for. Every production file of the module is parsed (not the
// tests, and not the nested modules, which are test tiers that build their
// own workers), and each call is named by the function it is in.
func TestTheExecTransportIsConstructedOnlyWhereTheWebDecidesToHoldOne(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("%s is not the module root: %v", root, err)
	}

	var callers []string
	parsed := 0
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() {
			if path == root {
				return nil
			}
			if strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor" || name == "testdata" {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		parsed++
		rel, _ := filepath.Rel(root, path)
		for _, decl := range file.Decls {
			// A call outside any function is a package-level initializer.
			in := "package level"
			if fn, ok := decl.(*ast.FuncDecl); ok {
				in = fn.Name.Name
			}
			ast.Inspect(decl, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				var called string
				switch fun := call.Fun.(type) {
				case *ast.Ident:
					called = fun.Name
				case *ast.SelectorExpr:
					called = fun.Sel.Name
				}
				if called == "NewSPDYExecutor" {
					callers = append(callers, filepath.ToSlash(rel)+":"+in)
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if parsed == 0 {
		t.Fatal("no production file was parsed: this test looked at nothing")
	}
	want := []string{"atc/atccmd/wiring_jetbridge.go:newExecTransport"}
	if !reflect.DeepEqual(callers, want) {
		t.Errorf("NewSPDYExecutor is called in %v, want only %v", callers, want)
	}
}
