# Agent Instructions

## Vocabulary

The repo has four bounded contexts, each with a glossary. Read `CONTEXT-MAP.md`
first, then the `CONTEXT.md` of the context you are touching (`atc/`,
`atc/agent/`, `atc/worker/jetbridge/`, `hangar/`). Use the canonical term for
a thing and never a term its entry lists under _Avoid_. Standing decisions
that explain why the code is shaped the way it is live in `docs/adr/`;
relationship and lifecycle models per context live in `docs/architecture/`.

## Running Tests

Unit and integration tests start their own PostgreSQL: each runner runs `initdb` and `postgres` from PATH in a temp directory on a port it picks itself. They need the PostgreSQL server binaries on PATH (`command -v initdb postgres`), not a server that is already running.

### Quick Reference

| Command | What it runs | Time | Prerequisites |
|---------|-------------|------|---------------|
| `make test-unit` | 118 suites under `ginkgo -r -p` (74 Ginkgo, the rest plain `go test`): root, agent, atc, cmd, fly, go-concourse, hangar, skymarshal, tracing and more; everything but the skipped integration/brine tiers | ~20 min | PostgreSQL binaries on PATH |
| `make test-elm` | Elm frontend (~3100 tests) | ~30 sec | `yarn install` |
| `make test-brine-guards` | Builds and vets the nested `atc/worker/jetbridge/brine` module, then its guard tests (no cluster) | ~20 sec | None |
| `make test-quick` | Unit + Elm + brine guards | ~22 min | PostgreSQL binaries on PATH, yarn |
| `make test-fly-integration` | Fly CLI against mock ATC (611 specs) | ~30 sec | None |
| `make test-k8s-behavioral` | Full K8s behavioral (2 parallel K3s containers, `K8S_PROCS=4` for more) | ~2-3 hrs | Docker, Helm, kubectl |
| `make test-all` | Unit, Elm, fly integration, then K8s behavioral (not the brine guards) | ~2.5+ hrs | All of the above |

The K8s behavioral tier creates its clusters from inside the suite via
`testcontainers-go/modules/k3s`. There is no `kind` binary involved anywhere —
the tree has zero `sigs.k8s.io/kind` imports. It is not viable on macOS
(containerd-in-Docker is unstable under Colima at any memory size), so run it
in CI.

### Running a Single Package

Run the Ginkgo CLI go.mod pins (a ginkgo on PATH may be another version):

```bash
go run github.com/onsi/ginkgo/v2/ginkgo ./atc/db/                       # one package
go run github.com/onsi/ginkgo/v2/ginkgo -r ./atc/api/                   # package + subpackages
go run github.com/onsi/ginkgo/v2/ginkgo --focus="test name" ./atc/db/   # single test by name
```

### Running atc/db Tests

The `atc/db` suite is the largest (~1536 specs). It clones each spec's database from a migrated template (`testdb_template`) in its runner's own postmaster.

### Before offering a branch for merge

```bash
hack/ci-check.sh <ref>          # default jobs: build-and-vet (~4 min) then unit-tests (~15 min)
```

This runs the pipeline's own `build-and-vet` and `unit-tests` tasks — lifted verbatim out of
`deploy/concourse-pipeline.yml` — on the CI cluster via `fly execute`, against a `git archive` of
the ref (never the working tree). It exists because the local tiers are macOS and two classes of
failure only appear in CI: process-environment assumptions (signal dispositions, PATH, uid — a
SIGHUP trap passes here and fails under a CI shell that inherited SIGHUP ignored), and anything
needing the cluster (`live`-tagged suites are skipped on darwin). It runs against the `home`
fly target (concourse.home) by default, opening a port-forward only for a 127.0.0.1 target.
Jobs whose task config interpolates `((var))` need the value exported
(`github-token` → `GITHUB_TOKEN`); it does not reproduce `attempts: 2` or the pipeline `timeout:`.

### Key Notes

- macOS here has no `timeout`, `tac`, `nproc` or `yq` (and `sed -i` is BSD's). Use the Bash tool's timeout or `perl -e 'alarm N; exec @ARGV' cmd …` (single commands only: it signals just what it execs, so wrapping `make` or `go run` orphans children), `tail -r`, `sysctl -n hw.ncpu`, and `perl -pi -e`.
- Unit tests run in parallel (`-p` flag, 9 procs by default). Do not use `--race` — it causes parallel compilation failures (`fork/exec db.test: no such file or directory`).
- The `atc/db/worker_cache_test.go` uses `Eventually` with 10s timeouts and a one-hour fallback refresh interval to prove notifications work. These are timing-sensitive — do not reduce timeouts.
- K8s behavioral tests have a few flaky specs (~3 of ~300) due to GC timing. This is expected.
- `testhelpers/otel` is excluded from `make test-unit` — it requires external Tempo/Loki services.
- The `agent/session`, `agent/review` and `agent/implement` tests run the real pinned Codex (`agent/session/codextest`) against a scripted model server. The first run downloads the pinned release (Codex and its Code Mode host) from github.com into the user cache and verifies it against `agent/session/codex-checksums.txt`; to run offline, put both release tarballs in `$JB_CODEX_CACHE`. Without it they fail, never skip.
- `fly/integration` builds the fly binary and tests it against a mock ATC. The mock's `atcVersion` (`0.1.0`, in `fly/integration/suite_test.go`) is a self-contained fixture — it is deliberately *not* tied to `versions.go`, and does not need updating when the release version moves. The specs that care about version skew set `flyVersion` from it explicitly.
- The three release version strings — the `VERSION` file, `JetBridgeVersion` in `versions.go`, and `appVersion` in `deploy/chart/Chart.yaml` — must agree. `TestVersionDeclarationsAgree` enforces it; nothing syncs them automatically.
- `web/public/elm.js` is a gitignored build intermediate. The tracked, served bundle is `web/public/elm.min.js` (see `web/public/index.html`), and `web/handler.go` embeds the whole `public` directory. After changing any Elm source, run `yarn run build` or the bundle goes stale.
- Helm chart: `deploy/chart/values.schema.json` is closed, so every new value needs an entry there. A rule that relates several values goes in `templates/_validate.tpl`. `deploy/chart/tests/shape_test.go` caps the chart with `maxValues`, `allowedSwitches` and the banned pass-through keys. Read `docs/adr/0008-the-chart-offers-choices-not-flags.md` before adding a value or raising a constant.

## Agent skills

### Issue tracker

Work is tracked in Linear, in the Jetbridge project (issue keys `KOI-`), never GitHub Issues or
`.scratch/`. The anvil hearth is a read-only archive. See `docs/agents/issue-tracker.md`.

### Domain docs

Multi-context: `CONTEXT-MAP.md` at the root indexes four `CONTEXT.md` glossaries; ADRs in
`docs/adr/`. See `docs/agents/domain.md`.
