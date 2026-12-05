# Working in this repository

JetBridge is a Kubernetes-native fork of Concourse CI. This file records things that
are **expensive to rediscover** — traps where the code looks like it does one thing and
does another, and measured numbers that settle an argument.

`CLAUDE.md` covers how to run the test tiers. This file covers what will surprise you.

Every entry below was verified against this branch. If you find one that is no longer
true, delete it — a stale entry here is worse than no entry.

## Tests

**`go test -run TestSuite/Some.Describe` does not focus a Ginkgo `Describe` — it silently
runs the whole suite.** Ginkgo v2's `GinkgoTestingT` is `interface{ Fail() }`, so no Go
subtests exist and the pattern after the slash is discarded. Use
`-ginkgo.focus='Pod Cleanup'`, which is registered onto `flag.CommandLine`.

**Nothing in `make test-unit` runs the two shell scripts injected into task images under
the shell they actually meet.** `supervisorScriptTemplate`
(`atc/worker/jetbridge/supervisor.go`) and `pauseCommand`
(`atc/worker/jetbridge/container.go`) must be POSIX-sh only, but the tests execute them
with the host `/bin/sh` — bash on macOS — and the only real busybox execution is behind
`//go:build live`, which the Makefile never compiles. After editing either, exec it in a
real busybox pod. The failure mode is a task that silently never runs while the suite
stays green.

**`metric.Counter.Delta()` and `metric.Gauge.Max()` are destructive reads** despite
accessor-shaped names — `Delta()` does `cur.Swap(0)`, `Max()` does `max.Swap(-1)`. A spec
asserting the same counter twice sees 0 the second time. The flip side: one call at spec
start is a free reset.

**A test's URL pattern must match what the SUT emits in production.** Contrived artifact
URLs once masked a real peer-fallback 404 — the test used `/artifacts/{key}` where
production emits `/artifacts/steps/{key}`.

## Kubernetes runtime

**Under the exec step runtime every production step runs through `execProcess`;
`Process`/`newProcess` is a test-only fallback.** One place decides whether the web holds
an exec transport (`newExecTransport` in `atc/atccmd/wiring_jetbridge.go`): a web on
`exec` always does, `atc/worker/factory.go` hands it to every worker it builds, and so
the fallback (taken only when a container on the exec step runtime has no executor)
never fires — which makes `Process.Wait`'s delete-pod-on-cancel branch dead code. A web
on `--kubernetes-step-runtime=job` holds no exec transport at all, and does not reach
the fallback either: every step it runs is a batch/v1 Job (`step_job.go`,
`Container.jobRuntime`), a Run's exact executions included (`exact_job_process.go`,
`exact_job_wait.go`; ADR-0018), and `Container.Run` returns before it. What used to exec
under `job` is listed, site by site, with what now stops it, in
`execSitesUnderJobRuntime` (`exact_control_inventory_test.go`): `fly intercept` is
refused, a Run's credential is pulled, and the leftovers of a step the exec runtime
started are left to a web on `exec`. A step in flight across a change of
step runtime is refused, never run beside the other runtime's pod (`runtime_switch.go`).
Read `execProcess` (`exec_process.go`, `exec_readiness.go`) or `step_job.go` when
reasoning about pod lifecycle; `Process` lives apart in `direct_process.go`.

**Images are resolved in-process against the OCI registry — no check pod is created
for a source the native resolve wholly implements.** This diverges from upstream
Concourse. A failed native resolve makes no check build and shows no error in the UI:
diagnose from web logs (`resolve-resource`,
`failed-to-evaluate-source`, `failed-to-resolve-digest`). A resolve the registry refuses
records a failed check end time on the resource config scope, so the check interval gates
the retry; a resolve cut short by the web shutting down records nothing. The source's
`((var))` references are evaluated through the pipeline's credential variables first, as a
check build's would be. A resource whose `((var))` does not evaluate gets an ordinary check
build, which reports why; a resource type whose `((var))` does not evaluate records
nothing, and is evaluated and logged again on every scan.

**Native resolution implements only `repository`, `tag`, `username`, `password` and
`insecure`.** A `registry-image` source that sets any other field to a non-zero value
(`ca_certs`, `registry_mirror`, `aws_*`, `tag_regex`, `semver_constraint`, …), or one of
those five with a value of the wrong type, is not resolved natively: lidar and the check
step run the resource's ordinary check in a container, and an image fetch runs its check
and get plans. `debug` alone is ignored (`ignorableSourceFields`: it only changes the
resource's logging). A resource type whose source is not resolved natively, and one
whose own `type` is not `registry-image` (lidar's `resolvesTypeNatively`, the same
test it applies to a resource), is left by lidar to the check that a resource using it
plans, so a type no resource uses is not checked until `fly check-resource-type`; that
check runs at the default check interval (one pod per interval per such type) unless the
type sets `check_every`. The one predicate is `imageresolver.ResolvesNatively`; a field the native resolve learns to
implement goes in `nativeSourceFields` beside it. This includes fields from the base
resource type defaults.

**A task step's `vars:` block is ignored unless the step uses `file:`.** The inline
`config:` branch never reads `step.plan.Vars` and the validator does not warn. It
surfaces at build time as an unresolved-`((var))` error naming the variable, not the
ignored block.

**The `waiting-for-worker` build event is fully plumbed and has zero producers.** It is
declared in four delegate interfaces, registered in `atc/event/parser.go`, and rendered by
both fly and Elm — but `atc/worker/pool.go` takes no delegate, so nothing can emit it. Do
not build UI or assertions on it.

**Task caches on hostPath are never reclaimed.** Any step with `caches:` auto-selects
hostPath whenever the artifact-daemon host path is set (it is, by chart default), and
nothing deletes those directories: the sweeper walks only `steps/`, the web never sends
the daemon a DELETE, and `atc/gc/task_cache_collector.go` only removes DB rows. Treat
that node disk as monotonic growth.

## Build, chart and deploy

**Task rootfs images are pulled `PullIfNotPresent`, so pushing a rebuilt image to the
same mutable tag is a silent no-op and CI keeps testing the old binary.** Changing a
runner image requires bumping its tag at *every* site in the pipeline plus a
`set-pipeline`. A `resource_config_scope` FK flake was once chased for six weeks against
guards CI had never actually executed.

**A new web flag makes five stops, and a missed one fails a different guard each time.**
The list (flag, validation, `jetbridge.Config` wiring, chart value and schema, docs) and
the guard test for each is the comment at the top of `atc/atccmd/command.go`.

## Local environment

**The K8s tiers are testcontainers-K3s, not KinD** — there are zero `sigs.k8s.io/kind`
imports in the tree. They are also **not viable on macOS**: containerd-in-Docker is
unstable under Colima at any memory size, measured identically at 8 GB and 16 GB. Run
that tier in CI.

**`fly clear-resource-cache` hangs forever on piped stdin** — it is the only confirming
fly command with no `--non-interactive`. Call the API endpoint instead. Before automating
any fly command that prompts, grep it for `SkipInteractive`.

## Repo conventions

**Never constrain a "who consumes this?" grep by file extension.** This repo's dev
scripts are extensionless 755 executables — `atc/scripts/*`, `hack/*`. An
`--include="*.sh"` sweep once reported a package as dead when its only consumer was
`atc/scripts/create-migration`, the documented way to create a migration.

**Derivable facts get one declaration.** The version lives in `VERSION` and is asserted
against `versions.go` and the chart's `appVersion` by `version_consistency_test.go`. The
test fixtures derive the head migration from the binary's embedded set. The standalone
`docs/migration/migrate-preflight.sh` carries a checked copy because it runs without
the binary; `atc/scripts/create-migration` writes `JETBRIDGE_VERSION`, but a hand-numbered or renamed migration needs it updated by hand. Its migration-suite
check must match the embedded head.

**Every guard asserts it matched something.** A structural test that silently matches
zero files passes forever. Where a test scans the tree, it must fail when the scan is
empty, and it must not assert an exact count — that is an enumerated allowlist in
costume.
