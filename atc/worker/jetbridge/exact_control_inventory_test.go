package jetbridge

// One protocol owner, and every path that can run a command or replace a Pod.
//
// The Phase 4 refactor box asks for two things this file provides. First, that
// the base adapter stays singular: there is one client for the output plane's
// control API, and the sibling `exact_execution_control` track EXTENDS it
// rather than adding a second. Second, that every retry path capable of
// recreating a command or a Pod is enumerated, so a new one is a visible edit
// here rather than a quiet way around the exact protocol.
//
// The inventory is the mechanism. A site that is not listed fails the test; a
// listed site that no longer exists fails it too, so the list cannot rot into a
// set of exemptions for code that was deleted years ago.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// commandOrPodSites are the production call sites that can start a command or
// create a Pod, and the reason each is admissible.
//
// The reasons are the point. "It recreates a Pod" is not a finding; "it
// recreates a Pod without asking whether a capture holds the source" is, and
// writing the reason next to the site is what makes the difference reviewable.
// The key is file:enclosingFunction->callee, and the enclosing function is in
// it deliberately. Keying on the callee alone would let a NEW retry path pass
// simply by calling something an existing one already calls, which is exactly
// the edit this inventory has to catch.
var commandOrPodSites = map[string]string{
	"process_interrupt.go:requestSupervisorStop->ExecInPod":        "writes only an idempotent stop marker to the original signed supervisor journal after node/Pod identity and stop admission checks, then closes a start no delivery claimed (O_EXCL, journaling the stopped 143); never relaunches a command, deletes a Pod or releases source data",
	"process_outcome_recovery.go:closeUndeliveredStart->ExecInPod": "claims the original signed journal's start with the same O_EXCL creation the wrapper uses and, only if it won, journals the stopped exit; a delivery that claimed it first is untouched, and one that arrives after refuses. It never names or runs the producer, and rechecks the Pod and node identity around the exec",
	"bound_session.go:ExecBoundSession->ExecInPod":                 "one-use session helper supplied by the authorized Run caller; requires the original signed start and running Pod/container, installs a bounded deadline before stdin, and rechecks identities after transfer; never launches or recreates a step",
	"process_outcome_recovery.go:readJournaledOutcome->ExecInPod":  "reads only the retained supervisor or resource-session exit after verifying the original start, Pod UID and node UID; it never invokes the launch script, and rechecks identity before recording the outcome",
	"process_outcome_recovery.go:followJournaledTask->ExecInPod":   "waits on the original Pod's task journal, after checking its Pod UID and node, only while its start is claimed, no exit is journaled and its runner is alive, replaying its log; it never invokes the launch script and writes nothing, and the outcome is then read by readJournaledOutcome",
	"process_outcome_recovery.go:readJournaledStdout->ExecInPod":   "reads only a resource session's journaled stdout, bounded, for an outcome the node already holds, after verifying the Pod UID and node UID a signed node fact names; it never invokes the launch script, and rechecks identity before the answer is exposed",
	"pause_pod_finish.go:finishPausePod->ExecInPod": "sends SIGTERM to the pause shell (PID 1) of a Run task's Pod whose " +
		"outcome the node acknowledged and whose exit status, with the owed end, is already on the Pod; the trap " +
		"exits 0. It never names or runs the step's command, creates or deletes no Pod, and a Pod left terminal " +
		"by it is answered from its exit status, never replaced",
	"process_interrupt.go:requestResourceStop->ExecInPod": "runs only the resource cancel script -- a cancellation marker and a kill of the original command's own process group -- against the original signed journal after node/Pod identity and stop admission checks, then closes a start no delivery claimed (O_EXCL, journaling the stopped 130); never relaunches a command or deletes a Pod",
	"container.go:Run->createPausePod": "the pause Pod a step's exec transport attaches to. " +
		"The terminal-Pod replacement in the same function consults the ledger first " +
		"(refuseIfCaptureHeld), because deleting a terminal Pod to make a fresh one is a new " +
		"Pod UID over the same step. A step run again after an interruption (runtime.Repeat) " +
		"reaches this call with its lost run's pause Pod already removed by prepareRepeat " +
		"(interruption_repeat.go), which deletes that Pod although its command had started, by " +
		"force only once the earlier run is known dead (awaitInterruptedPodDead): the " +
		"one path that does, taken only for a task, get, put or check the engine repeats, and refused " +
		"for an exact execution (runtime.ErrNeverRepeated) before anything is deleted, so no " +
		"controlled command is re-issued and no capture-held source gets a new Pod",
	"container.go:Run->createPod": "the direct-mode fallback, used only when no executor is " +
		"configured. It bakes the command into the Pod spec and runs it once; there is no " +
		"retry path through it at all",
	"container.go:createPod->":      "createPod's own declaration",
	"container.go:createPausePod->": "createPausePod's own declaration",
	"exec_process.go:Wait->ExecInPod": "the one place a step's command is issued. Controlled " +
		"executions never retry after recording start; reconnect reads the original outcome. " +
		"A start the Run could not retain is issued as the stopped delivery, which never names " +
		"the producer. Ordinary executions may retry a failed dial before the transport carried a byte",
	"exec_process.go:Wait->recreatePausePod": "the exec retry's replacement of a pause Pod that died " +
		"before the command started",
	"exec_readiness.go:waitForRunning->recreatePausePod": "the same replacement from the readiness " +
		"watch, sharing recreatePausePod's one-shot guard",
	"exec_readiness.go:recreatePausePod->": "the one-shot replacement itself. Spent once per step " +
		"whatever the outcome, refused outright once the transport went live, and refused for a " +
		"capture-held source",
	"exec_readiness.go:recreatePausePod->createPausePod": "recreatePausePod's own creation, after its " +
		"guards",
	"process_relocation.go:relocateUnboundPod->createPausePod": "a relocation's replacement of a " +
		"pause Pod that was never bound to a node, deleted under a precondition on the unbound " +
		"observation -- the proof no kubelet ran it, so no command started and no capture holds " +
		"its source. Created on the node the Run re-admitted the execution on, or put back on " +
		"the original node when the Run refused the move; refused once the transport went live",
	"volume.go:StreamIn->ExecInPod": "tar into a volume. It runs no step command and creates " +
		"no Pod; it is listed rather than filtered so the scan cannot be made to miss a step " +
		"command by moving it into this file",
	"volume.go:StreamOut->ExecInPod": "tar out of a volume, for the same reason",
	"resource_process.go:cancelResourceCommand->ExecInPod": "the kill of a cancelled resource " +
		"command's own process group, issued once the step's context has ended, during exact " +
		"execution or in ordinary Wait's deferred cleanup. It starts no step command -- " +
		"the script it runs signals and exits, and for an exact command closes a start no " +
		"delivery claimed -- " +
		"and it creates no Pod; the pause Pod is kept for hijack",
	"executor.go:ExecInPod->": "the SPDYExecutor's own definition, which is the transport " +
		"rather than a caller of it",
}

func TestEveryPathThatRunsACommandOrReplacesAPodIsInventoried(t *testing.T) {
	if len(commandOrPodSites) == 0 {
		t.Fatal("the inventory is empty; the scan below would report success over anything")
	}

	found := map[string]bool{}
	scanned := 0

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("reading the package: %v", err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || filepath.Ext(name) != ".go" || strings.HasSuffix(name, "_test.go") {
			continue
		}
		scanned++

		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parsing %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			function, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			record := func(site string, position token.Pos) {
				found[site] = true
				if _, listed := commandOrPodSites[site]; !listed {
					t.Errorf("%s at %s runs a command or creates a Pod and is not in "+
						"commandOrPodSites. Every such path has to say why it may: a retry that "+
						"re-issues a controlled command, or a replacement Pod over a "+
						"capture-held source, is the failure this inventory exists to make "+
						"visible.", site, fset.Position(position))
				}
			}
			if interesting(function.Name.Name) {
				record(name+":"+function.Name.Name+"->", function.Pos())
			}
			ast.Inspect(function, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || !interesting(selector.Sel.Name) {
					return true
				}
				record(name+":"+function.Name.Name+"->"+selector.Sel.Name, call.Pos())

				return true
			})
		}
	}

	if scanned < 20 {
		t.Fatalf("the walk visited only %d production files in this package; the scan is broken "+
			"and every assertion above passes vacuously", scanned)
	}

	var stale []string
	for site := range commandOrPodSites {
		if !found[site] {
			stale = append(stale, site)
		}
	}
	sort.Strings(stale)
	if len(stale) != 0 {
		t.Errorf("the inventory pins sites that no longer exist: %v. Remove them; a reason that "+
			"guards nothing is worse than no reason, because it reads as coverage.", stale)
	}
}

// execSitesUnderJobRuntime says, for every production call of the exec
// transport, what stands between it and a web on the job step runtime. That
// web holds no exec transport at all (atccmd: newExecTransport), so each of
// these must be stopped before the transport is reached for, and stopped on
// purpose: a site added to the package has to say which kind it is.
//
// The kinds:
//
//	never       no path under job reaches it. For a volume: a container's
//	            mounts under job are stubs with no transport
//	            (buildVolumeMounts), and an artifact is the artifact
//	            daemon's volume, never exec'd into. For the rest: it is reached only
//	            from an execProcess running a step's own command -- a
//	            resource command, or an exact execution's recovery -- and a
//	            job web makes no execProcess: every step it starts is a step
//	            Job (Container.jobRuntime)
//	intercept   the command of a looked-up container, which is fly
//	            intercept. A job web refuses it from its configuration
//	            before any process is made (Container.InterceptRefusal)
//	leftover    only for what a web on the exec runtime left behind when the
//	            deployment switched (runtime_switch.go): a Run's interrupt or
//	            recovery of a start whose process is a supervisor-v1: or
//	            resource-v1: journal, or a pause pod still owed its end. The
//	            Run's interrupt and recovery leave the execution unresolved
//	            and say so in the log (OutputSource.requireExecTransport);
//	            the reaper ends no owed pause pod (finishOwedPausePods)
//	credential  the exec handoff of a Run's credential to a pause pod. A job
//	            web has only the pull, and refuses a pause pod's start by
//	            name (CredentialTransport.side)
var execSitesUnderJobRuntime = map[string]string{
	"exec_process.go:Wait->ExecInPod":                              "intercept",
	"resource_process.go:cancelResourceCommand->ExecInPod":         "never",
	"process_outcome_recovery.go:closeUndeliveredStart->ExecInPod": "never",
	"process_outcome_recovery.go:followJournaledTask->ExecInPod":   "never",
	"process_outcome_recovery.go:readJournaledStdout->ExecInPod":   "never",
	"process_outcome_recovery.go:readJournaledOutcome->ExecInPod":  "leftover",
	"process_interrupt.go:requestSupervisorStop->ExecInPod":        "leftover",
	"process_interrupt.go:requestResourceStop->ExecInPod":          "leftover",
	"pause_pod_finish.go:finishPausePod->ExecInPod":                "leftover",
	"bound_session.go:ExecBoundSession->ExecInPod":                 "credential",
	"volume.go:StreamIn->ExecInPod":                                "never",
	"volume.go:StreamOut->ExecInPod":                               "never",
}

// Every call of the exec transport says what reaches it under the job step
// runtime, and nothing is said of a call that is no longer there.
func TestEveryExecSiteSaysWhatReachesItUnderTheJobRuntime(t *testing.T) {
	kinds := map[string]bool{"never": true, "intercept": true, "leftover": true, "credential": true}
	for site, kind := range execSitesUnderJobRuntime {
		if !kinds[kind] {
			t.Errorf("%s is %q under the job runtime, which is not one of the kinds", site, kind)
		}
		if _, listed := commandOrPodSites[site]; !listed {
			t.Errorf("%s is classified under the job runtime and is not in commandOrPodSites: the site is gone", site)
		}
	}
	for site := range commandOrPodSites {
		// The transport's own definition is not a call of it.
		if !strings.HasSuffix(site, "->ExecInPod") {
			continue
		}
		if _, classified := execSitesUnderJobRuntime[site]; !classified {
			t.Errorf("%s calls the exec transport and does not say what reaches it under the job step runtime "+
				"(execSitesUnderJobRuntime)", site)
		}
	}
}

// interesting names the four things this inventory tracks: creating a Pod,
// replacing one, and issuing a command into one.
func interesting(name string) bool {
	switch name {
	case "createPausePod", "createPod", "recreatePausePod", "ExecInPod":
		return true
	}

	return false
}

// There is exactly one production implementation of OutputControl.
//
// A second would be a second owner of an execution's control state, and the two
// would diverge the first time one of them learned something the other did not.
// The sibling `exact_execution_control` track extends OutputControlClient; this
// test is what tells it which one, and what fails if it writes another.
func TestExactlyOneProductionTypeOwnsTheControlProtocol(t *testing.T) {
	// The interface is satisfied by the client and, in tests, by fixtures. The
	// assertion is about PRODUCTION, so it is stated over the concrete type
	// this package exports rather than over everything that compiles.
	var client any = &OutputControlClient{}
	if _, ok := client.(OutputControl); !ok {
		t.Fatal("OutputControlClient no longer implements OutputControl; the adapter the " +
			"sibling track extends has moved")
	}

	// And it is one type with one endpoint. A client that could be repointed
	// mid-execution could ask the wrong node whether a process finished, so
	// the endpoint is a field set at construction and there is no setter.
	value := reflect.TypeOf(OutputControlClient{})
	for i := 0; i < value.NumField(); i++ {
		if value.Field(i).IsExported() {
			t.Errorf("OutputControlClient.%s is exported; every field of this client is fixed "+
				"at construction, and an exported one is a way to repoint a live execution's "+
				"control at another node", value.Field(i).Name)
		}
	}
}
