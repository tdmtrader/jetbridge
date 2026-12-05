# Chart 0.2.0: standard runtime and MCP

The artifact daemon, daemon mTLS, signed artifact resolution, and authenticated
MCP are standard capabilities. Their deployment configuration is explicit; empty
prerequisites cause rendering to fail instead of disabling a capability.

Hangar has two namespaces, cache and output, and one tree path: every Run
input is an input publication in the output namespace, read back by a managed
read. The separate input plane and its values are gone (see the values
migration below), and the resource-cache object-store tier is no longer
configurable from the chart. Hangar's output plane has no activation step any
more: the activation walk Job, the inventory
and reclaimer Deployments and the activation database role are gone, the web
runs reclaim and the orphan sweep itself, and whether the plane is in service
is `hangarOutput.webEnabled` alone (see the values migration below). This upgrade
does not require GCS unless the installation separately enables the output
plane.
It does not change credential providers or optional infrastructure.

## Values migration

| Previous setting | Change |
| --- | --- |
| `artifactDaemon.resolveCapability.ttl` and `--kubernetes-artifact-daemon-resolve-capability-ttl` | Remove the value. Expiry is derived from effective pod scheduling and startup timeouts, the 31m fetch retry budget and one 5m margin (56m at defaults; 101m with 60m scheduling and 5m startup). The chart stops rendering the flag, and web no longer parses it: a web given it exits on the unknown flag, so a Deployment still carrying it (one rendered by a chart before 0.2.0, or patched with `kubectl set image`) must lose it before the image moves. Keep the existing resolve key. The nonce and token format are unchanged, so pending pods and mixed web/daemon versions need no token cutover. |
| `POST /resolve` | Removed; use `POST /resolve-batch` with `{"items":[{"key":"...","dest":"...","capability":"..."}]}` and read `results[0]`. Product fetch init containers already use the batch route. |
| `artifactDaemon.enabled` | Remove it, including `true`. The daemon always renders. |
| `artifactDaemon.tls.enabled` | Remove it. mTLS always renders. |
| `artifactDaemon.durable` | Remove it. The closed schema rejects it as an unknown key. The daemon renders no `--durable-*` flag or credential mount, and the `ArtifactDaemonDurableStoreErrors` alert is gone. If you used the tier: its reclaim walk stops with it, so expire the objects already in the bucket with a lifecycle rule on the prefix (or delete the bucket), and an S3 credentials Secret the chart referenced is now unused. The chart offers no way to keep the tier. |
| Standalone daemon `--durable-*`, `--cache-bucket`, web `--kubernetes-artifact-daemon-cache-bucket` / `--kubernetes-artifact-daemon-warm-timeout`, and `hangar-store --cache-namespace` | Removed. Resource caches remain node-local and may be fetched from peers; a miss reruns the get. Remove these arguments before upgrading. Objects left in an old cache store are no longer read or reclaimed; retire that store separately. |
| `hangarOutput.cacheBucket` | Removed. Delete this value; Hangar is the only long-term storage plane. |
| `artifactDaemon.preemption` | Remove it. The closed schema rejects it as an unknown key. The GCP spot preemption watcher (`--preemption-watch`, `--preemption-budget`) is gone; on SIGTERM the daemon drains in-flight mirror jobs before it exits. Since 0.4.7 the daemon watches for a preemption notice by itself where the Compute Engine metadata server answers (ADR-0018); there is still no value for it. |
| `artifactDaemon.hangar.store`, `.bucket`, `.endpoint`, `.prefix`, `.enabled`, `.webEnabled`, `.scratchPath`, `.scratchSizeLimit`, `.maxContentBytes`, `.maxEntries`, `hangarOutput.strictInputBucket` | Remove all eleven. The closed schema rejects each as an unknown key. The separate input plane is gone: every Run input is an input publication in the output namespace (`hangarOutput.bucket`), read back by a managed read the output plane serves, so there is no input store, bucket, scratch, limit, enable switch, web switch or ready label (`concourse.dev/hangar-v1` is set by nothing; a pod with a tree input requires the execution-control and output ready labels). `artifactDaemon.hangar.capabilityTTL` stays; the one Hangar key signs read, execution control and output capture warrants and is now the artifact daemon key (see [One artifact daemon key](#one-artifact-daemon-key-2026-11-06)). The one scratch and the one set of tree limits are `artifactDaemon.outputScratch.{path,sizeLimit,maxContentBytes,maxEntries,concurrency}`; the daemon is now handed `--output-max-content-bytes` and `--output-max-entries` from them, and bounds captures, input publications and managed reads alike. The daemon's `--hangar-enabled`, `--hangar-store`, `--hangar-bucket`, `--hangar-endpoint`, `--hangar-prefix`, `--hangar-store-id`, `--hangar-token-file`, `--hangar-ca-cert`, `--hangar-scratch-dir`, `--hangar-max-content-bytes`, `--hangar-max-entries` and `--strict-input-bucket`, and the web's `--kubernetes-hangar-enabled` and `--kubernetes-hangar-input-bucket`, are gone; a binary given one exits on the unknown flag. `hangar-store` takes no `--input-namespace`, and its credentials Secret (`hangarStorage.disk.credentials.existingSecret`) must lose its `input` key: the store refuses a `server.json` naming an unrecognized role. Trees in the old input namespace or bucket are orphaned: nothing reads or expires them, so delete them or expire the prefix with a lifecycle rule. The `ArtifactDaemonRefusingForLoad` alert is gone with the refusal reason it watched; `ArtifactDaemonRefusingSignedRequests` replaces it. |
| `hangarOutput.activation` (`target`, `serviceAccount`, `job.*`) | Remove it. The closed schema rejects it as an unknown key. There is no activation walk Job and no activation epoch table: the web writes its `hangar_enabled` row at startup from `hangarOutput.webEnabled`, and that is whether the output plane is in service. To drain, set `hangarOutput.webEnabled=false`, wait for `fly hangar-status` to report zero residue, then turn the daemon's output plane off. |
| `hangarOutput.inventory`, `hangarOutput.reclaimer` | Remove them. The closed schema rejects each as an unknown key. Their Deployments and service accounts are gone: the web runs reclaim (`hangarOutput.reclaim.interval`, `.deleteTimeout`, `.batch`; defaults 1m, 2m, 10) and the orphan sweep (`hangarOutput.orphanSweep.interval`, default 1h). On GCS, move the inventory's list and the reclaimer's get and delete grants on the output bucket to the web's cloud principal (`serviceAccount.annotations`), which must not be the artifact daemon's. On the disk store the web mounts the store's `inventory` and `reclaimer` tokens, and the store's NetworkPolicy admits web. |
| `hangarOutput.database`, `hangarBootstrap.database` | Remove them. The closed schema rejects each as an unknown key. The activation database role and its bootstrap Job are gone; only the web touches the output plane's tables, as web's own database user. Drop the role and its Secret once nothing runs as them. |
| Upgrading past database migration `1789793154` with the output plane in service | Drain the output plane first (`hangarOutput.webEnabled=false`, wait for `fly hangar-status` to report drained). The output scope derives from the tenant and the store (H(tenant, store)), and new objects are published under it. Objects published under the earlier epoch-derived scope are not readable: nothing reads or reclaims them, and they carry no store marker, so the orphan sweep counts them as foreign and never deletes them. Delete them, or expire the prefix with a bucket lifecycle rule. |
| `hangarOutput.activationEpoch`, `hangarOutput.executionControl.keySecret`, `.keyID`, `.publicKeys`, `hangarBootstrap.referencedKeys` | Remove them. The closed schema rejects each as an unknown key. The node daemon is inside the trusted computing base and is reached over mTLS, so its acknowledgement is its answer on that channel and nothing it says is signed: there is no node control key, no key id, no verification ring (the `-hangar-output-control-keys` ConfigMap and the bootstrap's `-hangar-rings-*` Secret are gone) and no control-key generation. The daemon is handed no `--control-key-id`, `--control-key-file` or `--activation-epoch`; its output plane is mounted by `--execution-control`, and it verifies every warrant with the one Hangar key (`--hangar-key`, now from `secrets.artifactDaemonKeySecret`; see [One artifact daemon key](#one-artifact-daemon-key-2026-11-06)). The web is handed no `--kubernetes-hangar-output-activation-epoch` or `--kubernetes-hangar-output-control-keys`. A Run result binds as an input while its Run succeeded and its claim is live, whatever key was in use when it was published. Delete the control-key Secrets once nothing mounts them. |
| `hangarOutput.capabilityKeySecret`, `hangarOutput.materializationKeySecret`, `hangarOutput.materializationKeyID` | Remove them. The closed schema rejects each as an unknown key. One Hangar key now signs every warrant -- read, execution control and output capture -- and every artifact daemon verifies against it; it is now the artifact daemon key, `secrets.artifactDaemonKeySecret` (see [One artifact daemon key](#one-artifact-daemon-key-2026-11-06)). The daemon is handed `--hangar-key=<path>` (renamed from `--hangar-warrant-key`) and `--execution-control` in place of `--capability-key`; `--capability-key`, `--capability-ttl`, `--materialization-key-file`, `--materialization-key-id` and `--hangar-warrant-ttl` are gone, and a daemon given one exits on the unknown flag. The web is handed `--kubernetes-hangar-key=<path>` (renamed from `--kubernetes-hangar-warrant-key`) with `--kubernetes-hangar-warrant-ttl`; `--kubernetes-hangar-output-warrant-key` and `--kubernetes-hangar-output-materialization-key` are gone. Both now mount it at `/etc/concourse/artifact-daemon-key/artifact-daemon.key` (volume `artifact-daemon-key`). Warrants signed under the old keys stop verifying at the switch: drain the output plane first (`hangarOutput.webEnabled=false`, wait for `fly hangar-status` to report no residue). Delete the two old Secrets once nothing mounts them. `web.runInputSigningKeySecret` stays web-only and separate from the artifact daemon key Secret. |
| Upgrading past database migration `1789793155` | Roll the web with `web.strategy: {type: Recreate}`. The migration renames the Run cancellation queue's capture kind (`handoff_classify` becomes `capture_cancel_or_settle` and two dead kinds go); an old web overlapping the new one would misread the kind. |
| Alerts | `HangarOutputInventorySweepStalled`, `HangarOutputInventoryDebtGrowing` and `HangarOutputOperationLeaseUnheld` are gone with their metrics. New: `HangarOutputCapturesStuckPublishing`, `HangarOutputCapturesUnreleased`, `HangarOutputOrphanSweepStalled`, `HangarOutputOrphanSweepFailing` and `HangarOutputDrainResidue`. |
| `artifactDaemon.tls.existingSecret` | Preserve the existing reference and set `artifactDaemon.tls.source: existingSecret`. |
| Implicit certificate generation | Select `artifactDaemon.tls.source: generated` explicitly and leave `existingSecret` empty. Live Helm only; offline/GitOps rendering cannot preserve generated material. |
| `artifactDaemon.resolveCapability.existingSecret` | Replaced by the required `secrets.artifactDaemonKeySecret`; see [One artifact daemon key](#one-artifact-daemon-key-2026-11-06) for the cutover. |
| `--enable-mcp` and `--mcp-client-config` in `web.extraArgs` (removed) | Remove them. Copy the existing registered clients into `mcp.clients`; the chart renders and mounts their ConfigMap. |
| `--mcp-disable-operation` | Move operation IDs into `mcp.disabledOperations`. Restrictions are preserved. |
| Environment equivalents of the above chart-owned arguments | Remove them and use the corresponding explicit values. Conflicting overrides fail rendering. |
| `rbac.brineLive`, `rbac.brineLiveServiceAccount` | Remove them. The closed schema rejects each as an unknown key. The chart no longer renders the `<fullname>-brine-live` ClusterRole, its ClusterRoleBinding or the named ServiceAccount, and an upgrade prunes them. If you run the brine live tier, declare its ServiceAccount, ClusterRole and ClusterRoleBinding outside the chart, beside the cluster's other test identities (JetBridge's own cluster names all three `jetbridge-brine-live`). Copy the rules from the template's last version, `git show dba4b49803:deploy/chart/templates/brine-live-rbac.yaml`, and write the binding subject's namespace out, since nothing fills it in any more. Map the brine job and `main/one-off` to that ServiceAccount with `kubernetes.stepPodGrants`. Create it before upgrading, so no brine build runs without it. |
| `secrets.create` | Remove it, including `false`. The closed schema rejects it as an unknown key. `secrets.signingKeySecret` is now required; without it the render fails naming it. Create the Secret once: `concourse generate-key -t rsa -f session_signing_key`, or without the concourse binary `openssl genrsa -out session_signing_key 4096` (web reads a PKCS#1 or PKCS#8 PEM), then `kubectl create secret generic <name> --from-file=session_signing_key`, and set `secrets.signingKeySecret: <name>`. A release that ran with `create: true` keeps an orphaned `<fullname>-keys` Secret after the upgrade, because it carried `helm.sh/resource-policy: keep`; nothing mounts it, so delete it by hand. That release's sessions reset once, because the old key lived in each pod's emptyDir and is gone with it. A release already on `create: false` with a named Secret renders unchanged apart from dropping the value. |
| `otelMetrics` and `--otel-metrics-*` | Remove them. ATC OTel metrics instruments and both OTLP/GCP export paths are retired. Use `metrics.enabled` for Prometheus; `tracing.*` still exports traces. OTel-only measurements are retired, not replaced by equivalent Prometheus series. |
| `web.extraArgs` | Remove it. The closed schema rejects it as an unknown key. Move each flag to its typed value: `--cookie-secure` needs nothing: web marks its cookies Secure whenever `web.externalUrl` is `https://` (behind a TLS-terminating proxy with an `http://` URL, set `CONCOURSE_COOKIE_SECURE=true` in `web.env` for now); `--kubernetes-pod-scheduling-timeout` is `kubernetes.podSchedulingTimeout`; `--default-task-cpu-request` is `kubernetes.defaultTaskCPURequest` (millicores); `--kubernetes-preferred-step-node` is `kubernetes.preferredStepNode` (`key=value`); the OTLP flags are `tracing.otlpAddress` and `tracing.serviceName` for traces. Retained flags with no typed value can use their `CONCOURSE_*` variables through `web.env`. |
| `kubernetes.imageRegistryPrefix` | Remove it. The closed schema rejects it as an unknown key. The web flag it rendered, `--kubernetes-image-registry-prefix`, was never read: a resource type's image is a registry-image reference the web resolves and pins as written. `kubernetes.imageRegistrySecret` stays. |
| `web.env` entries for removed upstream web flags (`CONCOURSE_ENABLE_GLOBAL_RESOURCES`, `CONCOURSE_ENABLE_RERUN_WHEN_WORKER_DISAPPEARS`, `CONCOURSE_TELEMETRY_OPT_IN`, `CONCOURSE_ENABLE_LETS_ENCRYPT`, `CONCOURSE_ENABLE_*_AUDITING`, `CONCOURSE_SYSLOG_*`, `CONCOURSE_OPA_URL`, `CONCOURSE_CONCURRENT_REQUEST_LIMIT`, `CONCOURSE_STREAMING_ARTIFACTS_COMPRESSION`, `CONCOURSE_TRACING_{JAEGER,HONEYCOMB,STACKDRIVER}_*`) | Remove them at leisure. The web reads an environment variable only through a declared flag, so one naming a removed flag is inert, not an error; global resources are now unconditional and build rerun on a lost worker is off. The flags themselves fail command-line parsing, and the chart has no value that renders them. |
| `image.repository`, `web.externalUrl`, `web.localUsers`, `web.mainTeamLocalUser` | Now required. The chart's `concourse-local` image, `http://localhost:8080` URL and `test:test` main-team admin defaults are gone, and a render that leaves any of them out fails naming it. Set the image repository you deploy, the URL users reach the UI at, the local users (`user:password`, comma-separated) and the main-team admin. A release that relied on the old defaults sets them explicitly to keep its behaviour. |

Keep `postgresql.enabled`, ingress/native TLS choices, monitoring resources,
network policies, PDB, service-account ownership, and other infrastructure
selections explicit. No component is selected from the presence of an endpoint.

MCP requires at least one registered public client. Preserve its exact ID, name,
and redirect URIs; do not substitute a wildcard. Registration does not grant
permissions. OAuth consent, team permissions and operation restrictions still
apply. Use an HTTPS external origin (HTTP is supported only on loopback); MCP
cannot be hosted under a URL subpath. Keep existing database encryption and
session-signing keys. Registering clients does not configure either key for you.

If an old extra ConfigMap mount also supplies a custom CA, retain that mount and
its `SSL_CERT_FILE` setting. Only the MCP registration JSON moves to the new
chart-managed mount at `/etc/concourse/mcp-clients`. Client registration changes
update a pod-template checksum so web reloads the file on rollout.

## Current home cluster

Apply these edits to the existing Argo values; this is a patch guide, not a
replacement values file. Keep the separately managed PostgreSQL deployment,
ingress, encryption, signing keys, registry, and resource settings.

```yaml
artifactDaemon:
  tls:
    source: existingSecret
    existingSecret: concourse-artifact-daemon-tls-pinned
secrets:
  # Created from the old resolve.key bytes; see "One artifact daemon key".
  artifactDaemonKeySecret: concourse-artifact-daemon-key
mcp:
  clients:
    # Copy all current entries from concourse-mcp-clients/clients.json verbatim.
    - client_id: jetbridge-reference
      client_name: JetBridge reference client
      redirect_uris:
        - http://127.0.0.1:8964/callback
  disabledOperations: [] # Preserve any currently configured restrictions.
```

Remove the old `enabled` fields and extra MCP arguments as described above.
The client entry is illustrative: preserve the deployed name and complete list.
The existing `/etc/concourse/mcp` mount contains certificate trust material and
must remain while `SSL_CERT_FILE` references it. No new output-plane bucket,
cloud identity, activation epoch or Run key is needed for this upgrade.

Argo currently follows `core` for the chart while pinning the application image
separately. Coordinate the chart revision and values update before publishing:
old values are deliberately rejected. The home-infra checkout can lag the live
Argo values, so reconcile against the deployed Application before editing it.

## Upgrading from JetBridge 0.3.1

Upgrade the application image and chart together: 0.3.1 has no authenticated MCP
endpoint. Preserve the explicit database mode and existing credentials. Supply
MCP registrations, daemon certificate ownership and the artifact daemon key Secret.
If the old deployment used plaintext daemon traffic or unsigned resolution,
coordinate web and daemon replacement during a quiet build window: mixed old
and new processes cannot necessarily communicate during rollout.

Test the intervening database migrations against a restored copy before release,
and retain a recoverable backup. Existing migration machinery applies the schema
updates; this chart cleanup adds no migration. Preserve database encryption if
already configured. If introducing encryption, use the documented coordinated
key rollout; do not rotate or generate a new key implicitly during this change.

## Migration baseline (2026-10-30)

The 300 upstream migrations up to `1765921815` are now one baseline,
`1765921815_baseline.up.sql`, that runs only on an empty database. A JetBridge
0.3.1 database is past it and needs nothing. A database below it (Concourse
v7.x or earlier) is refused, unchanged, with a message naming JetBridge 0.3.1:
deploy JetBridge 0.3.1 (or Concourse v8.0.x) against it first. The chart's
migration step still runs `concourse migrate --migrate-to-latest-version`;
`--current-db-version`, `--supported-db-version` and `--migrate-db-to-version`
are removed, so drop them from any hand-written job.

## Validation and rollout

1. Render the new chart with the complete migrated values and resolve every
   prerequisite error. Bare defaults intentionally cannot invent clients or
   external Secrets. Do not use `--reuse-values`: it carries the previous
   chart's defaults, so a key the new chart removed (for example
   `artifactDaemon.durable`) fails the render even if you never set it. Use
   complete values files, or `--reset-then-reuse-values` (Helm 3.14 or later).
2. Verify referenced Secrets exist with the required keys, and certificates
   have the daemon service's expected SANs. Rendering cannot verify their contents.
3. Test the chart and matching application image together. Keep optional
   integrations and all Hangar settings at their existing explicit selections.
4. Roll out through the deployment's existing release process; verify existing
   pipelines and cross-node artifact transfer, MCP login/consent, allowed
   operations and operation restrictions. Keep generated certificate mode out
   of Argo/GitOps deployments.

## C7: Run contract simplification

Remove `web.pipelineRunActivationEpoch`, `web.runResults.readConcurrency` and
`web.runResults.scratchSizeLimit`. The closed schema rejects each as an
unknown key. Run admission has no hold; install or pause templates to control
creation. Credentials and input uploads still require Hangar in service.
Result reads are bounded to two concurrent requests with a fixed 1Gi disk
`emptyDir` at `/var/concourse/run-result-scratch`. Private spool preparation
and crashed-process cleanup remain. The removed binary flags are
`--pipeline-run-activation-epoch`, `--pipeline-run-reclaim-batch`,
`--run-result-scratch-dir` and `--run-result-read-concurrency`. Reclamation
processes at most 20 Runs per pass and still retains detached builds and logs.

Migration `1789793159_simplify_run_contract` requires an empty
`pipeline_run_invocations` table. Stop all web nodes and check
`SELECT count(*) FROM pipeline_run_invocations;` before upgrading. If nonzero,
back up the database and deliberately discard retained invocation evidence
with `TRUNCATE TABLE pipeline_run_invocations;`, then retry the migration.
This forfeits replay and credential-owner evidence for those invocations:
do not resubmit their old keys expecting the same Run or resume credential
handoff for them. Existing headers, payloads, inputs, results and build logs
remain. Reconcile uncertain submissions and finish credential handoffs before
this step. Composition retries likewise must not repeat old calls after the
truncate. Do not truncate any other table or disable its immutability guards.
Every migration from the baseline `1765921815` on is forward-only, including
on empty installs. Restore the pre-upgrade database backup, matching image and
encryption key for recovery; starting an old image does not reliably reject
a newer schema. Follow the [restore procedure](../../docs/migration/DATABASE-MIGRATION-RUNBOOK.md#rollback-procedure).

Release server and bundled clients together: Run responses no longer expose
`activation_epoch` or `run_contract_version`; requests/responses no longer
carry `caused_by_run` or `correlation`; terminal results no longer carry
`version`. The shared Run client and MCP observations use the same new shape.

## C6: local authentication and Kubernetes credentials (2026-10-09, reverted in 0.4.1)

0.4.0 removed the external auth connectors, the Vault, CredHub, SSM, Secrets
Manager and Conjur credential managers, and the DogStatsD, InfluxDB and New
Relic metric emitters. 0.4.1 restores the connectors and the credential
managers, configured through `web.env` as before. The three metric emitters
stay removed: use Prometheus (`metrics.enabled`), OpenTelemetry metrics
(`otelMetrics`) or traces over OTLP or to Google Cloud Trace.

## The encryption key (2026-10-30, rotation restored in 0.4.1)

The chart names one source for the database encryption key,
`secrets.encryptionKeySecret`: a reference to a Secret holding the key under
`encryption-key`, rendered as `CONCOURSE_ENCRYPTION_KEY` on the web container
and on the `migrate-db` init container. A deployment that already sets
`CONCOURSE_ENCRYPTION_KEY` through `web.env` keeps rendering unchanged: the
chart accepts that entry in place of the value and copies it onto
`migrate-db`. Setting both fails the render.

0.4.0 also removed key rotation and the keyless mode from the binary; 0.4.1
restores both. To rotate, stop the webs, run
`concourse migrate --encryption-key NEW --old-encryption-key OLD` against the
database once, then point the Secret at the new key and start the webs. A
database encrypted under a key that is lost cannot be recovered: the backup
and its Secret version travel together
([runbook](../../docs/migration/DATABASE-MIGRATION-RUNBOOK.md#rollback-procedure)).

## Typed values and web.env (2026-10-31, web.env kept in 0.4.1)

The settings deployments commonly passed through `web.env` have typed values.
An entry naming a variable whose typed value is also set fails the render
naming the value. 0.4.0 removed `web.env` itself; 0.4.1 brings it back as the
place for everything the chart deliberately does not type: auth connectors,
credential managers and other binary flags. A values file written for 0.4.0
renders unchanged.

| `web.env` entry | Typed value |
| --- | --- |
| `CONCOURSE_ENCRYPTION_KEY` from a Secret | `secrets.encryptionKeySecret: <Secret name>`; the key must be under `encryption-key` (copy it to that key first if it is elsewhere). Rendered on the web and on `migrate-db`, as before. |
| `SSL_CERT_FILE` | `web.caCertFile: <path>`. Keep the `web.extraVolumes` / `web.extraVolumeMounts` entry that mounts the bundle; the path must lie under its mountPath. |
| `CONCOURSE_AUTH_DURATION` | `web.authDuration` |
| `CONCOURSE_RESOURCE_CHECKING_INTERVAL` | `web.checks.interval` |
| `CONCOURSE_RESOURCE_TYPE_CHECKING_INTERVAL` | `web.checks.resourceTypeInterval` |
| `CONCOURSE_RESOURCE_WITH_WEBHOOK_CHECKING_INTERVAL` | `web.checks.webhookInterval` |
| `CONCOURSE_GLOBAL_RESOURCE_CHECK_TIMEOUT` | `web.checks.timeout` |
| `CONCOURSE_GC_ONE_OFF_GRACE_PERIOD` | `web.gc.oneOffGracePeriod` |
| `CONCOURSE_GC_MISSING_GRACE_PERIOD` | `web.gc.missingGracePeriod` |
| `CONCOURSE_SECRET_RETRY_ATTEMPTS` | `web.secretRetry.attempts` (an integer) |
| `CONCOURSE_SECRET_RETRY_INTERVAL` | `web.secretRetry.interval` |
| `CONCOURSE_COOKIE_SECURE` | Nothing: web marks its cookies Secure whenever `web.externalUrl` is `https://`, which it is wherever users reach the UI over HTTPS, a TLS-terminating proxy included. |
| `CONCOURSE_EMIT_TO_LOGS` | Drop it: the Lager emitter and its `--emit-to-logs` flag are removed, and no flag reads the variable. The chart offers Prometheus (`metrics.enabled`) and OpenTelemetry (`otelMetrics.*`). |
| Any name no `concourse web` flag reads (`CONCOURSE_GC_INTERVAL`, `CONCOURSE_BUILD_TRACKER_INTERVAL`, `CONCOURSE_DB_NOTIFICATION_BUS_QUEUE_SIZE`, ...) | Drop it; it never did anything. |
| Any other `CONCOURSE_*` name | Keep it in `web.env`. Auth connectors (`CONCOURSE_OIDC_*`, `CONCOURSE_GITHUB_*`, `CONCOURSE_MAIN_TEAM_*`, ...), credential managers (`CONCOURSE_VAULT_*`, `CONCOURSE_AWS_SSM_*`, ...) and `CONCOURSE_TRACING_STACKDRIVER_PROJECTID` are configured this way. |

Each typed value is empty by default and then renders nothing, so the binary
keeps its default; durations are Go durations, checked by the schema.

## Security hardening (2026-11-06)

A values file renders unchanged, and nothing here needs an edit to upgrade.
Three changes can still reach a deployment that depends on what they
remove.

- **The artifact helper image is pinned.** `kubernetes.artifactHelperImage`,
  and the binary's own default for `--kubernetes-artifact-helper-image`, are
  `alpine:3.24.4@sha256:93b41ef40b1677fce8fcc64ff4af09daddfacf5040afde618bc46c1e2d1cc7d4`
  instead of `alpine:latest`. A node pulls it once. A cluster that mirrors or
  pre-caches images, or cannot reach Docker Hub, must mirror that exact image
  (by its digest) before upgrading, or set `kubernetes.artifactHelperImage` to
  its own copy; otherwise every step pod with an input waits on its init
  container's image pull. A deployment that already sets the value keeps it.
- **The web ServiceAccount is narrower.** Its pod-manager Role no longer grants
  `apps/deployments` or `apps/daemonsets`, which the web never used, and its
  ClusterRole grants `secrets: get` only when the Kubernetes credential manager
  is on (`kubernetes.credentialManager.enabled`, or `CONCOURSE_KUBERNETES_IN_CLUSTER`
  or `CONCOURSE_KUBERNETES_CONFIG_PATH` in `web.env`). Anything else that runs
  as the web ServiceAccount loses them too: a `kubernetes.stepPodGrants` entry
  or `kubernetes.serviceAccount` naming it, or a job that borrows its token.
  Give such a workload its own ServiceAccount and RBAC before upgrading. The
  chart does not refuse a grant naming the web ServiceAccount.
- **The web's credentials are in a Secret.** The inline database password
  (`postgresql.password`, when `postgresql.existingSecret` is unset) and
  `web.localUsers` are rendered into `<fullname>-web-credentials` and reach
  `migrate-db` and the web as `CONCOURSE_POSTGRES_PASSWORD` and
  `CONCOURSE_ADD_LOCAL_USER`, not as `--postgres-password` and
  `--add-local-user` args. Each holds what the old arg delivered, after YAML's
  reading of the unquoted arg (a ` #` comment and trailing spaces dropped) and
  the kubelet's `$$` -> `$`. A value holding `$(` stays an arg, rendered as
  before, because the kubelet expanded `$(VAR)` in args and never expands a
  Secret's value; so does every local user when one entry does, and either
  value when a `web.env` entry names its variable. A Secret named
  `<fullname>-web-credentials` that the chart does not own must be renamed
  before upgrading. The bundled PostgreSQL pod still reads its password from
  its own env.

## One artifact daemon key (2026-11-06)

One Secret, `secrets.artifactDaemonKeySecret`, holds the artifact daemon key:
exactly 32 random bytes under `artifact-daemon.key`. The web signs every
resolve capability and every Hangar warrant with it and every daemon verifies
them (the two MACs are domain-separated). It is required on every install.
It replaces `artifactDaemon.resolveCapability.existingSecret`,
`artifactDaemon.hangar.keySecret`, `artifactDaemon.hangar.allowGeneratedKey`
and the `hangar.key` entry of the daemon TLS Secret. The closed schema rejects
each removed value as an unknown key; the chart renders no `hangar.key`,
mounts `/etc/concourse/artifact-daemon-key/artifact-daemon.key` in web and
the daemon, and hands it to `--resolve-capability-key` and
`--kubernetes-artifact-daemon-resolve-capability-key` always, and to
`--hangar-key` and `--kubernetes-hangar-key` with
`hangarOutput.executionControl.enabled`. The Hangar bootstrap no longer
creates a warrant key Secret; it still creates the disk store's Secrets and
the Run input signing key, which must be a different Secret.
Resolve has no unsigned mode: the daemon does not start without
`--resolve-capability-key`, and the web does not start without its own.

On an existing cluster, in this order:

1. Create the one Secret from the current resolve key's bytes, so resolve
   capabilities already minted into pending step pods keep verifying:

   ```sh
   kubectl -n <ns> get secret <resolveCapability.existingSecret> \
     -o jsonpath='{.data.resolve\.key}' | base64 -d > artifact-daemon.key
   test "$(wc -c < artifact-daemon.key)" -eq 32
   kubectl -n <ns> create secret generic <new name> --from-file=artifact-daemon.key
   rm artifact-daemon.key
   ```

   Anything outside the chart that reads the old Secret by name must be
   given the new one before step 4: an RBAC Role's `resourceNames` for a
   test or tooling ServiceAccount, for example (JetBridge's live tier reads
   the key from the Secret the daemon mounts, and is refused until its Role
   names the new Secret).

2. If the output plane is on (`hangarOutput.executionControl.enabled`), drain
   it: set `hangarOutput.webEnabled: false`, remove `web.runInputSigningKeySecret`
   and `web.runCredentialWorkerImages` (the chart refuses the first while the
   plane is out of service, and the second without the first; note both for
   step 5), and sync. Then wait until nothing holding an old-key
   warrant is in flight: `fly -t <target> hangar-status` shows
   `pending captures`, `publishing captures` and `unreleased captures` all 0,
   and no reader claim (an in-flight managed read) is open. Do not wait for
   `out of service, drained`: `open claims` also counts consumers' claims on
   retained Run results, which a landing queue keeps open indefinitely and which
   hold no warrant (a result binds whatever key published it).
   `hangar-status` does not separate the two kinds; readers' claims are the
   ones with an expiry, so read them from the database:

   ```sql
   SELECT count(*) FROM hangar_claims
    WHERE released_at IS NULL AND expires_at > now();
   ```

   or, without database access, wait `hangarOutput.operationTimeout` plus five
   minutes after the three capture counts reach 0: no new read is admitted
   while the plane is out of service, and a reader's claim lapses by then
   ([docs/hangar.md](../../docs/hangar.md#in-service-and-the-drain)). Every
   warrant the web signed with the old Hangar key stops verifying in step 4.
   Drain on the OLD chart: a GitOps tool that renders the chart from a moving
   revision cannot render these values once that revision carries this chart,
   so drain before it does, or pin the revision while you drain. No Run is
   admitted while the plane is drained, so a landing queue on the cluster
   lands nothing until step 5: land what must reach the trunk first.
3. Switch values: set `secrets.artifactDaemonKeySecret: <new name>` and remove
   `artifactDaemon.resolveCapability` and the whole `artifactDaemon.hangar`
   mapping (`keySecret`, `allowGeneratedKey` and the `hangar:` key itself);
   keep `hangar:` only to set `capabilityTTL` under it. Keep
   `webEnabled: false` and the two web values removed.
4. Sync, then make sure the web Deployment and the artifact daemon DaemonSet
   have both rolled: both read their keys at startup. The pod templates change,
   so a sync rolls them; otherwise `kubectl -n <ns> rollout restart` each, and
   wait for `kubectl -n <ns> rollout status` on both.
5. Re-enable: set `hangarOutput.webEnabled: true`, restore
   `web.runInputSigningKeySecret` and `web.runCredentialWorkerImages` as they
   were, and sync.
6. Delete the old resolve Secret and the old Hangar key Secret (the bootstrap
   never deletes one), and drop `hangar.key` from an operator-managed daemon
   TLS Secret, once nothing mounts them.

If the order is wrong: a key made from fresh bytes instead of `resolve.key`
fails the input fetch (403) of every step pod created before the restart,
for as long as its capability lives (56m at defaults). Skipping the drain
fails in-flight managed reads and capture control with refused warrants:
restarted daemons refuse old-key warrants and daemons not yet restarted refuse
the new web's. Restarting only one side leaves the same split until the other
restarts, and re-enabling before both have rolled admits work into it.
Deleting an old Secret before the rollout finishes leaves a restarted old pod
unable to mount it. Rendering the new chart before the values change fails,
naming the removed key, and the cluster stays on the old release.

## The privilege mode (2026-11-09)

A new value, `kubernetes.stepPrivilege` (`any | granted`, default `any`),
chooses which step pods may run a privileged container or init container.
Nothing needs an edit to upgrade. `any`
is the behaviour before this value: a step pod is privileged when its task's
`privileged:` or, for a get, put or check, its resource type's says so,
whatever `kubernetes.stepPodGrants` declare, and an `any` render is byte for
byte the render of the chart before it. A grant that already sets
`privileged: true` changes nothing until you choose `granted`.

In both modes, and under every grant, the web refuses a step pod that adds a
Linux capability or joins the host's network, PID or IPC namespace, naming
what it found: a grant's `privileged: true` admits a privileged container
only. No step the runtime builds asks for either, so this changes nothing a
deployment runs today.

Under `granted` the web refuses, when it creates the pod, every privileged step
outside a grant that declares `privileged: true`. The step fails with an error
naming its owner (`<team>/<pipeline>/<job>` or `main/one-off`) and the grant it
lacks, and no Pod or Job is made. A build that can hold no grant (an instanced
pipeline's job, another team's one-off, a Run, or a build the web cannot find)
fails the same way, and a failed build lookup fails any step. A check is
owned by the resource type whose image it runs: a privileged check is admitted
only under a grant whose owner is `<team>/<pipeline>/resource-type/<type>`,
with `privileged: true` and no `serviceAccount` (a type built on a privileged
type needs the privileged type's grant; the type must be a lowercase
identifier). A check of a base type, of an instanced or Run pipeline, or in a
one-off build is refused. A grant binds a team and a pipeline *name*, as a job
grant does: whoever may set the pipeline of that name, including re-creating
it after it is destroyed while the grant remains, gets the grant. A task file can name a granted type as its `image_resource.type` with any source, so grant privileged types only in pipelines whose task configs are trusted. In a job build, a task image of a privileged custom type needs both: the job's grant for its image get and the resource-type grant for its image check. An unknown mode
stops the web at startup. To opt in:

1. Run `hack/step-pod-audit pods` against the cluster (it is read-only). Each
   privileged step pod it reports beyond a grant is an owner that needs one; a
   privileged check pod needs a resource-type grant for the privileged type it
   runs, which the pipeline's `resource_types` show.
2. Add a `kubernetes.stepPodGrants` entry with `privileged: true` for each such
   owner, leaving `serviceAccount` out to keep the default step pod identity's
   account, and sync. Under `any` this changes nothing a step runs.
3. Set `kubernetes.stepPrivilege: granted` and sync; the web logs
   `step-privilege-mode` with the mode and the privileged grants at startup.
   A privileged step of an owner no grant can name (an instanced pipeline's
   job or check, another team's one-off, a Run, a check of a base type) must
   lose its `privileged:` first. `hack/step-pod-audit pods` then holds each
   privileged check pod to the grant its `concourse.dev/step-pod-grant`
   annotation names.

`granted` with no privileged grant is legal: nothing runs privileged. A step
pod already running when the mode changes, or when a grant is removed, is
admitted again when a step comes back to it (a repeated check reusing its
pod, a running step a restarted web resumes, under either step runtime). This
re-admission judges privilege only: a privileged container outside a grant
that declares `privileged: true`. What a mutating webhook added to the stored
pod (a mesh init container's capability, a host path) and host paths moved
across a restart are not judged again. A pod the gate now refuses is deleted
and the step fails, naming the grant it lacks, and no fresh pod replaces it. A
Run's exact execution is failed the same way but not deleted. A step that had
already finished when the web came back keeps its result, read with no
admission, since nothing runs. A pod nothing comes back to keeps running until
its build ends, and `fly intercept` into a pod made before the switch is still
allowed (on the `exec` step runtime; `kubernetes.stepRuntime: job` refuses
every intercept). So after switching to `granted`, run `hack/step-pod-audit pods` and
delete the privileged pods it lists beyond a grant (or abort their builds)
before reading the audit as the gate's. To back out, set `any` (or remove the
value) and sync.

## The `job` step runtime without exec (2026-12-05)

For an operator moving a deployment to `kubernetes.stepRuntime: job`, or
upgrading one that already runs `job`. A deployment on `exec`, the default,
has nothing to drain and nothing to change; two things reach it, both marked
below (a credential handoff can answer 409, and its web lists step Jobs).

From this release a web on `job` execs into no pod:

- every step it runs is a step Job, a Run's exact executions included
  ([ADR-0018](../../docs/adr/0018-under-the-job-step-runtime-an-exact-execution-is-a-step-job.md));
- `fly intercept` is refused;
- a Run's credential is pulled by its result producer
  ([ADR-0017](../../docs/adr/0017-a-step-jobs-producer-pulls-its-run-credential.md));
- the web constructs no exec transport at all, so it cannot reach anything
  the `exec` runtime left in a pause pod;
- the chart's Role grants neither `pods/exec` nor `create` on `pods`.

**None of this has run on a cluster.** It is covered by unit and component
tests (a fake API server, a real node ledger, and for a Run's cancellation a
real database). Make the first move to it on a deployment you can drain and
switch back.

### What is different under `job`

**`fly intercept` is refused.** The web answers 409 with the reason before a
session starts, for every container, and `fly intercept` prints it. To debug
a step, exec into its pod under your own Kubernetes permissions while the
step runs (a step Job's pod ends with its command):

    kubectl -n <step namespace> get pods -l concourse.ci/handle=<handle>
    kubectl -n <step namespace> exec -it <pod> -c main -- sh

The refusal names the namespace and the handle. To intercept through `fly`,
the deployment has to run `exec`.

**A Run's result producers need a worker image that pulls.** Under `job`
every producer is in a step Job's pod, which cannot be handed its credential
by exec, so its worker asks the web for it. The web serves
`/runtime/v1/run-credential` and `/runtime/v1/run-credential/ready` to step
pods on its step channel, beside the step envelope route, and gives an exact task's container the URL and its step token
file (`JETBRIDGE_RUN_CREDENTIAL_URL`, `JETBRIDGE_STEP_TOKEN_FILE`). A Run's
task with a param of either name, or `JETBRIDGE_STEP_CA_FILE`, is refused
under either step runtime. A `jb-review-worker` image built before
this release never asks: the handoff is refused after 30 seconds, before the
Run's one-use claim is spent, the submission reports that nothing was
claimed, and the web logs `run-credential-not-ready` with the reason.
Repeating it fails the same way on that image. Build the worker image from
this release and replace the digest in `web.runCredentialWorkerImages`
before the deployment runs `job` on this release. The templates need no edit,
and the new image works under `exec` unchanged, so pinning it early is safe.

**The credential crosses the step channel, which is TLS the pod verifies.**
The pull is served where the step envelope is: on the web's step channel, a
TLS listener of its own, at the URL the chart renders
(`https://<fullname>-web-step.<release namespace>.svc:8444/...`). Each step
pod is given the web's trust anchor in its own spec and tells its step
token, and takes a credential, only to and from a web that anchor vouches
for ("The step channel over TLS", below). A web on `job` refuses to start
with a plain-HTTP `--kubernetes-step-envelope-url`, which gave all of that
up: there the credential and the pod's step token crossed the pod network in
clear, a token read there could be replayed to ask for that pod's
credential, and whatever could answer in the web's place could hand the
worker a credential of its own.

**With several web replicas a handoff can miss.** The credential waits for
its pod in the memory of the one web replica that took the owner's request.
The handoff succeeds with high probability, not certainty; one that misses
is refused or fails, says so, and is made or submitted again.

**The launcher takes no proxy from the step's environment.** Its envelope
fetch, and the worker's pull, go to the envelope URL directly. Step pods that
could reach the web only through `HTTP_PROXY`/`HTTPS_PROXY` set in the step's
environment cannot start under `job`.

**A credential handoff can answer 409, under either step runtime.** The web
looks at the producer before it claims the Run's one delivery. A producer
that is not there to receive (its execution ended, its pod is gone, or under
`job` its pod is not asking this web) is refused with 409 and nothing is
claimed, where the handoff used to claim and then fail with 503. `jb review`
and `jb implement` say so and the same command retries. A client of the API
that treats every non-200 from `POST .../runs/N/credentials/RESULT` as final
should treat 409 as "not claimed, may be made again".

### The Role under `job`, and the order to deploy in

With `kubernetes.stepRuntime: job` the pod-manager Role no longer grants
`pods/exec` or `create` on `pods`. A web from this release needs neither: a
step's pod is made by the Job controller, and the web execs into nothing.
Under `exec` the Role is as it was. A hand-written Role for a `job`
deployment may drop the same two.

**A web image from before this release, on `job`, needs both.** It makes a
pause pod for each of a Run's exact executions and execs the command into
it, and it execs for `fly intercept`, for the Run credential handoff and to
end a finished Run task's pause container. Run against this Role, that web:

- fails every Run step when it starts: creating its pause pod is forbidden,
  the step errors and the Run fails;
- cannot close a Run execution already running on a pause pod: reading its
  exit and stopping it are execs, which are forbidden, so the execution
  stays open and its Run `running`;
- fails `fly intercept` and every credential handoff with the API server's
  refusal.

Ordinary builds are unaffected: they were step Jobs already.

So the image moves first and the Role second:

1. Pin a worker image that pulls (above).
2. Drain Runs (below).
3. Roll the web to this release's image, with the Role still granting both.
4. Confirm the new image is the one serving: a web on `job` that answers
   `fly intercept` with `409 Conflict: intercept refused` is it. An older
   image starts a session.
5. Then apply the chart whose Role drops the two grants.

`helm upgrade` to a chart and image of the same release applies the Role
and the Deployment together, and the old web pod serves until the new one is
ready. With Runs drained and nobody intercepting, nothing in that interval
needs the grants.

A deployment whose chart follows a branch while its image is set by a
pipeline that runs afterwards (the home cluster: ArgoCD tracks `core`, and
the image lags by one pipeline run) is the case to watch. There the Role
would arrive before the image and the old web would run against it for a
whole pipeline run. That is why the Role change is a commit of its own:
land everything before it, wait for the image built from that to be the one
serving (step 4's check), and only then land the Role change. The commits
before it are deployed together, as one image, for the same kind of reason:
between the one that moves a Run's exact executions to step Jobs and the one
that tells an exact task where to pull its credential, a web on `job`
cannot hand a result producer its credential at all, so no image built from
a commit between them should be deployed. No value or flag selects the old
Role under `job`; the chart offers
the two step runtimes and nothing between them
([ADR-0008](../../docs/adr/0008-the-chart-offers-choices-not-flags.md)).

If the old image is caught against the new Role anyway, there are two ways
out.

- **Wait for the new image.** Ordinary builds are unaffected by the Role,
  so it is enough to pause whatever admits Runs (the landing queue), leave
  `fly intercept` alone, and let the image arrive. Runs that failed in the
  meantime are submitted again. This is the one to prefer.
- **Set `kubernetes.stepRuntime: exec` and sync**, when a Run execution is
  already open on a pause pod and its 24 hours will not last until the new
  image (which, on `job`, could not close it either). The Role under `exec`
  grants both and the old image runs `exec` as it always did. But the old
  image has no rule for a step the other runtime started: switched to
  `exec` with ordinary builds in flight as step Jobs, it runs each of them
  a second time in a pause pod beside its Job. So first pause the pipelines
  and let the ordinary builds finish, then switch, close the open execution
  there, and drain again before going back to `job`.

### Drain before the upgrade, and before any change of the value

A step belongs to the step runtime that started it. A web that finds a step
whose pause pod (the web runs `job`) or step Job (the web runs `exec`) the
other runtime made does not run it again, does not follow it, and deletes
nothing. Before this release such a step was silently run a second time
beside the first pod.

**Upgrading a deployment that already runs `job` is such a change for its
Runs.** Before this release a Run's exact executions ran on pause pods under
either value, so the ones in flight when the new image starts are, to the new
web, steps the `exec` runtime started, and the new web cannot exec into
them. Ordinary builds on a `job` deployment are unaffected by the upgrade.

To drain: pause the pipelines, the landing queue and anything else that
admits Runs; wait for `fly builds --count 200` to show nothing `started`, and
for `kubectl -n <step namespace> get pods,jobs -l concourse.ci/handle` to
show no running step; then move the image or change the value, and sync. For
the upgrade of a `job` deployment it is enough that no Run is in flight.

### A step caught in flight anyway

- **A step that had finished is reported as it finished**, wherever its
  result is on record outside the pod's process: the exit status noted on an
  ordinary step's pod, or the outcome the node recorded for a Run's exact
  execution. A step Job whose command had ended with nobody following it is
  recorded from its launcher's record and reported the same way. The one
  exception is a Run's get or put that the `exec` runtime finished
  successfully: its answer is read by an exec into the pause pod, so on a
  `job` web it errors.
- **A step that had not finished errors**, naming the runtime it belongs to.
  For an ordinary build, rerun the build; the other runtime's pod or Job is
  collected by the reaper once its build is over.

A Run's build with an exact execution still open does not finish by
erroring: the build stays unfinished, and the Run `running`, until the
execution is closed. Which web can close it depends on which runtime started
the execution.

- **Started under `job`, the web now on `exec`.** Abort the build. Stopping
  a step Job's command and reading how it ended are Kubernetes API calls, so
  a web on either runtime closes the execution. Or switch back to `job`,
  where the build picks its Job up again.
- **Started under `exec`, the web now on `job`.** Stopping the command and
  reading its exit are an exec into the pause pod, and a web on `job` holds
  no exec transport: aborting the build there does not close the execution.
  The web leaves it open and logs `execution-needs-the-exec-step-runtime`
  with the execution, its node and the remedy. Set
  `kubernetes.stepRuntime: exec` (on this release's image), and there abort
  the build or let it finish; then drain and switch to `job` again.
- **An execution the node recorded no start for** is closed by aborting its
  build, on either runtime. One whose start was recorded and then never
  delivered into its pause pod counts as started under `exec`: closing it is
  an exec too.

**The limit is 24 hours.** A pause pod's container is `sleep 86400`. An
execution the `exec` runtime started must be closed by a web on `exec`
within 24 hours of its pause pod's creation. After that the pod has exited,
the exit journal in it cannot be read by anyone, and the execution cannot be
closed: its Run stays `running`. Nothing records a closure that was not
observed. Do not leave a Run caught by a switch overnight.

**A finished pause pod the `exec` runtime left is not ended early.** A Run's
finished task on a pause pod is owed an early end of its pause container, so
that it reserves nothing ([ADR-0014](../../docs/adr/0014-a-finished-step-reserves-nothing.md));
when the web that owed it is gone, the reaper of a web on `exec` pays it. The
reaper of a web on `job` cannot: such a pod keeps its requests reserved
until its build ends, when the reaper deletes it as it deletes any pod.

### Going back to `exec`

Drain as above, set `kubernetes.stepRuntime: exec` (or remove the value) and
sync. Nothing else is undone by hand: the Role grants `pods/exec` and
`create` on `pods` again, the web holds the exec transport again,
`fly intercept` works, credentials are handed over by exec, and the worker
image pinned for the pull serves `exec` unchanged.

**The `exec` web lists step Jobs.** To find a step the `job` runtime left, a
web on `exec` lists `batch/jobs` by the step's name before it makes a pause
pod, and its reaper collects the step Jobs left behind. The chart's Role
grants that under both step runtimes. A hand-written Role without it is tolerated: the
web logs `step-jobs-not-listed` once and does not look again until it
restarts, so on that deployment a step the `job` runtime left is not found
and a pause pod is made beside its Job. Any other failure of that list fails
the step.

**Going back to an older image is a change of runtime for Runs too.** An
image from before this release, on `job`, runs a Run's exact executions on
pause pods and has no rule for a step the other runtime started: it makes a
second pod beside a step Job it finds. Drain before rolling the image back,
and roll the chart back with it or set `exec`: on `job` that image needs the
two grants this chart's Role no longer has.

## The step channel over TLS (2026-12-05)

For an operator of a deployment on `kubernetes.stepRuntime: job`. A
deployment on `exec`, the default, has no step channel: nothing here listens,
renders or is asked of it.

Under `job` a step Job's pod calls the web for itself: its launcher fetches
the step envelope, and a Run's result producer pulls the Run's credential.
Those routes are the step channel, and they used to be on the web's plain
HTTP port. They are now on a TLS listener of the web's own, which a step
pod verifies against a trust anchor the web derives from the session signing
key and stamps into each step Job
([ADR-0019](../../docs/adr/0019-the-step-channel-is-the-webs-own-tls-listener.md)).
There is nothing to create: no CA, no Secret, no value.

**None of this has run on a cluster.** It is covered by unit tests over real
TLS connections and by chart render tests.

### It lands in three steps, and each waits for the one before

The chart tracks core and the running image lags it by one pipeline run, so
a chart that sent step pods to the new listener before the image served it
would fail every step with an envelope. The move is therefore three changes,
each safe under the image the one before it left running.

**Step 1: the listener (two charts before this one, and the image built
with it).** The web on `job` listens on 8444 and logs `step-channel-listening`. The chart adds
the Service `<fullname>-web-step` (always ClusterIP), the container port,
and 8444 beside 8080 in the NetworkPolicy rules that let step pods to the
web. At that step the step envelope URL the chart renders is unchanged,
plain HTTP on the web's main Service, so step pods behave exactly as before
and nothing uses the listener yet. Under the image from before this step the new Service
selects a port nothing listens on, which harms nothing.

Two things can stop a web from this step starting, both by name:

- a listener already on 8444. `web.tls.bindPort` or `metrics.port` set to
  8444 fails the render under `job`; move it before this chart syncs.
- `--kubernetes-launcher-image` set to an image older than this step. The
  launcher init now runs `jb-launcher install` from that image. The chart
  does not set the flag, and the web then uses its own image.

**Before step 2, check that every web pod serves the listener.** Each web
pod logs one line when it does:

    kubectl -n <release namespace> logs -l app.kubernetes.io/component=web \
      --tail=-1 --prefix --max-log-requests=<at least the number of web pods> \
      | grep step-channel-listening

`--prefix` puts the pod's name before each line, so the output shows which
pods logged it; `--max-log-requests` is needed with more than five web pods,
which is as many as `kubectl logs` reads by default. Count the pods, not
`web.replicas`: a rollout runs more than that for a while, and `kubectl`
fails with an error when there are more pods than the number given; it does
not read some of them.

Every running web pod must have logged it, and every line must carry the
same `anchor_sha256`: that is the SHA-256 of the trust anchor, and replicas
that disagree do not share one session signing key. `host` is the name the
certificate carries, which at this step is still the main Service's. Then
check the Service has the web's pods behind it:

    kubectl -n <release namespace> get endpointslices \
      -l kubernetes.io/service-name=<fullname>-web-step

A web pod that did not log the line runs an image from before step 1, or
logged `step-channel-not-listening` instead, with the cause: on a plain-HTTP
step envelope URL a web of step 1's or step 2's image that cannot make the
listener's certificate (no session signing key, or a host no certificate can
name) starts without the listener. Do not take step 2 until every web pod has logged
`step-channel-listening`.

**Step 2: the chart sends step pods to the listener (the chart before this
one).** It renders the step envelope URL as
`https://<fullname>-web-step.<release namespace>.svc:8444/runtime/v1/step-envelope`.
From the web's next start every step Job it builds carries the trust anchor,
and its pod verifies the web before it tells it a token. Under the image of
steps 1 and 2 the web's plain port keeps serving the step pods that were
created before, with the plain-HTTP URL they hold.

Under an image from before step 1 that chart fails every step that needs an
envelope (every check, get and put, and every task of a Run): that image
does not listen on 8444. That is what the check above is for.

**The web may roll into step 2 with steps in flight.** While the web
Deployment rolls from the old URL to the new one, web pods of both are
running, and each presents a step channel certificate for the host of its
own URL. They are kept apart: the chart labels each web pod with a hash of
the step channel host it was started with (`concourse.ci/step-channel-host`),
and the step channel Service selects on it. So the Service holds only pods
started with the new URL, and a step pod sent there is never handed to a pod
that would present a certificate for the old host. Pods of the old URL go on
serving the step pods they created, over plain HTTP on the web's main
Service, which selects web pods of both kinds; a new pod serves those routes
on its plain port too, until step 3.

One thing waits. A step created by a new web pod before any new web pod is
Ready finds the step channel Service with no endpoints: its launcher's
connection fails, and it asks again, for up to ten minutes, until a new pod
is Ready. A Run's producer does the same within its `--handoff-timeout`.
Neither fails because of the rollout unless no new web pod becomes Ready in
that time.

The label is on the pod template only. The Deployment's selector, which
cannot be changed, does not carry it. A later change of the host (a renamed
release) changes the label with it, and is kept apart the same way; the
step pods created for the old host still hold the old name and anchor, so
that change is still made after a drain.

**Going back from step 2's chart to step 1's is not kept apart.** The chart
of step 1 renders the step channel Service without the label in its
selector, so as the web rolls back the Service holds every web pod: those
restarted with the plain-HTTP URL, whose certificate names the main
Service's host, beside those still running with the step channel's. A step
created by a pod of step 2 whose request reaches a reverted pod is refused
by name and fails at once (`the web's certificate was not accepted by this
pod's step channel trust anchor`). Take that rollback after a drain, or
with `web.strategy: {type: Recreate}`. After step 3 it also needs the image
of step 1 or step 2 put back first: the image of step 3 does not start on
the plain-HTTP URL that step 1's chart renders.

After the sync, every web pod's `step-channel-listening` line names the new
host, `<fullname>-web-step.<release namespace>.svc`, and all carry one
`anchor_sha256`. Under the image of steps 1 and 2 the line also says
`"step_envelope_url_scheme":"https"`. The fingerprint is not the one logged
at step 1: the anchor vouches for one host, and the host changed.

**Before step 3, check that no step pod still holds a plain-HTTP URL.** A
step Job keeps the URL it was created with for as long as its pod lives, and
a Run's producer may ask its credential URL late in its life. Once the web
pods of step 2 are the only ones running, look for step pods that were
created before them:

    kubectl -n <step namespace> get pods -l concourse.ci/worker \
      --field-selector=status.phase!=Succeeded,status.phase!=Failed -o yaml \
      | grep -E 'http://[^"[:space:]]*/runtime/v1/'

`<step namespace>` is `kubernetes.namespace`, or the release namespace when
that is unset. A line of output is a step pod sent to the plain port: its
launcher's `--envelope-url`, or an exact task's
`JETBRIDGE_RUN_CREDENTIAL_URL`. Wait for those pods to finish, or drain as
under "Drain before the upgrade" above, until the command prints nothing.

**Step 3: plain HTTP is refused (this chart, and the image built with it).**

- A web on `job` refuses to start with a step envelope URL that is not
  https, naming the flag and the URL to give. The chart has rendered an
  https URL since step 2, so this is met only by a web started by hand, or
  by this image under a chart from before step 2: sync the chart.
- The step pod routes are served on the step channel alone. The web's own
  ports answer 404 for `/runtime/...`, saying where the routes are, and each
  route refuses a request that did not arrive over TLS. A step pod created
  with a plain-HTTP URL that calls the web after this image starts is
  answered 404 and its step fails; that is what the check above is for.
- A step Job whose pod calls the web is built only with an https URL and a
  trust anchor.
- The two NetworkPolicy rules that let step pods to the web name 8444 only.

### What a step pod can reach of the web after step 3

With `networkPolicy.enabled`, the chart's rules for step pods no longer name
the web's port 8080. What that denies depends on the rest of the policy:

- The task egress policy, which renders only when
  `networkPolicy.taskEgressTo` has entries and confines step pods only in
  the release namespace, let step pods to the web on 8080 and 8444 under
  `job`. It now lets them to 8444 only, as under `exec` it lets them to
  neither.
- The web's own policy admits step pods on 8444 only. But its first rule
  admits whoever `networkPolicy.ingressFrom` names on 8080, and with
  `ingressFrom` unset that rule admits every caller. So step pods are kept
  from the web's 8080 on the web's side only where `ingressFrom` is set and
  does not select them.
- With `networkPolicy.enabled` false, or a network plugin that enforces no
  NetworkPolicy, nothing is denied.

A step never needed 8080 for the runtime's own purposes, and after step 3
nothing of the step channel is served there. A pipeline's own task may
still call the web's API: a task that runs `fly` against the web's
in-cluster Service, or a resource that calls `ATC_EXTERNAL_URL` where
`web.externalUrl` names that Service. Under a task egress policy such a step
could reach 8080 on `job` while the step channel was served there, and
cannot after step 3, as it never could on `exec`. Let it through by name:

```yaml
networkPolicy:
  taskEgressTo:
    - podSelector:
        matchLabels:
          app.kubernetes.io/component: web
```

and, where `ingressFrom` is set, add a peer there that selects the step pods
that should be admitted. An entry of `taskEgressTo` is a peer with no ports,
so it lets every step pod to every port of what it selects; that is the
value's existing shape. The artifact daemon's port and DNS are let through
by rules of their own, which this change does not touch.

### The session signing key now matters to steps

Step pods verify the web from step 2 on, and a step pod holds the trust
anchor of the session signing key its web had when the pod was created. If the key in
`secrets.signingKeySecret` changes, the web's certificate is issued under
another anchor and such a pod refuses it: a step that has not yet fetched
its envelope fails at once with `the web's certificate was not accepted by
this pod's step channel trust anchor`, and a Run's producer that has not yet
pulled its credential fails its handoff naming the certificate. A step
already running its command is not affected.

So rotate the key only after a drain: pause what admits builds and Runs,
wait for no step to be running (as under "Drain before the upgrade" above),
replace the Secret, restart the web, and check that every web pod logs the
same new `anchor_sha256`. Changing the host step pods are sent to (a
renamed release, another release namespace) is the same kind of change, for
the same reason: drain first.
