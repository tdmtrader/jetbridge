package atccmd

import (
	"bytes"
	"reflect"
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
