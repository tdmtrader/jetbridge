package tests

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

// A Concourse task declares the directories it wants as `inputs`, and the
// scheduler refuses to run it unless every one of them exists in the build
// plan. Outputs do NOT cross job boundaries -- a job sees only its own steps
// and whatever it `get`s -- so a task input satisfied three jobs earlier is not
// satisfied at all.
//
// 473829956f shipped exactly that: it added a `web-public` output to
// build-image's build-frontend task and pasted the consuming block into
// tag-rc's create-rc-tag as well, a job that runs *earlier* and produces
// nothing of the sort. The task would have failed on its missing input,
// breaking the chain one job before the one the commit set out to fix. Nothing
// caught it -- the YAML is well-formed, and `fly validate-pipeline` checks
// schema, not reachability.
//
// So walk the graph: for every task, every declared input must be produced by
// an earlier step in the same job.
func TestPipelineTaskInputsAreSatisfied(t *testing.T) {
	for _, path := range pipelineFiles(t) {
		pipeline := loadPipeline(t, path)
		name := filepath.Base(path)

		for _, job := range pipeline.Jobs {
			// Artifact names visible at the current point in the plan.
			available := map[string]bool{}

			for _, step := range flattenPlan(job.Plan) {
				if step.Get != "" {
					// `get: x` produces a directory named x, unless renamed.
					produced := step.Get
					if step.Resource != "" {
						produced = step.Get
					}
					available[produced] = true
				}

				if step.Put != "" {
					available[step.Put] = true
				}

				if step.Task == "" {
					continue
				}

				for _, in := range step.Config.Inputs {
					if in.Optional {
						continue
					}
					bound := false
					if pipeline.Template {
						for _, route := range step.RunInputs {
							bound = bound || route.Name != "" && route.Input == in.Name
						}
					}
					if !available[in.Name] && !bound {
						t.Errorf(
							"%s: job %q, task %q declares input %q, "+
								"which no earlier step in that job produces "+
								"(available: %s).\n"+
								"Task outputs do not cross jobs -- if it is built "+
								"elsewhere, that job must build it too, or pass it "+
								"through a resource.",
							name, job.Name, step.Task, in.Name,
							strings.Join(sortedKeys(available), ", "),
						)
					}
				}

				for _, out := range step.Config.Outputs {
					available[out.Name] = true
				}
			}
		}
	}
}

// A task that declares an output nothing writes hands the next task an empty
// directory. That is how a stale frontend ships: the consumer's guard checks
// the file is non-empty, but a guard nobody reaches proves nothing. Require
// that a declared output is at least mentioned by the script that claims it.
func TestPipelineDeclaredOutputsAreWritten(t *testing.T) {
	for _, path := range pipelineFiles(t) {
		pipeline := loadPipeline(t, path)
		name := filepath.Base(path)

		for _, job := range pipeline.Jobs {
			for _, step := range flattenPlan(job.Plan) {
				if step.Task == "" {
					continue
				}

				script := strings.Join(step.Config.Run.Args, "\n")

				for _, out := range step.Config.Outputs {
					if !strings.Contains(script, out.Name) {
						t.Errorf(
							"%s: job %q, task %q declares output %q but its "+
								"script never mentions it, so the next task "+
								"receives an empty directory.",
							name, job.Name, step.Task, out.Name,
						)
					}
				}
			}
		}
	}
}

// `attempts: N` reruns the whole task, which is right for a flaky download and
// wrong for an operation that destroys history.
//
// The bar here is deliberately narrow. Most mutations in this pipeline are
// idempotent -- `docker push` of identical content, `kubectl apply`, a rollout
// restart -- and re-running them costs time, not correctness. What is not
// recoverable is a force-push or a remote-ref delete: the second attempt cannot
// tell whether the first one already moved the ref, and whatever was there
// before is gone either way.
//
// Both used to be here. The RC tag was force-pushed under `attempts: 2` -- a
// retried force-push, which is not a record of anything -- and the release task
// force-pushed HEAD to main, silently discarding any commit on main that was
// not an ancestor. Both are gone; this keeps them gone.
func TestPipelineDoesNotRetryDestructiveGit(t *testing.T) {
	destructive := []string{
		"git push --force",
		"git push -f",
		"git push --delete",
		"git push origin :",
	}

	for _, path := range pipelineFiles(t) {
		pipeline := loadPipeline(t, path)
		name := filepath.Base(path)

		for _, job := range pipeline.Jobs {
			for _, step := range flattenPlan(job.Plan) {
				if step.Task == "" {
					continue
				}

				// Comments in these scripts quote the very commands they
				// explain the removal of -- the release task documents the
				// `git push --force origin HEAD:refs/heads/main` it no longer
				// runs. Matching prose as if it were code makes this test fire
				// on its own changelog.
				script := stripShellComments(strings.Join(step.Config.Run.Args, "\n"))
				for _, d := range destructive {
					if !strings.Contains(script, d) {
						continue
					}

					// A force-push is worth flagging on its own; under
					// `attempts:` it is worse. Report either way, and say which.
					if step.Attempts > 1 {
						t.Errorf(
							"%s: job %q, task %q runs %q under attempts: %d. "+
								"A retried force-push cannot tell whether the "+
								"first attempt already moved the ref.",
							name, job.Name, step.Task, d, step.Attempts,
						)
					} else {
						t.Errorf(
							"%s: job %q, task %q runs %q. CI does not rewrite "+
								"remote history; whatever it overwrites is "+
								"unrecoverable and unlogged.",
							name, job.Name, step.Task, d,
						)
					}
				}
			}
		}
	}
}

// Cutting a release is a decision. Every other job in the chain runs on every
// green push -- that is what keeps the branch deployable -- but `release` tags
// the commit, publishes `:VERSION` and `:latest` to a public registry, and
// redeploys the cluster. With `trigger: true` a green push WAS a release: eight
// jobs would go green and the ninth would ship, without anyone choosing to.
//
// The failure mode is quiet in exactly the wrong way. Nothing anywhere required
// that VERSION had been bumped, so the steady state after the first release is
// a ninth job that republishes mutable tags from an unreleased commit and only
// then goes red on the existing git tag.
//
// So: release is manual, and stays manual.
func TestReleaseJobIsManuallyTriggered(t *testing.T) {
	const releaseJob = "release"

	for _, path := range pipelineFiles(t) {
		pipeline := loadPipeline(t, path)
		name := filepath.Base(path)

		for _, job := range pipeline.Jobs {
			if job.Name != releaseJob {
				continue
			}

			var gets int
			for _, step := range flattenPlan(job.Plan) {
				if step.Get == "" {
					continue
				}
				gets++

				if step.Trigger == nil {
					// Concourse defaults trigger to false, so an absent key is
					// correct behaviour -- but it is indistinguishable from an
					// oversight, and this is the one job where the difference
					// matters. Require it stated.
					t.Errorf(
						"%s: job %q gets %q without an explicit `trigger:`. "+
							"The default is false, which is right, but say so: "+
							"an unstated default is one edit away from becoming "+
							"an automatic release.",
						name, job.Name, step.Get,
					)
					continue
				}

				if *step.Trigger {
					t.Errorf(
						"%s: job %q gets %q with `trigger: true`, which makes "+
							"every green push a release. Releases are cut by a "+
							"person.",
						name, job.Name, step.Get,
					)
				}
			}

			if gets == 0 {
				t.Errorf("%s: job %q has no `get` steps; this test would pass vacuously", name, job.Name)
			}
		}
	}
}

// The pipeline writes fly archives into the image; the ATC serves them from
// --cli-artifacts-dir. Neither half knows about the other, and the naming is a
// contract with exactly one enforcement point: whether the file the handler
// opens happens to exist.
//
// It did not. atc/api/cliserver/download.go picks the extension by platform --
// zip for windows, tgz otherwise -- and the pipeline wrote
// fly-windows-amd64.tgz for every platform, so the windows branch called
// zip.OpenReader on a file that was never created. `fly sync` on Windows 500s,
// which is precisely the upgrade path that a 0.2 -> 0.3 minor bump forces every
// existing client through.
//
// Rather than restate the naming here, read the extensions the handler picks
// straight out of its source. A test that hardcodes both sides proves the two
// hardcodings agree with each other, not with the code.
func TestPipelinePackagesFlyArchivesTheATCCanServe(t *testing.T) {
	root := repoRoot(t)

	handler, err := os.ReadFile(filepath.Join(root, "atc", "api", "cliserver", "download.go"))
	if err != nil {
		t.Fatalf("reading the CLI download handler: %v", err)
	}

	extFor := map[string]string{}
	for _, platform := range []string{"windows", "other"} {
		// archiveExtension = "zip"  /  archiveExtension = "tgz"
		re := regexp.MustCompile(`archiveExtension\s*=\s*"([a-z]+)"`)
		all := re.FindAllStringSubmatch(string(handler), -1)
		if len(all) != 2 {
			t.Fatalf("expected 2 archiveExtension assignments in download.go, found %d -- "+
				"the handler changed shape and this test needs revisiting", len(all))
		}
		// The windows branch is first in the if/else.
		if platform == "windows" {
			extFor[platform] = all[0][1]
		} else {
			extFor[platform] = all[1][1]
		}
	}

	if extFor["windows"] == extFor["other"] {
		t.Fatalf("both branches of download.go use %q; this test can no longer "+
			"distinguish them", extFor["windows"])
	}

	pipeline, err := os.ReadFile(filepath.Join(root, "deploy", "concourse-pipeline.yml"))
	if err != nil {
		t.Fatalf("reading the pipeline: %v", err)
	}
	// Comments only, again: the packaging loop carries a comment naming the
	// fly-windows-amd64.tgz it no longer writes, and a plain substring search
	// over the raw file would accept that as the archive existing. `#` opens a
	// comment in both YAML and the embedded shell, so one pass covers both.
	script := stripShellComments(string(pipeline))

	for _, want := range []struct{ platform, arch string }{
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"darwin", "amd64"},
		{"darwin", "arm64"},
		{"windows", "amd64"},
	} {
		key := "other"
		if want.platform == "windows" {
			key = "windows"
		}
		archive := fmt.Sprintf("fly-%s-%s.%s", want.platform, want.arch, extFor[key])

		if !strings.Contains(script, archive) {
			t.Errorf(
				"deploy/concourse-pipeline.yml never mentions %q, but "+
					"atc/api/cliserver/download.go serves %s/%s from that exact "+
					"name. A missing archive is a 500 from `fly sync`, not a "+
					"build failure.",
				archive, want.platform, want.arch,
			)
		}
	}
}

// The chart resolves its image tag as `default .Chart.AppVersion
// .Values.image.tag`, so with no override a GitOps render asks for
// <repository>:<appVersion> -- the bare version, e.g. 0.3.0.
//
// Only the `release` job ever published that tag. Since appVersion is bumped
// when work on a version STARTS, not when it ships, every commit between the
// bump and the release left the chart naming an image that did not exist, and
// an ArgoCD sync in that window produced ImagePullBackOff on a cluster that was
// otherwise healthy.
//
// build-image now publishes the bare tag too, while the version is unreleased.
// This asserts it keeps doing so: the candidate job, not just the release job,
// has to satisfy what the chart asks for.
func TestCandidateBuildPublishesTheTagTheChartResolves(t *testing.T) {
	root := repoRoot(t)

	values, err := os.ReadFile(filepath.Join(root, "deploy", "chart", "values.yaml"))
	if err != nil {
		t.Fatalf("reading chart values: %v", err)
	}

	// An explicit image.tag would pin the deploy and make this moot; the
	// default is empty, which is what triggers the appVersion fallback.
	var vals struct {
		Image struct {
			Tag string `json:"tag"`
		} `json:"image"`
	}
	if err := yaml.Unmarshal(values, &vals); err != nil {
		t.Fatalf("parsing chart values: %v", err)
	}
	if vals.Image.Tag != "" {
		t.Skipf("image.tag is pinned to %q, so the appVersion fallback does not apply", vals.Image.Tag)
	}

	pipeline := loadPipeline(t, filepath.Join(root, "deploy", "concourse-pipeline.yml"))

	var checked bool
	for _, job := range pipeline.Jobs {
		if job.Name != "build-image" {
			continue
		}
		checked = true

		var script string
		for _, step := range flattenPlan(job.Plan) {
			script += stripShellComments(strings.Join(step.Config.Run.Args, "\n"))
		}

		// A push of the bare ${VERSION} tag -- not ${VERSION}-rc, not
		// ${RC_TAG}. The `[^-]` guards against matching the rc forms.
		bareTag := regexp.MustCompile(`docker push [^\s]*jetbridge:\$\{VERSION\}(\s|$)`)
		if !bareTag.MatchString(script) {
			t.Errorf(
				"job %q never pushes jetbridge:${VERSION}. The chart resolves "+
					"its tag from Chart.yaml appVersion, so between bumping the "+
					"version and cutting the release that tag would name an "+
					"image nobody has published, and an ArgoCD sync would "+
					"ImagePullBackOff.",
				job.Name,
			)
		}
	}

	if !checked {
		t.Fatal("no build-image job found; this test would pass vacuously")
	}
}

// A task script is a string in a YAML file. Nothing parses it until the job
// runs, which on this pipeline means after up to eight upstream jobs and a
// deploy -- so a stray quote costs a full chain to discover. `sh -n` parses
// without executing.
func TestPipelineTaskScriptsAreValidShell(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skipf("no sh on PATH: %v", err)
	}

	var checked int

	for _, path := range pipelineFiles(t) {
		pipeline := loadPipeline(t, path)
		name := filepath.Base(path)

		for _, job := range pipeline.Jobs {
			for _, step := range flattenPlan(job.Plan) {
				if step.Task == "" {
					continue
				}
				if !strings.HasSuffix(step.Config.Run.Path, "sh") {
					continue
				}

				// The argument after -c (including combined flags such as -ec)
				// is the script. Later arguments are its $0, $1, etc.
				args := step.Config.Run.Args
				var script string
				for i, arg := range args {
					if !strings.HasPrefix(arg, "-") {
						break
					}
					if strings.Contains(arg, "c") && i+1 < len(args) {
						script = args[i+1]
						break
					}
				}
				if script == "" {
					continue
				}
				if len(script) < 20 {
					t.Errorf("%s: job %q, task %q has a suspiciously short script (%d bytes); "+
						"this check would be vacuous", name, job.Name, step.Task, len(script))
					continue
				}
				checked++

				cmd := exec.Command("sh", "-n")
				cmd.Stdin = strings.NewReader(script)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Errorf(
						"%s: job %q, task %q is not valid shell:\n%s",
						name, job.Name, step.Task, strings.TrimSpace(string(out)),
					)
				}
			}
		}
	}

	if checked == 0 {
		t.Fatal("no shell task scripts found; this test would pass vacuously")
	}
	t.Logf("parsed %d task scripts", checked)
}

// The unit-tests task's script is a file, not a YAML string, so the check
// above never sees it -- and it runs only after build-and-vet, under the
// runner's /bin/sh. Parse it the same way.
func TestUnitTestsScriptIsValidShell(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skipf("no sh on PATH: %v", err)
	}
	out, err := exec.Command("sh", "-n", filepath.Join(repoRoot(t), "hack", "unit-tests.sh")).CombinedOutput()
	if err != nil {
		t.Errorf("hack/unit-tests.sh is not valid shell:\n%s", strings.TrimSpace(string(out)))
	}
}

// A Concourse task runs until it exits or a human aborts it. There is no
// implicit ceiling, and concourse-pipeline.yml's jobs share serial groups --
// self-upgrade shares one with every test job -- so a task that hangs does not
// fail a build: it holds its groups and nothing sharing one ever starts.
//
// Most of the work in that pipeline is `kubectl exec` into a DinD pod, and none
// of those calls is individually bounded. A wedged dockerd, a pod that never
// goes Ready, a registry that accepts a push and stops responding: each of them
// presents as a task that is simply still running, indefinitely.
func TestEveryPipelineTaskHasATimeout(t *testing.T) {
	var checked int

	for _, path := range pipelineFiles(t) {
		pipeline := loadPipeline(t, path)
		name := filepath.Base(path)

		for _, job := range pipeline.Jobs {
			for _, step := range flattenPlan(job.Plan) {
				if step.Task == "" {
					continue
				}
				checked++

				if step.Timeout == "" {
					t.Errorf(
						"%s: job %q, task %q has no `timeout:`. Concourse will "+
							"run it forever, holding its serial groups and "+
							"blocking every job that shares one until someone aborts by hand.",
						name, job.Name, step.Task,
					)
					continue
				}

				d, err := time.ParseDuration(step.Timeout)
				if err != nil {
					t.Errorf("%s: job %q, task %q has an unparseable timeout %q: %v",
						name, job.Name, step.Task, step.Timeout, err)
					continue
				}

				// A ceiling, so nobody satisfies this test with `timeout: 168h`.
				//
				// It has to clear the longest real workload here: the K8s
				// behavioral suite runs 2-3 hours (see CLAUDE.md), and its 4h
				// budget is legitimate headroom rather than a formality. 6h
				// leaves room above that and still catches a number chosen to
				// mean "never".
				const ceiling = 6 * time.Hour
				if d > ceiling {
					t.Errorf(
						"%s: job %q, task %q has timeout %s, above the %s ceiling. "+
							"A timeout that long is not a backstop -- a person "+
							"would notice the wedge first, which is the thing it "+
							"exists to avoid.",
						name, job.Name, step.Task, step.Timeout, ceiling,
					)
				}
			}
		}
	}

	if checked == 0 {
		t.Fatal("no tasks found; this test would pass vacuously")
	}
	t.Logf("checked %d tasks", checked)
}

// The Go tier-2 conformance suite (hangar/output/conformance) reads
// HANGAR_FAKE_GCS_ENDPOINT to find the fake-gcs-server deployment; without it
// the suite silently gets an in-process server, a substrate nobody deployed.
// So unit-tests must name it.
//
// brine-suite must NOT: its local tier runs the adapter inside an
// unprivileged network namespace (scripts/run-private-network) with no route
// to cluster services, so the shared deployment is unreachable from it and
// every Hangar scenario spent 30s failing to create a bucket there (CI build
// 873827, 48 scenarios). The brine Hangar fixture starts the emulator library
// in-process when the variable is absent, inside the namespace. A future
// change that adds the variable back to brine-suite reintroduces that
// failure, which is why this is pinned in both directions.
func TestHangarRunnersNameTheFakeGCSEndpointOnlyWhereItIsReachable(t *testing.T) {
	const variable = "HANGAR_FAKE_GCS_ENDPOINT"

	seen := map[string]bool{"unit-tests": false, "brine-suite": false}

	for _, path := range pipelineFiles(t) {
		if filepath.Base(path) != "concourse-pipeline.yml" {
			continue
		}
		pipeline := loadPipeline(t, path)

		for _, job := range pipeline.Jobs {
			for _, step := range flattenPlan(job.Plan) {
				if step.Task == "" {
					continue
				}
				if _, wanted := seen[step.Task]; !wanted {
					continue
				}
				seen[step.Task] = true
				endpoint, set := step.Config.Params[variable]
				switch step.Task {
				case "unit-tests":
					if !set || strings.TrimSpace(endpoint) == "" {
						t.Errorf("task %q in job %q carries no %s. It runs the Hangar conformance "+
							"suite, so without the variable it starts its own emulator and reports "+
							"against a substrate nobody deployed.", step.Task, job.Name, variable)
					}
				case "brine-suite":
					if set {
						t.Errorf("task %q in job %q names %s=%s. Its local tier runs inside a network "+
							"namespace that cannot reach cluster services; the fixture must start the "+
							"emulator in-process, which it does only when the variable is absent.",
							step.Task, job.Name, variable, endpoint)
					}
				}
			}
		}
	}

	for task, found := range seen {
		if !found {
			t.Errorf("task %q was not found in concourse-pipeline.yml; this check would pass vacuously", task)
		}
	}
}

// TestTheBehavioralTierWaitsForTheGeneratedPodContract holds the k8s-e2e
// chain's shape: build-kind-runner, then hangar-generated-pod-contract, then
// k8s-behavioral-tests. The contract stands up its own K3s cluster in about
// three minutes, so gating the hours-long behavioral suite on it puts the cheap
// signal first and keeps two DinD workloads off one worker. A job cut from the
// middle of the chain (the topgun/k8s/integration tier was) must leave the
// behavioral suite gated on the contract, not straight off the image build.
func TestTheBehavioralTierWaitsForTheGeneratedPodContract(t *testing.T) {
	pipeline := loadPipeline(t, filepath.Join(repoRoot(t), "deploy", "k8s-e2e-pipeline.yml"))

	jobs := map[string]bool{}
	for _, job := range pipeline.Jobs {
		jobs[job.Name] = true
	}

	found := false
	for _, job := range pipeline.Jobs {
		if job.Name != "k8s-behavioral-tests" {
			continue
		}
		found = true
		gets := 0
		for _, step := range flattenPlan(job.Plan) {
			if step.Get == "" {
				continue
			}
			gets++
			if len(step.Passed) != 1 || step.Passed[0] != "hangar-generated-pod-contract" {
				t.Errorf("k8s-behavioral-tests gets %s passed %v, want [hangar-generated-pod-contract]",
					step.Get, step.Passed)
			}
		}
		if gets == 0 {
			t.Error("k8s-behavioral-tests has no get steps; this check would pass vacuously")
		}
	}
	if !found {
		t.Fatal("job k8s-behavioral-tests was not found; this check would pass vacuously")
	}

	for _, job := range pipeline.Jobs {
		for _, step := range flattenPlan(job.Plan) {
			for _, upstream := range step.Passed {
				if !jobs[upstream] {
					t.Errorf("job %q gets %s passed %q, which is not a job of k8s-e2e-pipeline.yml",
						job.Name, step.Get, upstream)
				}
			}
		}
	}
}

// TestPinImageIsASideBranchOfVerifyUpgrade holds the job that moves
// home-infra's Argo CD image pin. Nothing used to move it; it went stale, the
// registry dropped the pinned image, and an Argo sync hung for four days. The
// pin moves only after verify-upgrade proved the image running, and no job
// waits on it, so a failed pin reddens only itself. pin-image is the pin's
// only writer -- release does not pin its bare ${VERSION}, which would hide
// the sha the ordering guard needs. The task authenticates through a
// credential helper: a token in a URL is one trace away from the build log.
// It commits one file, pushes a bounded number of times, and never forces
// another repo's main.
func TestPinImageIsASideBranchOfVerifyUpgrade(t *testing.T) {
	pipeline := loadPipeline(t, filepath.Join(repoRoot(t), "deploy", "concourse-pipeline.yml"))

	const pinJob, pinTask, homeInfra = "pin-image", "pin-home-infra", "tdmtrader/home-infra"
	tokenInURL := regexp.MustCompile(`x-access-token:|\$\{?[A-Za-z_][A-Za-z0-9_]*\}?@github\.com`)
	forcePush := regexp.MustCompile(`git\s+(-C\s+\S+\s+)?push\b[^\n]*(\s--force\b|\s--force-with-lease\b|\s-f\b|\s\+)`)
	gitAdd := regexp.MustCompile(`git\s+(-C\s+\S+\s+)?add\b[^\n]*`)
	gitCommit := regexp.MustCompile(`git\s+(-C\s+\S+\s+)?commit\b[^\n]*`)

	var gets int
	var found, releaseFound bool
	for _, job := range pipeline.Jobs {
		releaseFound = releaseFound || job.Name == "release"
		for _, step := range flattenPlan(job.Plan) {
			for _, upstream := range step.Passed {
				if upstream == pinJob {
					t.Errorf("job %q gets %s passed [pin-image]; the pin is a side branch nothing may wait on",
						job.Name, step.Get)
				}
			}
			if job.Name == pinJob && step.Get != "" {
				gets++
				if len(step.Passed) != 1 || step.Passed[0] != "verify-upgrade" {
					t.Errorf("pin-image gets %s passed %v, want [verify-upgrade]", step.Get, step.Passed)
				}
			}
			if step.Task == "" {
				continue
			}
			script := stripShellComments(strings.Join(step.Config.Run.Args, "\n"))
			if job.Name != pinJob || step.Task != pinTask {
				if strings.Contains(script, homeInfra) {
					t.Errorf("job %q, task %q touches %s; pin-image's %s is the only task that pushes there",
						job.Name, step.Task, homeInfra, pinTask)
				}
				continue
			}
			found = true
			// The ordering guard: a re-run of an older build reuses its cached
			// get, which lacks the newer commit that moved the pin. The guard
			// must compute SHORT_SHA from the get's own objects, fetch before
			// deciding a recognized pin is unknown, resolve again, and fail
			// closed -- never fall through to the edit -- if it still cannot.
			shortSHA := strings.Index(script, "SHORT_SHA=$(git rev-parse --short HEAD)")
			fetch := strings.Index(script, "git -C repo fetch --quiet --tags origin core")
			ancestry := strings.Index(script, "merge-base --is-ancestor")
			switch {
			case shortSHA < 0 || fetch < 0 || ancestry < 0:
				t.Errorf("task %q lacks the guard's SHORT_SHA, fetch or ancestry check (at %d, %d, %d)",
					step.Task, shortSHA, fetch, ancestry)
			case !(shortSHA < fetch && fetch < ancestry):
				t.Errorf("task %q must compute SHORT_SHA before its fetch and fetch before its ancestry check", step.Task)
			default:
				afterFetch := script[fetch:ancestry]
				if !regexp.MustCompile(`rev-parse --verify --quiet "\$\{PIN_REF\}\^\{commit\}"`).MatchString(afterFetch) {
					t.Errorf("task %q does not resolve the pin again after fetching", step.Task)
				}
				if !regexp.MustCompile(`if \[ -z "\$\{PIN_COMMIT\}" \]; then\n[^\n]*\n\s*exit 1\n`).MatchString(afterFetch) {
					t.Errorf("task %q does not fail closed on a recognized pin that still resolves to nothing", step.Task)
				}
				if strings.Contains(afterFetch, "replacing it") {
					t.Errorf("task %q replaces a recognized pin it could not resolve", step.Task)
				}
			}

			// Every attempt re-reads the pin and re-runs the guard before it
			// edits: a rejected push means someone else moved main.
			loop := regexp.MustCompile(`(?s)for attempt in 1 2 3; do\n\s*read_pin\n\s*guard\n.*git -C home-infra push origin HEAD:main.*\ndone\n`)
			if !loop.MatchString(script) {
				t.Errorf("task %q does not push in a three-attempt loop that re-reads the pin and re-runs the guard first", step.Task)
			}
			if strings.Contains(script, "while ") || strings.Contains(script, "until ") {
				t.Errorf("task %q has an unbounded loop; its pushes must be bounded", step.Task)
			}
			if strings.Count(script, "push origin") != 1 {
				t.Errorf("task %q pushes from %d places, want the one inside the bounded loop",
					step.Task, strings.Count(script, "push origin"))
			}

			// One file, and only that file.
			if !strings.Contains(script, "PIN_FILE=apps/concourse.yaml\n") {
				t.Errorf("task %q does not name apps/concourse.yaml as its one file", step.Task)
			}
			for _, re := range []*regexp.Regexp{gitAdd, gitCommit} {
				lines := re.FindAllString(script, -1)
				if len(lines) == 0 {
					t.Errorf("task %q has no %s", step.Task, re)
				}
				for _, line := range lines {
					if !strings.HasSuffix(strings.TrimSpace(line), `-- "${PIN_FILE}"`) || strings.Contains(line, " -a") {
						t.Errorf("task %q runs %q; it must add and commit only -- \"${PIN_FILE}\"", step.Task, line)
					}
				}
			}

			if loc := tokenInURL.FindString(script); loc != "" {
				t.Errorf("task %q puts a credential in a URL (%q); use the credential helper", step.Task, loc)
			}
			if loc := forcePush.FindString(script); loc != "" {
				t.Errorf("task %q force-pushes (%q)", step.Task, loc)
			}
			if strings.Contains(script, "kubectl") {
				t.Errorf("task %q runs kubectl; pinning needs no cluster access", step.Task)
			}
		}
	}

	if gets == 0 {
		t.Fatal("job pin-image has no get steps; this check would pass vacuously")
	}
	if !found {
		t.Errorf("task %q was not found in job %q; this check would pass vacuously", pinTask, pinJob)
	}
	if !releaseFound {
		t.Error("job release was not found; the check that it does not pin would pass vacuously")
	}
}

// TestPinImageScriptAgainstALocalHomeInfra runs pin-image's script as the
// pipeline carries it against a local bare home-infra (the clone URL is
// rewritten with url.insteadOf) and a local jetbridge whose `repo` clone
// predates a newer commit, as a re-run's cached get does. A pre-receive hook
// rejects pushes, optionally moving main first, to drive the retry loop.
func TestPinImageScriptAgainstALocalHomeInfra(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("no git on PATH: %v", err)
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skipf("no sh on PATH: %v", err)
	}

	var script string
	for _, job := range loadPipeline(t, filepath.Join(repoRoot(t), "deploy", "concourse-pipeline.yml")).Jobs {
		for _, step := range flattenPlan(job.Plan) {
			if job.Name != "pin-image" || step.Task != "pin-home-infra" {
				continue
			}
			args := step.Config.Run.Args
			if len(args) == 2 && args[0] == "-exc" {
				script = args[1]
			}
		}
	}
	if script == "" {
		t.Fatal("pin-image's pin-home-infra script (sh -exc) was not found")
	}

	root := t.TempDir()
	// No inherited GIT_* (an author override would mask the script's
	// identity), and a private HOME and global config.
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "HOME=") {
			env = append(env, kv)
		}
	}
	env = append(env,
		"HOME="+filepath.Join(root, "home"),
		"GIT_CONFIG_GLOBAL="+filepath.Join(root, "gitconfig"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GITHUB_TOKEN=not-a-token",
	)

	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=setup", "-c", "user.email=setup@test", "-c", "init.defaultBranch=main"}, args...)...)
		cmd.Dir, cmd.Env = dir, env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pinFile := func(tag string) string {
		return "spec:\n  source:\n    helm:\n      valuesObject:\n        image:\n          tag: " + tag + "\n"
	}

	// jetbridge: A0 <- A is what the build's cached get holds; B lands after.
	jb := filepath.Join(root, "jetbridge")
	git(root, "init", "-q", "-b", "core", jb)
	write(filepath.Join(jb, "VERSION"), "0.4.7\n")
	git(jb, "add", "VERSION")
	git(jb, "commit", "-q", "-m", "A0")
	a0 := git(jb, "rev-parse", "--short=9", "HEAD")
	git(jb, "commit", "-q", "--allow-empty", "-m", "A")
	cached := filepath.Join(root, "cached-repo")
	git(root, "clone", "-q", "--single-branch", "--branch", "core", jb, cached)
	git(jb, "commit", "-q", "--allow-empty", "-m", "B")
	b := git(jb, "rev-parse", "--short=9", "HEAD")
	tag := "0.4.7-rc-" + git(cached, "rev-parse", "--short", "HEAD")

	write(filepath.Join(root, "gitconfig"), "")

	type scenario struct {
		name    string
		pin     string // apps/concourse.yaml's whole body
		reject  int    // pushes the hook rejects
		advance string // body main moves to on the first rejection; "" for none
		wantOK  bool
		check   func(t *testing.T, hi, before, out string, pushes int)
	}
	mainFile := func(hi string) string { return git(hi, "show", "main:apps/concourse.yaml") }
	unchanged := func(t *testing.T, hi, before, out string, _ int) {
		if got := git(hi, "rev-parse", "main"); got != before {
			t.Errorf("main moved from %s to %s:\n%s", before, got, out)
		}
	}
	scenarios := []scenario{
		{name: "moves the tag", pin: pinFile("0.4.7-rc-" + a0), wantOK: true,
			check: func(t *testing.T, hi, before, out string, _ int) {
				if got := mainFile(hi); got != strings.TrimSpace(pinFile(tag)) {
					t.Errorf("apps/concourse.yaml on main is\n%s\nwant tag %s", got, tag)
				}
				if got := git(hi, "log", "-1", "--format=%an <%ae>|%cn <%ce>|%s", "main"); got !=
					"Concourse GitOps <concourse-gitops@tdmtrader.local>|Concourse GitOps <concourse-gitops@tdmtrader.local>|concourse: pin image tag "+tag {
					t.Errorf("pin commit is %q", got)
				}
				if got := git(hi, "diff", "--name-only", before, "main"); got != "apps/concourse.yaml" {
					t.Errorf("pin commit touches %q, want only apps/concourse.yaml", got)
				}
				if got := git(hi, "rev-parse", "main~1"); got != before {
					t.Errorf("pin commit's parent is %s, want %s", got, before)
				}
			}},
		{name: "already pinned is a no-op", pin: pinFile(tag), wantOK: true,
			check: func(t *testing.T, hi, before, out string, pushes int) {
				unchanged(t, hi, before, out, pushes)
				if !strings.Contains(out, "already pinned") || pushes != 0 {
					t.Errorf("want \"already pinned\" and no push, got %d pushes:\n%s", pushes, out)
				}
			}},
		{name: "newer pin absent from the cached get is left", pin: pinFile("0.4.7-rc-" + b), wantOK: true, check: unchanged},
		{name: "recognized pin that exists nowhere fails closed", pin: pinFile("0.4.7-rc-deadbeef1"), wantOK: false, check: unchanged},
		{name: "no pin line fails", pin: "spec:\n  tag: 0.4.6\n", wantOK: false, check: unchanged},
		{name: "two pin lines fail", pin: pinFile("0.4.6") + "          tag: 0.4.5\n", wantOK: false, check: unchanged},
		{name: "rejected once while main moves: retries on top", pin: pinFile("0.4.7-rc-" + a0), reject: 1,
			advance: pinFile("0.4.7-rc-"+a0) + "# someone else's edit\n", wantOK: true,
			check: func(t *testing.T, hi, before, out string, pushes int) {
				if !strings.Contains(mainFile(hi), "          tag: "+tag) || !strings.Contains(mainFile(hi), "someone else's edit") {
					t.Errorf("main lost either the pin or the other edit:\n%s", mainFile(hi))
				}
				if git(hi, "rev-parse", "main~1") != git(hi, "rev-parse", "refs/staged/other") || pushes != 2 {
					t.Errorf("want the pin on top of the other commit after 2 pushes, got %d:\n%s", pushes, out)
				}
			}},
		{name: "rejected once while a newer pin lands: guard leaves it", pin: pinFile("0.4.7-rc-" + a0), reject: 1,
			advance: pinFile("0.4.7-rc-" + b), wantOK: true,
			check: func(t *testing.T, hi, before, out string, pushes int) {
				if got := git(hi, "rev-parse", "main"); got != git(hi, "rev-parse", "refs/staged/other") || pushes != 1 {
					t.Errorf("want main left at the newer pin after 1 push, got %d:\n%s", pushes, out)
				}
			}},
		{name: "always rejected gives up after three", pin: pinFile("0.4.7-rc-" + a0), reject: 99, wantOK: false,
			check: func(t *testing.T, hi, before, out string, pushes int) {
				unchanged(t, hi, before, out, pushes)
				if pushes != 3 {
					t.Errorf("want 3 pushes, got %d:\n%s", pushes, out)
				}
			}},
	}

	for i, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			dir := filepath.Join(root, fmt.Sprintf("case-%d", i))
			seed, hi, work := filepath.Join(dir, "seed"), filepath.Join(dir, "home-infra.git"), filepath.Join(dir, "work")
			git(root, "init", "-q", "-b", "main", seed)
			write(filepath.Join(seed, "apps", "concourse.yaml"), sc.pin)
			git(seed, "add", ".")
			git(seed, "commit", "-q", "-m", "seed")
			git(root, "clone", "-q", "--bare", seed, hi)
			if sc.advance != "" {
				write(filepath.Join(seed, "apps", "concourse.yaml"), sc.advance)
				git(seed, "commit", "-q", "-am", "someone else")
				git(seed, "push", "-q", hi, "HEAD:refs/staged/other")
			}
			counter := filepath.Join(dir, "pushes")
			write(filepath.Join(hi, "hooks", "pre-receive"), fmt.Sprintf(`#!/bin/sh
n=$(cat %[1]q 2>/dev/null || echo 0); n=$((n+1)); echo $n > %[1]q
[ "$n" -le %[2]d ] || exit 0
if [ "$n" = 1 ] && git rev-parse -q --verify refs/staged/other >/dev/null; then
  env -u GIT_QUARANTINE_PATH -u GIT_OBJECT_DIRECTORY -u GIT_ALTERNATE_OBJECT_DIRECTORIES \
    git update-ref refs/heads/main refs/staged/other
fi
echo "rejected by test hook" >&2
exit 1
`, counter, sc.reject))
			write(filepath.Join(root, "gitconfig"), fmt.Sprintf("[url \"file://%s\"]\n\tinsteadOf = https://github.com/tdmtrader/home-infra.git\n", hi))
			git(root, "clone", "-q", cached, filepath.Join(work, "repo"))
			git(filepath.Join(work, "repo"), "remote", "set-url", "origin", jb)
			before := git(hi, "rev-parse", "main")

			cmd := exec.Command("sh", "-exc", script)
			cmd.Dir, cmd.Env = work, env
			raw, err := cmd.CombinedOutput()
			out := string(raw)
			if (err == nil) != sc.wantOK {
				t.Fatalf("script error = %v, want success %v:\n%s", err, sc.wantOK, out)
			}
			if strings.Contains(out, "not-a-token") {
				t.Errorf("the token reached the build log:\n%s", out)
			}
			pushes := 0
			if b, err := os.ReadFile(counter); err == nil {
				fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &pushes)
			}
			sc.check(t, hi, before, out, pushes)
		})
	}
}

type pipelineDoc struct {
	Template bool `json:"template"`
	Jobs     []struct {
		Name string `json:"name"`
		Plan []step `json:"plan"`
	} `json:"jobs"`
}

type step struct {
	RunInputs []struct {
		Name  string `json:"name"`
		Input string `json:"input"`
	} `json:"run_inputs"`
	Get      string   `json:"get"`
	Passed   []string `json:"passed"`
	Put      string   `json:"put"`
	Task     string   `json:"task"`
	Resource string   `json:"resource"`
	Attempts int      `json:"attempts"`
	Timeout  string   `json:"timeout"`

	// Pointer so an absent `trigger:` is distinguishable from `trigger: false`.
	// They mean the same thing to Concourse and different things to a reader.
	Trigger *bool `json:"trigger"`

	// Nesting. These pipelines are nearly flat, but test-pipeline.yml uses
	// in_parallel, and a step hidden inside one is still a step.
	InParallel *inParallel `json:"in_parallel"`
	Do         []step      `json:"do"`
	Try        *step       `json:"try"`

	Config struct {
		Inputs []struct {
			Name     string `json:"name"`
			Optional bool   `json:"optional"`
		} `json:"inputs"`
		Outputs []struct {
			Name string `json:"name"`
		} `json:"outputs"`
		Run struct {
			Path string   `json:"path"`
			Args []string `json:"args"`
		} `json:"run"`
		Params map[string]string `json:"params"`
	} `json:"config"`
}

// in_parallel accepts either a bare list of steps or a mapping with a `steps`
// key; both appear in the wild.
type inParallel struct {
	Steps []step `json:"steps"`
}

func (p *inParallel) UnmarshalJSON(b []byte) error {
	var asList []step
	if err := yaml.Unmarshal(b, &asList); err == nil {
		p.Steps = asList
		return nil
	}

	var asMap struct {
		Steps []step `json:"steps"`
	}
	if err := yaml.Unmarshal(b, &asMap); err != nil {
		return err
	}
	p.Steps = asMap.Steps

	return nil
}

// flattenPlan returns the steps in execution order. Steps inside in_parallel
// run concurrently, so treating them as sequential is a deliberate
// simplification: it can only make this check more permissive about ordering,
// never less, and every real finding here is a missing artifact rather than a
// racy one.
func flattenPlan(plan []step) []step {
	var out []step

	for _, s := range plan {
		switch {
		case s.InParallel != nil:
			out = append(out, flattenPlan(s.InParallel.Steps)...)
		case len(s.Do) > 0:
			out = append(out, flattenPlan(s.Do)...)
		case s.Try != nil:
			out = append(out, flattenPlan([]step{*s.Try})...)
		default:
			out = append(out, s)
		}
	}

	return out
}

// stripShellComments removes whole-line and trailing `#` comments so a matcher
// sees only what the shell would run. It is deliberately simple: a `#` inside a
// quoted string is treated as a comment too. That direction of error only makes
// the matcher blinder, never noisier, which is the right way for it to be
// wrong.
func stripShellComments(script string) string {
	var kept []string

	for _, line := range strings.Split(script, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if i := strings.Index(line, " #"); i >= 0 {
			line = line[:i]
		}
		kept = append(kept, line)
	}

	return strings.Join(kept, "\n")
}

func pipelineFiles(t *testing.T) []string {
	t.Helper()

	root := repoRoot(t)
	matches, err := filepath.Glob(filepath.Join(root, "deploy", "*.yml"))
	if err != nil {
		t.Fatalf("globbing deploy/*.yml: %v", err)
	}

	var pipelines []string
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err != nil {
			t.Fatalf("reading %s: %v", m, err)
		}
		// Chart values and similar live here too; a pipeline is the thing with
		// a jobs: list.
		var doc pipelineDoc
		if err := yaml.Unmarshal(b, &doc); err != nil {
			continue
		}
		if len(doc.Jobs) > 0 {
			pipelines = append(pipelines, m)
		}
	}

	if len(pipelines) == 0 {
		t.Fatal("found no pipeline files under deploy/ -- this test would pass vacuously")
	}

	sort.Strings(pipelines)

	return pipelines
}

func loadPipeline(t *testing.T, path string) pipelineDoc {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}

	var doc pipelineDoc
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}

	return doc
}

func repoRoot(t *testing.T) string {
	t.Helper()

	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}

	for i := 0; i < 10; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	t.Fatal(fmt.Sprint("could not find repo root (no go.mod above ", dir, ")"))

	return ""
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	return keys
}

// TestOneUnitExclusionList holds the unit tier to one definition:
// hack/unit-tests.sh. `make test-unit` and the pipeline's unit-tests job both
// run it, so neither may carry a package list of its own.
//
// There used to be two lists, the Makefile's and the job's, and they drifted
// silently: the pipeline excluded atc/db, atc/gc, atc/scheduler/algorithm,
// atc/worker, cmd and skymarshal/dexserver, none of which the Makefile
// skipped. That is 52k lines of tests which passed on every developer machine
// and ran in CI exactly never.
func TestOneUnitExclusionList(t *testing.T) {
	root := repoRoot(t)
	read := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("reading %s: %v", rel, err)
		}
		return string(b)
	}

	list := regexp.MustCompile(`(?m)^EXCLUDED="([^"]+)"$`).FindStringSubmatch(read("hack/unit-tests.sh"))
	if list == nil {
		t.Fatal(`hack/unit-tests.sh no longer sets EXCLUDED="..."; this test can no longer find the exclusion list`)
	}
	if len(strings.Fields(list[1])) == 0 {
		t.Fatal("hack/unit-tests.sh sets an empty EXCLUDED; the unit tier would walk into topgun and the nested brine module")
	}

	recipe := regexp.MustCompile(`(?m)^test-unit:\n((?:\t.*\n)+)`).FindStringSubmatch(read("Makefile"))
	switch {
	case recipe == nil:
		t.Error("the Makefile has no test-unit target")
	case !strings.Contains(recipe[1], "hack/unit-tests.sh"):
		t.Errorf("the Makefile's test-unit target does not run hack/unit-tests.sh:\n%s", recipe[1])
	case strings.Contains(recipe[1], "--skip-package"):
		t.Errorf("the Makefile's test-unit target carries its own --skip-package list:\n%s", recipe[1])
	}

	var jobScript string
	for _, job := range loadPipeline(t, filepath.Join(root, "deploy", "concourse-pipeline.yml")).Jobs {
		for _, step := range flattenPlan(job.Plan) {
			if step.Task == "unit-tests" && len(step.Config.Run.Args) > 0 {
				jobScript = stripShellComments(step.Config.Run.Args[len(step.Config.Run.Args)-1])
			}
		}
	}
	switch {
	case jobScript == "":
		t.Error("deploy/concourse-pipeline.yml has no unit-tests task script")
	case !strings.Contains(jobScript, "hack/unit-tests.sh --ci"):
		t.Errorf("the pipeline's unit-tests task does not run hack/unit-tests.sh --ci:\n%s", jobScript)
	case strings.Contains(jobScript, "go list") || strings.Contains(jobScript, "grep -v"):
		t.Errorf("the pipeline's unit-tests task selects packages itself again:\n%s", jobScript)
	}
}

// TestThePipelineKeepsTheHangarWorkloadsOnWebsImage holds stores T7: the
// Hangar workloads run web's image, so every job that moves web's image moves
// theirs, verify-upgrade asserts them, and the live tier gets the password the
// Hangar Run tests log in with.
func TestThePipelineKeepsTheHangarWorkloadsOnWebsImage(t *testing.T) {
	workloads := []string{
		// The disk store owner is the one Hangar workload with a Deployment of
		// its own: the output plane's reclaim and orphan sweep run in web.
		"deployment/concourse-hangar-store",
	}
	root := repoRoot(t)
	pipeline := loadPipeline(t, filepath.Join(root, "deploy", "concourse-pipeline.yml"))

	scripts := map[string]string{"self-upgrade": "", "release": "", "verify-upgrade": ""}
	livePassword, liveFound := "", false
	for _, job := range pipeline.Jobs {
		for _, step := range flattenPlan(job.Plan) {
			if _, wanted := scripts[job.Name]; wanted && step.Task != "" {
				scripts[job.Name] += stripShellComments(strings.Join(step.Config.Run.Args, "\n"))
			}
			if step.Task == "k8s-live-integration-tests" {
				livePassword, liveFound = step.Config.Params["CONCOURSE_LIVE_PASSWORD"], true
			}
		}
	}

	for job, script := range scripts {
		if script == "" {
			t.Errorf("job %q has no task script; this check would pass vacuously", job)
			continue
		}
		for _, workload := range workloads {
			if !strings.Contains(script, workload) {
				t.Errorf("job %q never names %s; it would leave that Hangar workload on the old image",
					job, workload)
			}
		}
	}
	for _, job := range []string{"self-upgrade", "release"} {
		if !strings.Contains(scripts[job], `kubectl set image "${workload}"`) {
			t.Errorf("job %q names the Hangar workloads but never sets their image", job)
		}
	}
	if !strings.Contains(scripts["verify-upgrade"], `kubectl rollout status "${name}"`) {
		t.Error("verify-upgrade samples the Hangar workloads' images without waiting for their rollout")
	}

	if !liveFound {
		t.Fatal("task k8s-live-integration-tests was not found; this check would pass vacuously")
	}
	if livePassword != "((live-tests-password))" {
		t.Errorf("k8s-live-integration-tests sets CONCOURSE_LIVE_PASSWORD=%q, want ((live-tests-password))",
			livePassword)
	}
}

// TestTheLiveTierGetsTheWorkloadImages holds the A8 workload checks' inputs
// (hangar_one_daemon): the validate image is pinned by digest, and the fixture
// review worker is read back from web's credential pins rather than written a
// second time.
func TestTheLiveTierGetsTheWorkloadImages(t *testing.T) {
	pipeline := loadPipeline(t, filepath.Join(repoRoot(t), "deploy", "concourse-pipeline.yml"))
	found := false
	for _, job := range pipeline.Jobs {
		for _, step := range flattenPlan(job.Plan) {
			if step.Task != "k8s-live-integration-tests" {
				continue
			}
			found = true
			if image := step.Config.Params["CONCOURSE_LIVE_VALIDATE_IMAGE"]; !regexp.MustCompile(`@sha256:[0-9a-f]{64}$`).MatchString(image) {
				t.Errorf("CONCOURSE_LIVE_VALIDATE_IMAGE=%q is not pinned by digest", image)
			}
			if _, set := step.Config.Params["CONCOURSE_LIVE_REVIEW_WORKER_IMAGE"]; set {
				t.Error("CONCOURSE_LIVE_REVIEW_WORKER_IMAGE is a param; it must come from web's --run-credential-worker-image pin")
			}
			script := stripShellComments(strings.Join(step.Config.Run.Args, "\n"))
			for _, want := range []string{"export CONCOURSE_LIVE_REVIEW_WORKER_IMAGE", "--run-credential-worker-image=", "jb-review-worker-fixture@sha256:"} {
				if !strings.Contains(script, want) {
					t.Errorf("the live tier's script lacks %q", want)
				}
			}
		}
	}
	if !found {
		t.Fatal("task k8s-live-integration-tests was not found; this check would pass vacuously")
	}
}
