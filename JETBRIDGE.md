# JetBridge: Kubernetes-Native Runtime for Concourse

JetBridge replaces Concourse's Garden/containerd worker architecture with
direct Kubernetes pod execution. If you're familiar with standard Concourse,
this document explains what changed, what didn't, and how to operate it.

## Origin and Goal of this project
I've always been interested in devops, and I use concourse and kubernetes extensively at my day job. I've long wished that concourse supported a kubernetes-native backend for processing, as tasks seemed to map cleanly into jobs. As we've entereed this agentic era of coding, I wanted to see how far I could push some new tools I was testing, and rewriting the backend of concourse to be kubernetes native seemed like a good domain- one I knew enough about to make major architectural and product decisions, but not enough about to have a preconceived idea of the best way to solve the problem.

To be clear, all of the modifications to the base concourse are 100% vibe coded. This should be taken as an adventure into agent-first codign (where I focused on specifying the outcomes, not the implementation), and a proof of concept for how a k8s runtime for concourse might work- I was surprised at just how much I was able to do away with in favor of having the web node talk directly to the k8s api server, although it did require some compromises on the purity of the concourse architecture.

## What Changed

### No Workers

Standard Concourse runs a `concourse worker` process on dedicated VMs.
Workers register with the web node via TSA (SSH tunnels), run Garden
containers, and manage local volumes for caching and artifact passing.

JetBridge removes all of that. The web node talks directly to the
Kubernetes API server. Every pipeline step (task, get, put, check) becomes
a Kubernetes pod. There is no `concourse worker` binary, no TSA, no
Garden, no BaggageClaim.

The web node registers itself as a synthetic worker named `k8s-<namespace>`
by writing directly to the Concourse database. It heartbeats every 15
seconds with a 30-second TTL.

### Pod-per-step execution

Each build step creates one pod:

```
fly set-pipeline → web schedules build → web creates pod → pod runs → pod cleaned up
```

Pods use human-readable names derived from pipeline metadata:
`<pipeline>-<job>-b<build>-<type>-<8hex>`, truncated to 63 characters.
Check pods use `chk-<resource>-<8hex>`.
Resource type operations use `rt-<step-name>-<type>-<8hex>`.

Pods are labelled with `concourse.ci/pipeline`, `concourse.ci/job`,
`concourse.ci/build`, `concourse.ci/step`, and `concourse.ci/handle` for
easy filtering with `kubectl`.

### Artifact passing via a per-node daemon

Standard Concourse streams artifacts between workers over SPDY connections
managed by the ATC. JetBridge replaces this with a DaemonSet:

1. Step A runs, produces output in an emptyDir volume.
2. The `artifact-daemon` pod on that node takes the output and stores it under
   its hostPath, then mirrors it to peer nodes.
3. Step B's init container asks the daemon where the artifact lives and fetches
   it over HTTP, from the owning node or a mirror.
4. Step B runs with the data available.

There is no shared volume and no `ReadWriteMany` requirement — nodes exchange
artifacts over the network, so the storage under each daemon is node-local.

Configured with `--kubernetes-artifact-daemon-host-path`, `-port` and
`-service`; the daemon's own storage, TTL, mirroring and mTLS live under
`artifactDaemon.*` in the chart.

### Resource caching

Standard Concourse caches resource versions on worker-local volumes managed
by BaggageClaim. JetBridge mounts task caches at `/concourse/cache` with
subPath mounts per cache entry.

The backend is chosen by `--kubernetes-cache-store`: `hostpath` keeps caches in
node-local directories that survive pod restarts on that node, `emptydir` makes
them ephemeral and per-pod. When the flag is empty the backend is auto-detected
— `hostpath` if `--kubernetes-cache-host-path` is set, otherwise `emptydir`.

### Exec mode for stdin/stdout

Pods run a pause command (`sleep 86400`) and the web node execs the real
command via the Kubernetes exec API (SPDY). This gives full stdin/stdout/
stderr separation, which standard Concourse gets from Garden's process API.

This is what makes `fly intercept` work — the pause pod stays running after
the command exits, and `fly intercept` execs a new shell into it.

That is the `exec` step runtime, the default. Under
`--kubernetes-step-runtime=job` every step's command is in its pod's spec, a
Run-owned exact execution's included, and the web execs into no pod: it holds
no exec transport and takes no intercept, so `fly intercept` is refused
before a session starts (see
[fly intercept not working](#fly-intercept-not-working)).

#### When the pause pod dies before the step starts

A pause pod can be taken away between being created and being exec'd into: the
reaper collects the previous check's pod, a node drain stops it (both leave it
`Succeeded`, because the pause command traps `SIGTERM` and exits 0), or an
eviction, a preemption or an OOM kills it (`Failed`, usually with a
`Status.Reason` such as `Evicted`, or a `DisruptionTarget` condition). Agent
steps hold a pod for minutes to hours, which is exactly when those happen.

The phase does not distinguish them and is not used to decide. If the step's
command has not started — the pod went terminal before it ever reached
`Running`, or the SPDY dial never connected — the pod is replaced once,
whatever the phase, and the step carries on. It is replaced only once: a pod
that dies twice is reported rather than replaced again. And it is never
replaced once the exec transport has carried a byte, because a second exec
would run the command's side effects a second time. A `Failed` pod's
diagnostics are written to the build log before the replacement destroys them,
and the phase and reason are logged as `replacing-dead-pause-pod`.

A pod whose own init container failed is not replaced: its inputs could not be
staged, so a replacement would fail the same way while hiding why.

### Garbage collection

A reaper component runs every 10 seconds and:

1. Lists pods with the `concourse.ci/worker` label.
2. Reports active containers to the DB (marks missing ones for GC).
3. Deletes pods the DB has marked for destruction.
4. Deletes artifacts for destroyed containers by sending HTTP DELETE to the
   daemon pod that holds them.

The interval is not configurable: the reaper registers no `Interval`, so it
takes `defaultComponentInterval` in `atc/atccmd/command.go`. Artifact cleanup
is best-effort — failures are logged and do not block the rest of the sweep.

## What Didn't Change

- **fly CLI**: Works identically. `fly set-pipeline`, `fly builds`,
  `fly intercept`, `fly execute` all work. The one exception is `fly intercept`
  under `--kubernetes-step-runtime=job`, which the web refuses.
- **Pipeline YAML**: Core syntax unchanged. New optional fields added (see below).
- **Resource types**: Base resource types (git, time, registry-image, s3,
  etc.) are mapped to their standard Docker images.
- **Web UI**: Identical.
- **PostgreSQL schema**: Same database, same migrations.
- **Auth**: Same OIDC/OAuth/local user configuration.
- **API**: Same REST API (plus new health endpoint, see below).

## New Pipeline Features

### skip_download on get steps

Resolves a resource version without downloading artifacts. The version metadata
is registered in the artifact repository for downstream steps, but no data is
fetched. Useful for triggering on new versions without checking out code.

```yaml
- get: my-repo
  skip_download: true
```

**Validation**: `skip_download` is only valid for resources of type `registry-image`
or custom resource types that have an `image:` field.

Source: `atc/steps.go` (GetStep.SkipDownload), `atc/step_validator.go`

### Task step sidecars

Service containers (databases, caches, mock servers) that run alongside a task
in a shared pod network. They start before the main task container and share
`localhost`.

**Inline config:**

```yaml
- task: integration-tests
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
        ports:
          - containerPort: 5432
        resources:
          requests:
            cpu: "100m"
            memory: "256Mi"
```

**File reference** (path to a YAML list in a build artifact):

```yaml
- task: my-task
  config:
    sidecars:
      - "my-artifact/sidecars.yml"
```

**Image artifact reference** (use an image built in a prior step):

```yaml
- task: build-image
  config:
    outputs:
      - name: image
- task: use-built-image
  config:
    sidecars:
      - name: app
        image_artifact: image
```

#### Sidecar configuration fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | yes | Container name. Cannot be `main` or `artifact-helper`. |
| `image` | string | yes* | Docker image reference. |
| `image_artifact` | string | yes* | Build artifact name from prior step. Mutually exclusive with `image`. |
| `command` | []string | no | Entrypoint override. |
| `args` | []string | no | Arguments to the entrypoint. |
| `env` | []EnvVar | no | Environment variables (`name`/`value` pairs). |
| `ports` | []Port | no | Exposed ports (`containerPort`, optional `protocol`: TCP/UDP/SCTP). |
| `resources` | object | no | K8s resource requests/limits (`cpu`, `memory`). |
| `workingDir` | string | no | Working directory inside the container. |

Source: `atc/sidecar.go`, `atc/worker/jetbridge/container.go`

### Configurable base resource types

Override or extend the default base resource type image mappings:

```
--kubernetes-base-resource-type git=my-registry/git-resource:v2
--kubernetes-base-resource-type my-custom-type=my-registry/custom:latest
```

Format: `name=image`. Can be specified multiple times. Merges with built-in defaults.

Default mappings:

| Type | Image |
|------|-------|
| `time` | `concourse/time-resource` |
| `git` | `concourse/git-resource` |
| `registry-image` | `concourse/registry-image-resource` |
| `s3` | `concourse/s3-resource` |
| `docker-image` | `concourse/docker-image-resource` |
| `pool` | `concourse/pool-resource` |
| `semver` | `concourse/semver-resource` |
| `mock` | `concourse/mock-resource` |

Source: `atc/imageresolver/images.go` (DefaultResourceTypeImages, MergeResourceTypeImages)

### Direct image references for resource types

Resource types can specify a direct container image reference via `image_ref`,
bypassing check/get plans entirely. Supports `repo:tag` or `repo@sha256:digest`.

This is used internally when resolving resource type images — the K8s runtime
resolves images to direct references rather than going through the
check-resource-type → get-resource-type chain that Garden used.

Source: `atc/plan.go` (TypeImage.ImageRef)

## Health Endpoint

`GET /api/v1/health` — Returns 200 when healthy, 503 when unhealthy.

Response schema:

```json
{
  "healthy": true,
  "db": "ok",
  "workers": "ok",
  "db_error": null
}
```

| Field | Values | Description |
|-------|--------|-------------|
| `healthy` | `true`/`false` | Overall health status. |
| `db` | `ok`, `unhealthy`, `not-configured` | PostgreSQL connectivity. |
| `workers` | `ok`, `none`, `error`, `not-configured` | Worker availability. |
| `db_error` | string or null | Error details when DB is unhealthy. |

Used by Helm chart for Kubernetes readiness probes (`web.readinessProbe`).
Startup and liveness probes use `/api/v1/info`.

Source: `atc/api/infoserver/health.go`

## Known Limitations

- **TTY**: Not supported for Kubernetes pods in this implementation.
  `SetTTY` is a no-op.
- **Single namespace**: One worker per namespace. The worker name is
  deterministic (`k8s-<namespace>`).

## Configuration Reference

### Kubernetes Runtime Flags

JetBridge is enabled by setting `--kubernetes-namespace`. All other
Kubernetes flags are optional.

| Flag | Default | Description |
|------|---------|-------------|
| `--kubernetes-namespace` | (required) | Namespace for task pods. Enables K8s backend. |
| `--kubernetes-kubeconfig` | in-cluster | Path to kubeconfig. Empty uses the pod's service account. |
| `--kubernetes-pod-startup-timeout` | `5m` | Max time for a pod to reach Running before failing the task. |
| `--kubernetes-pod-scheduling-timeout` | `15m` | Max time for a pod to be scheduled onto a node before failing the task. |
| `--kubernetes-cache-store` | auto | Task cache backend: `hostpath` or `emptydir`. Empty auto-detects. |
| `--kubernetes-cache-host-path` | (none) | Node directory for `hostpath` task caches. |
| `--kubernetes-artifact-daemon-host-path` | (none) | Node directory the artifact daemon stores artifacts in. Required for artifact passing. |
| `--kubernetes-artifact-daemon-port` | `7780` | Port the artifact daemon serves on. |
| `--kubernetes-artifact-daemon-service` | `artifact-daemon` | Service used to reach daemon pods. |
| `--kubernetes-artifact-daemon-tls-cert` / `-key` / `-ca-cert` | (none) | Client mTLS material for the daemon data plane. |
| `--kubernetes-artifact-helper-image` | `alpine:3.24.4@sha256:93b41ef40b1677fce8fcc64ff4af09daddfacf5040afde618bc46c1e2d1cc7d4` | Image for the artifact init containers. Must have `tar`. |
| `--kubernetes-image-pull-secret` | (none) | K8s Secret for imagePullSecrets on task pods. Repeatable. |
| `--kubernetes-service-account` | namespace default | ServiceAccount for task pods. |
| `--kubernetes-image-registry-secret` | (none) | K8s Secret (type `kubernetes.io/dockerconfigjson`) for registry auth. Auto-added to every pod. |
| `--kubernetes-base-resource-type` | (none) | Override base resource type images. Format: `name=image`. Repeatable. Merges with defaults. |

Source: `atc/atccmd/run_flags.go` (RunCommand.Kubernetes struct)

### Garbage Collection Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--gc-one-off-grace-period` | `5m` | Grace period before GC of one-off build containers. |
| `--gc-missing-grace-period` | `5m` | Grace period for containers that went missing from the worker. |
| `--gc-hijack-grace-period` | `5m` | Grace period before GC of hijacked containers. |
| `--gc-failed-grace-period` | `120h` | Grace period before GC of failed containers. |

Source: `atc/atccmd/run_flags.go` (RunCommand.GC struct)

### OpenTelemetry Tracing Flags

Traces are exported over OTLP or to Google Cloud Trace (Stackdriver). Tracing is on when `--tracing-otlp-address` or `--tracing-stackdriver-projectid` is set; with both, OTLP wins.

**Common flags:**

| Flag | Default | Description |
|------|---------|-------------|
| `--tracing-service-name` | `concourse-web` | Service name in traces. |
| `--tracing-attribute` | (none) | Key:value attributes on all traces. Repeatable. |

**OTLP:**

| Flag | Default | Description |
|------|---------|-------------|
| `--tracing-otlp-address` | (none) | OTLP gRPC endpoint (e.g. `tempo.monitoring.svc:4317`). |
| `--tracing-otlp-header` | (none) | Headers on OTLP requests. Repeatable. |
| `--tracing-otlp-use-tls` | `false` | Use TLS for OTLP connection. |

**Stackdriver:**

| Flag | Default | Description |
|------|---------|-------------|
| `--tracing-stackdriver-projectid` | (none) | GCP project ID for Cloud Trace. |

**Sampling:**

| Flag | Default | Description |
|------|---------|-------------|
| `--tracing-sampling-strategy` | `always` | Strategy: `always`, `never`, `probability`. |
| `--tracing-sampling-rate` | `1.0` | Sampling rate for `probability` strategy (0.0 to 1.0). |

Source: `tracing/tracer.go`, `tracing/otlp.go`, `tracing/stackdriver.go`, `tracing/sampling.go`

## Deployment

### Prerequisites

- Kubernetes cluster (GKE, EKS, AKS, k3s, kind)
- `kubectl` configured with cluster access
- Helm 3
- A container image built from `Dockerfile.build`

### Build the image

```bash
./build.sh ghcr.io/your-org/concourse:latest
```

This runs a multi-stage Docker build: Node (frontend assets) → Go (binary
with embedded assets) → runtime (minimal Ubuntu with ca-certificates).

Options: `PLATFORM=linux/arm64` for ARM builds, `CONCOURSE_VERSION=x.y.z` for
version injection, `--push` flag to push to registry.

### Install with Helm

Create `deployment-values.yaml` as in the chart README's quickstart
(`deploy/chart/README.md`): the artifact daemon TLS and resolve Secrets, the
signing-key Secret and the MCP clients. Create the Secret holding the session
signing key, which every web pod mounts, then install:

```bash
kubectl create namespace concourse
concourse generate-key -t rsa -f session_signing_key  # or: openssl genrsa -out session_signing_key 4096
kubectl -n concourse create secret generic jetbridge-session-signing-key \
  --from-file=session_signing_key

helm install concourse ./deploy/chart \
  -f deployment-values.yaml \
  --namespace concourse \
  --set image.repository=ghcr.io/your-org/concourse \
  --set image.tag=latest \
  --set web.externalUrl=https://concourse.example.com \
  --set web.localUsers=admin:change-me \
  --set web.mainTeamLocalUser=admin \
  --set secrets.signingKeySecret=jetbridge-session-signing-key
```

See `deploy/chart/values.yaml` for all configurable parameters and
`deploy/chart/README.md` for the complete Helm values reference.

### Production checklist

- **Database**: Use an external managed database (Cloud SQL, RDS).
  Set `postgresql.enabled=false` and provide `postgresql.host`/`postgresql.port`.
- **Auth**: Keep `web.localUsers` to a strong admin credential and add
  GitHub, GitLab, LDAP, SAML, OIDC, OAuth and the other Dex connectors through
  `web.env` (`CONCOURSE_OIDC_*`, `CONCOURSE_MAIN_TEAM_OIDC_GROUP` and the like).
- **Secrets**: The signing-key Secret in `secrets.signingKeySecret` and the
  encryption-key Secret in `secrets.encryptionKeySecret` are required.
  Generate each key once, outside the chart; every web replica mounts the
  same signing key, so sessions work across replicas and restarts, and reads
  the same encryption key. Rotate the encryption key with
  `concourse migrate --encryption-key NEW --old-encryption-key OLD`; back the
  Secret up with the database.
- **Multi-node**: No shared storage is required — the artifact daemon runs on
  every node and moves artifacts over the network. Size
  `artifactDaemon.hostPath` for the node's disk and set
  `artifactDaemon.ttl` for how long artifacts are retained.
- **Ingress**: Enable `ingress.enabled=true` with TLS.
- **Image registry**: Set `kubernetes.imageRegistrySecret` if resource type
  images come from a private registry.
- **Connection pool sizing**: For N web replicas, ensure PostgreSQL
  `max_connections >= N * (apiMaxConns + backendMaxConns + 7)`.
  Default: `N * (10 + 50 + 7) = 67 per replica`.

### RBAC

On the `exec` step runtime, the default, the web pod needs these permissions
in its namespace:

```yaml
apiGroups: [""]
resources: ["pods", "pods/exec", "pods/log"]
verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
```

On the `job` step runtime it needs neither `pods/exec` nor `create` on
`pods`: it creates step Jobs, not pods, and execs into nothing.

The Helm chart creates these automatically when `rbac.create=true`.

In either step runtime the web also needs `batch/jobs` `list` and `delete` in
its namespace: the reaper collects the step Jobs a `job` deployment left behind,
and a deployment switched back to `exec` has nothing else that removes them.
With `kubernetes.stepRuntime: job` it needs all the verbs above on `batch/jobs`
and `authentication.k8s.io/tokenreviews` `create` cluster-wide: each step is a
suspended Job whose pod runs its command from the pod spec, and the pod fetches
a resource command's request from the web with a projected ServiceAccount token
the web verifies. That is every step, a Run's exact executions included
([ADR-0020](docs/adr/0020-under-the-job-step-runtime-an-exact-execution-is-a-step-job.md)).
A step in flight when the value changes belongs to the step runtime that
started it and is refused by the other, so drain builds before switching.

## Troubleshooting

### Pod not starting

**Symptoms**: Build hangs, then fails with "timed out waiting for pod to start".

**Check**:
```bash
kubectl -n concourse get pods -l concourse.ci/worker
kubectl -n concourse describe pod <pod-name>
```

**Common causes**:
- Image pull failure (wrong image name, missing pull secret)
- Insufficient resources (no node can schedule the pod)
- PVC not bound (storage class misconfigured)

JetBridge writes pod failure diagnostics to the build log, including the
pod phase, conditions, and container waiting reasons. Look for the
`--- Pod Failure Diagnostics ---` block in build output.

### Image pull errors

**Symptoms**: Build fails with "pod failed: ImagePullBackOff".

**Check**: The pod events will show the image that failed:
```bash
kubectl -n concourse describe pod <pod-name> | grep -A5 Events
```

For base resource types, verify the image mapping matches your environment.
Override with `--kubernetes-base-resource-type name=correct-image` if needed.
For private registries, verify `kubernetes.imagePullSecrets` or
`kubernetes.imageRegistrySecret` is set correctly.

### Artifact passing failures

**Symptoms**: Downstream step runs with empty inputs, or build fails with
"uploading artifacts".

**Check**:
```bash
# Is a daemon running on every node, and healthy?
kubectl -n concourse get pods -l app.kubernetes.io/component=artifact-daemon -o wide

# The daemon on the node that owns the artifact
kubectl -n concourse logs <artifact-daemon-pod>

# The init container that was supposed to fetch it
kubectl -n concourse logs <pod-name> -c artifact-init
```

**Common causes**:
- The node's `artifactDaemon.hostPath` disk is full
- No daemon pod on the node the artifact was written to, so nothing serves it
- `artifactDaemon.ttl` elapsed before the downstream step ran
- The daemon is unreachable from the task pod (Service name, port, or
  NetworkPolicy), so the init container cannot fetch

### Build output missing

**Symptoms**: Build shows no output or partial output.

The log stream is non-fatal — if the connection drops, the build still
completes based on the pod exit code. Check for `warning: log stream
interrupted` in the build output. This usually means the Kubernetes API
server dropped the log follow connection.

### fly intercept not working

**Symptoms**: `fly intercept` fails with "container not found".

`fly intercept` works by exec-ing into the pause pod. If the reaper has
already cleaned up the pod, intercept will fail. Increase the GC grace
period (`--gc-hijack-grace-period`) or intercept while the build is still running.

**Symptoms**: `fly intercept` fails with `409 Conflict: intercept refused for
container "<handle>": this web runs steps under the job step runtime ...`.

The web runs with `--kubernetes-step-runtime=job` (chart:
`kubernetes.stepRuntime: job`). Under it the web takes no intercept, into any
pod: a step Job's, a pause pod left from before a switch to `job`, or a Run's.
The refusal is an HTTP 409 answered before a session starts, and it holds
whichever container was chosen. Debug the step with `kubectl exec` under your
own Kubernetes permissions instead, while its pod is still there; the refusal
prints both commands with the namespace and the handle filled in:

```bash
kubectl -n <step namespace> get pods -l concourse.ci/handle=<handle>
kubectl -n <step namespace> exec -it <pod> -c main -- sh
```

A step Job's pod ends when its command does, so there is a running container to
exec into only while the step runs. A `fly` older than this release prints only
`409 Conflict websocket: bad handshake`. `--intercept-idle-timeout` and the
intercept grace period apply to the `exec` step runtime only.

### Pods not being cleaned up

**Symptoms**: Old pods accumulate in the namespace.

The reaper runs every 10 seconds, the default component interval; there is no
flag for it. Check that the web pod is healthy and can reach the Kubernetes
API server. Verify RBAC permissions include `delete` on pods.

```bash
kubectl -n concourse get pods -l concourse.ci/worker --sort-by=.metadata.creationTimestamp
```

## Monitoring

### Prometheus metrics

JetBridge emits two K8s-specific metrics in addition to standard Concourse
metrics:

| Metric | Type | Description |
|--------|------|-------------|
| `concourse_k8s_pod_startup_duration_milliseconds` | Histogram | Time from pod creation to Running phase (milliseconds). Observes the longest startup seen in each 10s interval. |
| `concourse_k8s_image_pull_failures_total` | Counter | Number of ImagePullBackOff / ErrImagePull failures. |

Every family the web publishes is declared in `atc/metric/prometheus.go` and
pinned by `atc/metric/testdata/metric_families.txt`.

Enable Prometheus scraping via Helm `serviceMonitor.enabled=true` (requires
prometheus-operator CRDs).

### OpenTelemetry

Configure tracing export via the flags documented above. Example
for Grafana Tempo + OTLP:

```yaml
# Helm values
tracing:
  otlpAddress: "tempo.monitoring.svc:4317"
  serviceName: "concourse-web"
```

### Key things to watch

- **Pod startup latency**: If `pod_startup_duration_ms` climbs, check node
  capacity or image pull times.
- **Image pull failures**: Sustained failures indicate a registry issue or
  misconfigured pull secrets.
- **Artifact daemon disk**: Monitor `artifactDaemon.hostPath` usage per node.
  A full node disk fails artifact writes for every step scheduled there.
- **Pod count**: Track pods in the namespace. A growing count of
  non-Running pods indicates the reaper isn't keeping up or pods are stuck.
- **Health endpoint**: Poll `GET /api/v1/health` — returns 503 when DB or
  workers are unhealthy.

### Useful kubectl commands

```bash
# All Concourse pods, sorted by age
kubectl -n concourse get pods -l concourse.ci/worker --sort-by=.metadata.creationTimestamp

# Pods for a specific pipeline
kubectl -n concourse get pods -l concourse.ci/pipeline=my-pipeline

# Pods for a specific job
kubectl -n concourse get pods -l concourse.ci/job=my-job

# Failed pods
kubectl -n concourse get pods -l concourse.ci/worker --field-selector=status.phase=Failed

# PVC usage (requires metrics-server or df in a pod)
kubectl -n concourse exec deploy/concourse-jetbridge-web -- df -h /concourse/cache
```

## Key Source Files

| File | Purpose |
|------|---------|
| `atc/worker/jetbridge/config.go` | K8s flags, cache and artifact-daemon config, base resource type image mappings |
| `atc/worker/jetbridge/container.go` | Pod creation, lifecycle management, sidecar injection |
| `atc/worker/jetbridge/executor.go` | Command execution via K8s exec API |
| `atc/worker/jetbridge/podname.go` | Deterministic pod name generation |
| `atc/worker/jetbridge/registrar.go` | Synthetic worker registration (direct DB write) |
| `atc/worker/jetbridge/storage_daemonset.go` | Artifact storage backed by the per-node DaemonSet |
| `atc/worker/jetbridge/daemon_client.go` | HTTP client for the artifact daemon |
| `atc/worker/jetbridge/errors.go` | Transient error classification and retry |
| `atc/worker/jetbridge/reaper.go` | Pod and volume garbage collection |
| `atc/worker/jetbridge/exec_process.go`, `atc/worker/jetbridge/exec_readiness.go` | Process abstraction over K8s exec |
| `atc/worker/jetbridge/volume.go` | Volume interface implementation |
| `atc/worker/jetbridge/watch.go` | Pod status watching |
| `atc/worker/jetbridge/worker.go` | Worker interface implementation |
| `atc/sidecar.go` | Sidecar type definitions, parsing, validation |
| `atc/api/infoserver/health.go` | Health endpoint implementation |
| `atc/atccmd/run_flags.go` | All CLI flags (the RunCommand struct) |
| `tracing/` | OTel tracing configuration |
