# Concourse CI — JetBridge Edition

Kubernetes-native fork of [Concourse CI](https://github.com/concourse/concourse) replacing Garden/containerd with direct K8s pod execution.

**The active line is the `core` branch.** `main` is retired and no longer
updated, though it is still the repository's default branch, so a fresh clone
checks it out: run `git checkout core` (or clone with `-b core`).

**What's different from upstream Concourse:**

- **JetBridge Runtime** — every pipeline step runs as a Kubernetes pod; no Garden, no containerd, no TSA, no BaggageClaim
- **Task Sidecars** — service containers (databases, caches, etc.) that run alongside task steps in a shared pod network
- **`skip_download`** — get steps can resolve version metadata without downloading artifacts
- **Configurable base resource types** — override default resource type images via `--kubernetes-base-resource-type name=image`
- **Health endpoint** — `GET /api/v1/health` with DB + worker checks (used for K8s readiness probes)
- **OpenTelemetry** — distributed tracing over OTLP or to Google Cloud Trace

Core pipeline syntax, `fly`, the web UI, resource types, authentication
(local users and the Dex connectors), credential managers (Kubernetes, Vault,
CredHub, SSM, Secrets Manager, Conjur, `var_sources`) and the REST API retain
the Concourse interface.

---

## Architecture

```
fly CLI → ATC (web) → Kubernetes API → Pods (one per step)
```

| Component | Location |
|-----------|----------|
| JetBridge Runtime | [`atc/worker/jetbridge/`](atc/worker/jetbridge/) |
| Task Sidecars | [`atc/sidecar.go`](atc/sidecar.go) |
| Helm Chart | [`deploy/chart/`](deploy/chart/) |

**Removed from upstream:** Garden runtime, containerd integration, BaggageClaim volume manager, TSA (SSH worker registration), deprecated CLI flags.

---

## Quick Start

### Prerequisites

- Kubernetes cluster (GKE, EKS, AKS, k3s, kind)
- Helm 3
- `kubectl` configured with cluster access

### Build & Deploy

```bash
# Build the Concourse image
./build.sh ghcr.io/your-org/concourse:latest

# Create deployment-values.yaml as in deploy/chart/README.md's quickstart:
# the artifact daemon TLS and resolve Secrets, the signing-key Secret and the
# MCP clients. Then create the session signing key Secret every web pod mounts
kubectl create namespace concourse
concourse generate-key -t rsa -f session_signing_key  # or: openssl genrsa -out session_signing_key 4096
kubectl -n concourse create secret generic jetbridge-session-signing-key \
  --from-file=session_signing_key

# Install with Helm
helm install concourse ./deploy/chart \
  -f deployment-values.yaml \
  --namespace concourse \
  --set image.repository=ghcr.io/your-org/concourse \
  --set image.tag=latest \
  --set web.externalUrl=https://concourse.example.com \
  --set web.localUsers=admin:change-me \
  --set web.mainTeamLocalUser=admin \
  --set secrets.signingKeySecret=jetbridge-session-signing-key

# Log in with fly
fly -t ci login -c https://concourse.example.com

# Set a pipeline (standard Concourse YAML — no changes)
fly -t ci set-pipeline -p my-pipeline -c pipeline.yml
```

See [`deploy/chart/values.yaml`](deploy/chart/values.yaml) for all Helm parameters and [`JETBRIDGE.md`](JETBRIDGE.md) for the full deployment guide.

---

## JetBridge Runtime

JetBridge replaces Concourse's worker architecture with direct Kubernetes pod execution. The web node talks to the K8s API server — every task, get, put, and check step becomes a pod.

See [`JETBRIDGE.md`](JETBRIDGE.md) for the complete runtime reference, configuration flags, deployment guide, troubleshooting, and monitoring.

### Pod-per-step execution

Each build step creates one Kubernetes pod with a deterministic, human-readable name derived from pipeline metadata (`<pipeline>-<job>-b<build>-<type>-<8hex>`).

Key files: [`container.go`](atc/worker/jetbridge/container.go), [`executor.go`](atc/worker/jetbridge/executor.go), [`podname.go`](atc/worker/jetbridge/podname.go)

### Worker registration

The web node registers itself as a synthetic worker (`k8s-<namespace>`) by writing directly to the database — no TSA, no SSH tunnels.

Key file: [`registrar.go`](atc/worker/jetbridge/registrar.go)

### Artifact passing via a per-node daemon

A DaemonSet replaces SPDY streaming for artifact transfer between steps. Each node runs an `artifact-daemon` that stores artifacts on a hostPath and serves them over HTTP; init containers in downstream pods fetch what they need, from the owning node or a mirror. Configured via `--kubernetes-artifact-daemon-host-path`, `-port` and `-service`.

Key files: [`storage_daemonset.go`](atc/worker/jetbridge/storage_daemonset.go), [`daemon_client.go`](atc/worker/jetbridge/daemon_client.go), [`cmd/artifact-daemon/`](cmd/artifact-daemon/)

### Resource caching

Task caches mount at `/concourse/cache` with subPath mounts per cache entry. The backend is node-local directories or an ephemeral emptyDir, selected by `--kubernetes-cache-store` (`hostpath` or `emptydir`) and `--kubernetes-cache-host-path`.

Key file: [`config.go`](atc/worker/jetbridge/config.go)

### Transient error handling

Automatic retry with classification of Kubernetes-specific transient errors (image pull backoff, pod eviction, API server timeouts).

Key file: [`errors.go`](atc/worker/jetbridge/errors.go)

### Garbage collection

A reaper runs every 10 seconds to reconcile pods with the database and delete completed and orphaned pods.

Key file: [`reaper.go`](atc/worker/jetbridge/reaper.go)

### Key source files

| File | Purpose |
|------|---------|
| `container.go` | Pod creation, lifecycle management, sidecar injection |
| `executor.go` | Command execution via K8s exec API (SPDY) |
| `podname.go` | Deterministic pod name generation |
| `registrar.go` | Synthetic worker registration (direct DB) |
| `storage.go`, `storage_daemonset.go` | Artifact storage backend (per-node DaemonSet) |
| `daemon_client.go`, `daemon_tls.go` | HTTP client for the artifact daemon, with mTLS |
| `config.go` | K8s flags, cache/artifact config, image mappings |
| `errors.go` | Transient error classification and retry |
| `reaper.go` | Pod and volume garbage collection |
| `exec_process.go`, `exec_readiness.go` | Process abstraction over K8s exec |
| `volume.go` | Volume interface implementation |
| `watch.go` | Pod status watching |
| `worker.go` | Worker interface implementation |

### Test coverage

| Test file | Scope |
|-----------|-------|
| `*_test.go` (unit) | Ginkgo specs beside the source: pod admission and step pod grants, exec and supervisor recovery, exact executions, the artifact DaemonSet volume, sidecars and their log writers, the reaper and the sweeper |
| `live_*_test.go` (`-tags live`) | Against the deployed cluster: end-to-end builds, sidecars and their log streams, task caches, Hangar flows, credential managers, resilience and the deployed feature manifest |
| `behavioral_*_test.go`, `*_restored_test.go` | Behavioural specs restored from the retired Go behavioural suite |

---

## Task Step Sidecars

Sidecars are service containers (databases, caches, mock servers) that run alongside a task in a shared pod network. They start before the main task container and share `localhost`.

### Configuration fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | yes | Container name (cannot be `main` or `artifact-helper`) |
| `image` | string | yes* | Docker image. Mutually exclusive with `image_artifact`. |
| `image_artifact` | string | yes* | Build artifact name from prior step. Mutually exclusive with `image`. |
| `command` | []string | no | Entrypoint override |
| `args` | []string | no | Arguments to the entrypoint |
| `env` | []EnvVar | no | Environment variables (`name`/`value` pairs) |
| `ports` | []Port | no | Exposed ports (`containerPort`, optional `protocol`: TCP/UDP/SCTP) |
| `resources` | object | no | K8s resource requests/limits (`cpu`, `memory`) |
| `workingDir` | string | no | Working directory inside the container |

Sidecars can also be specified as a file reference (string path to a YAML list in a build artifact).

### Example: Postgres sidecar

```yaml
task: integration-tests
config:
  platform: linux
  image_resource:
    type: registry-image
    source: { repository: my-app }
  run:
    path: ./run-tests.sh
  sidecars:
    - name: postgres
      image: postgres:16
      env:
        - name: POSTGRES_PASSWORD
          value: test
        - name: POSTGRES_DB
          value: myapp_test
      ports:
        - containerPort: 5432
      resources:
        requests:
          cpu: "100m"
          memory: "256Mi"
```

### References

- Sidecar types and parsing: [`atc/sidecar.go`](atc/sidecar.go)
- Pod injection: [`atc/worker/jetbridge/container.go`](atc/worker/jetbridge/container.go) (`buildSidecarContainers()`)
- Live test: [`atc/worker/jetbridge/live_sidecar_test.go`](atc/worker/jetbridge/live_sidecar_test.go)

---

## Deviations from Upstream Concourse

### Removed

- Garden container runtime
- containerd integration
- BaggageClaim volume manager
- TSA (SSH-based worker registration)
- Deprecated CLI flags and stale references
- Upstream surfaces nothing in the fork consumed: the API audit log, the syslog drainer, the OPA policy check, the telemetry ping, Let's Encrypt, CCTray (`cc.xml`) and `fly checklist`, the runtime log-level route, the scheduler's `versions-db` export, prototypes and the `run:` step, the Jaeger/Honeycomb/Stackdriver trace exporters (OTLP stays), the `global_resources` and `build_rerun` feature flags, and the pre-sky `fly login` flow

### Unchanged

- `fly` CLI (all commands work identically)
- Pipeline YAML core syntax
- Resource types (git, time, registry-image, s3, etc.)
- Web UI
- PostgreSQL schema and migrations
- Auth (OIDC, OAuth, local users)
- REST API

### Added

- JetBridge Kubernetes runtime (pod-per-step)
- Task step sidecars (inline, file reference, or `image_artifact`)
- `skip_download` on get steps (resolve version without downloading)
- Configurable base resource types (`--kubernetes-base-resource-type name=image`)
- Direct image references for resource types (`image:` on a `resource_types` entry), and images from any resource type, custom ones included
- Health endpoint (`GET /api/v1/health`) for K8s probes
- OpenTelemetry tracing over OTLP or to Google Cloud Trace
- Deterministic pod naming
- Transient error retry with K8s error classification
- Artifact passing via a per-node DaemonSet over HTTP; node-local task caches

### Known limitations

- **No TTY** — `SetTTY` is a no-op for Kubernetes pods
- **Single namespace per worker** — worker name is deterministic (`k8s-<namespace>`)

---

## Build & Test

### Build

```bash
# Concourse binary
go build -o concourse ./cmd/concourse

# Docker images
docker build -f Dockerfile.build -t concourse:latest .
```

### Test

```bash
# JetBridge unit tests
go test ./atc/worker/jetbridge/...

# JetBridge live tests (requires K8s cluster)
go test ./atc/worker/jetbridge/... -run Live -tags live
```

### Key test files

| Area | Files |
|------|-------|
| JetBridge unit | `atc/worker/jetbridge/*_test.go` |
| JetBridge live | `atc/worker/jetbridge/live_*.go` |
| Sidecar types | `atc/sidecar_test.go` |

---

## Deployment & Operations

See [`JETBRIDGE.md`](JETBRIDGE.md) for the full deployment guide, including:

- Complete configuration reference (all `--kubernetes-*`, `--tracing-*`, `--gc-*` flags)
- New pipeline features (`skip_download`, sidecars, configurable base resource types)
- Health endpoint (`GET /api/v1/health`) response schema
- Production checklist (external DB, auth, secrets, connection pool sizing)
- RBAC requirements
- Troubleshooting (pod startup, image pulls, artifact passing, GC)
- Monitoring: Prometheus metrics, OpenTelemetry tracing, ServiceMonitor
- Useful `kubectl` commands

### RBAC summary

The web pod needs these permissions in its namespace:

```yaml
apiGroups: [""]
resources: ["pods", "pods/exec", "pods/log"]
verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
```

The Helm chart creates these automatically when `rbac.create=true`.

In either step runtime the web also needs `batch/jobs` `list` and `delete` in
its namespace: the reaper collects the step Jobs a `job` deployment left behind,
and a deployment switched back to `exec` has nothing else that removes them.
With `kubernetes.stepRuntime: job` it needs all the verbs above on `batch/jobs`
and `authentication.k8s.io/tokenreviews` `create` cluster-wide: each step is a
suspended Job whose pod runs its command from the pod spec, and the pod fetches
a resource command's request from the web with a projected ServiceAccount token
the web verifies.

---

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for the development process, testing strategy, and code style guidelines.

---

## License

Apache 2.0 — see [LICENSE.md](LICENSE.md).
