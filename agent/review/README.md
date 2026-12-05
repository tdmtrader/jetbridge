# Review worker

A human, Codex, Claude, or another MCP client can submit the same
inspection-only review. The CLI and stdio MCP use one shared client and the
platform's durable Run, input and result contracts. No additional job store is
involved. The client is the workload-neutral `agent/runclient` Run client; `agent/review/client`
binds it to review's bundle, `change` input, `findings` result and report.

## Capture and submit

Build `jb` with `go build -o /tmp/jb ./cmd/jb`, then use a saved `fly` login:

```sh
jb review capture --repo /path/to/repo --base origin/main --head HEAD \
  --plan /path/to/plan.md --output /path/outside/repo/change
jb review submit --target YOUR_TARGET --team YOUR_TEAM --template review \
  --input /path/outside/repo/change --receipt /path/outside/repo/request.json \
  --auth-file /owner/selected/auth.json
```

The plan is optional. The receipt must be outside the input bundle. It retains
only destination, input digest and invocation/Run identifiers, never credentials
or upload bearers. Retry with the **same receipt** after interruption. A changed
input or destination requires a new receipt. Losing a response does not create a
second Run. A claimed credential delivery is never retried or reseeded.

Only `ready: true` confirms that the Run's worker accepted the session's
credentials and checked its installed Codex version. It does not confirm provider
login or review success. An admitted but unready response still includes the Run
handle. Once ready, the caller can close the CLI or MCP and check the Run later.
Each session receives its own memory-backed credential home; refreshes stay there
and are discarded with it. Nothing is written back to the owner's auth file.

## Operator template

The [review template](../../deploy/review-template.yml) contains one inline task,
input `change` and result `findings`. Install it with fixed operator choices:

```sh
fly -t YOUR_TARGET set-pipeline --team YOUR_TEAM -p review -c deploy/review-template.yml \
  -v review_worker_image=YOUR_REGISTRY/review-worker@sha256:YOUR_DIGEST \
  -v review_model=YOUR_CODEX_MODEL
fly -t YOUR_TARGET unpause-pipeline --team YOUR_TEAM -p review
```

Build that image from `deploy/Dockerfile.review-worker`. Its default criteria
are embedded from `review-profile.md`; image digest and model are selected at
installation, not supplied by review requests.

The template alone does not fix the image: any team member able to set the
template can name another one, and the next Run would receive the owner's
credentials in it. So web delivers credentials only into an image the operator
pins by digest, with `--run-credential-worker-image=YOUR_REGISTRY/review-worker@sha256:YOUR_DIGEST`
(chart value `web.runCredentialWorkerImages`, repeatable). The Run's snapshotted
result producer must declare exactly `rootfs_uri: docker:///<pin>`, with no
`image:` artifact, `image_resource` or sidecar. Tag-only references are refused.
**With no pin configured, every credential handoff is refused**; submission then
reports an unacknowledged delivery and the Run receives no credentials. The pin
covers the image, not the task script: a member who can set the template can
still change what that image runs, so restrict who holds that role on the
review team. The pin is per image, not per template: the
[implement template](../implement/README.md) runs the same image and is admitted
by the same pin ([ADR-0007](../../docs/adr/0007-credential-pin-per-image.md)).
The ATC fills `run_id` per Run.
The worker stages a complete report below the output mount, then the task moves
its two validated files into the named result before successful completion.

Intake additionally requires `web.runInputSigningKeySecret`, naming a separate
web-only Secret with `input.key` containing exactly 32 random raw bytes. This
service key signs input grants; it is unrelated to Codex credentials and must
not be shared with node keys. Both Hangar facets and `hangarOutput.webEnabled`
must be configured: every Run, a review's included, is admitted only while
the Hangar output plane is in service. Run
admission is available to authorized callers of runnable templates.

## Checking a Run

After logging in with `fly`, any new local process can read a Run:

```sh
jb review status --target YOUR_TARGET --team YOUR_TEAM --template review --run 1
```

The JSON response includes its durable identity and status. Authorized team members also receive ordered capture progress, including selection, sealing and disposition, after payload cleanup. An authorized caller
also receives the immutable `terminal` observation once published, including the
result references and version. Pending Runs have no terminal observation. This
continues working after disposable build data is reclaimed. It does not download
the report files. Status uses platform credentials only; it needs no Codex auth.

To expose `review_submit`, `review_status` and `review_result` to an MCP client, configure a stdio server with command
`jb` and arguments `review mcp --target YOUR_TARGET --team YOUR_TEAM --template
review --auth-file /owner/selected/auth.json`. The client must start it under the user with that saved platform login.
For clients accepting the common JSON server configuration:

```json
{
  "mcpServers": {
    "jetbridge-review": {
      "command": "jb",
      "args": ["review", "mcp", "--target", "YOUR_TARGET", "--team", "YOUR_TEAM", "--template", "review", "--auth-file", "/owner/selected/auth.json"]
    }
  }
}
```

Call `review_status` with `{"run": 1}`. Its output schema describes a compact Run
observation and the same terminal result bindings. Closing the local MCP process
does not change the Run. The server selects its target, team and template at
startup; tool arguments cannot replace its platform credentials. Only the local auth file path is part of startup configuration; its contents never enter tool arguments. Omit `--auth-file` to expose status/result access without allowing submission. Call `review_result` with `{"run": 1}` to retrieve the
schema-validated report, including typed findings and provenance. Call `review_submit` with `{"input":"/path/to/change","receipt":"/path/to/request.json"}`. The same stdio configuration works for Codex, Claude and other MCP clients.

`jb mcp --target YOUR_TARGET --team YOUR_TEAM --review-template review
--implement-template implement --auth-file /owner/selected/auth.json` is one
server that serves these tools unchanged beside the implement workload's
`implement_*` tools (see the [implement README](../implement/README.md#local-mcp)).
`review mcp` stays the same server with only the review tools, so existing
configurations keep working.

Retrieve the same report from a fresh human CLI process:

```sh
jb review result --target YOUR_TARGET --team YOUR_TEAM --run 1
jb review result --target YOUR_TARGET --team YOUR_TEAM --run 1 --format markdown
```

The default result name is `findings`; `--result NAME` (or the MCP `result`
argument) selects another named result containing `review.json`. The client
verifies the canonical archive against the immutable Run binding, validates the
report schema and checks its Run identity before returning anything. Pending,
failed, unauthorized or missing results are explicit errors.

Operators enable downloads by setting `hangarOutput.readControlURL` to an HTTPS
web API address reachable from output daemons. The server certificate must be
trusted by the system or output-daemon TLS CA. The node verifies the read
warrant the web minted over the reader's claim; it holds bucket access, while
the web API serves only verified copies. A result stays readable while its claim
is live; there is no key generation to rotate past.

Build the local command:

```sh
go build -o /tmp/jb ./cmd/jb
/tmp/jb review capture --repo /path/to/repo --base origin/main --head HEAD \
  --plan /path/to/plan.md --output /path/outside/repo/change
```

The plan is optional. The repository must be clean, including untracked files;
ignored files are not captured. Base and head resolve once to immutable commits.
The capture contains `manifest.json`, `change.diff`, both complete trees under
`base/` and `head/`, and optional `plan.md`. It reads raw Git objects, so export
attributes, executable bits, filters and hooks cannot alter or execute the input.
Symlinks are stored as inert target text; the manifest preserves their Git mode.
Submodules and LFS pointers are explicitly unsupported. Limits are 16 MiB per
source/plan file and 256 MiB for the input tree including the diff. Oversized input
fails capture rather than being silently truncated.

Submission packages this capture under `bundle/` in the Run input. The template
reads `source/bundle`, keeping Hangar's materialization receipt outside the sealed
review inventory. Local capture and worker paths remain unchanged.

## Landing a reviewed change

`jb review land` reviews a committed change and, if the report passes a
severity floor, pushes exactly the reviewed commit to `core` on the
repository's `origin`:

```sh
jb review land --target YOUR_TARGET --auth-file /owner/selected/auth.json \
  [--team TEAM] [--template review] [--repo .] [--head HEAD] \
  [--block-at medium] [--state DIR] [--timeout 40m]
```

It runs these steps in order:

1. Fetch `refs/heads/core` from `origin`. That commit is the base; there is no
   `--base`. A head that is the base, or does not descend from it, is refused
   before review.
2. Capture `base..head` into `--state` (default `jb/land` under the user cache
   directory, such as `~/.cache` on Linux or `~/Library/Caches` on macOS), one
   directory per base/head pair holding `bundle/` and the invocation receipt
   `receipt.json`. The state directory must be outside the repository, and, as
   for `capture`, the whole worktree must be clean even when `--head` is not
   `HEAD`.
3. Submit the bundle through the same Run client as `submit` and
   `review_submit`, then poll the Run until it is no longer running.
4. Fetch the `findings` result and check its provenance against the local
   bundle, as `render` does. A report for any other input is refused.
5. Apply `--block-at` (`low`, `medium`, `high` or `blocker`). An `incomplete`
   review always refuses. Otherwise, any finding at or above the floor refuses,
   and findings below it are tolerated.
6. Push `<head_commit>:refs/heads/core` to `origin` with
   `--force-with-lease=refs/heads/core:<base_commit>`. The receiving repository
   applies the update only if `core` still names the reviewed base, so a `core`
   that moved on, was rolled back or was deleted during the review is refused
   (rebase and run `land` again, which starts a new review), and the check is
   made where the push lands even if `origin` pushes to a different URL than it
   fetches from. Since the head descends from the base, the update is always a
   fast-forward. No tags or submodules are pushed.

Running `land` again for the same base and head with the same `--state` resumes
rather than starting over: it reuses the saved bundle and invocation receipt, so
a landing stopped by `--timeout`, an interrupt or a lost connection picks up the
same Run, and a refused one can be re-evaluated at another `--block-at` without
a second review. Delete the pair's directory to review it afresh. The push
pushes the commits resolved locally, never ones the report names, and once it
starts, `--timeout` and an interrupt no longer stop it (it has its own
two-minute bound). Immediately before pushing, a landing whose review passed
writes `passed.json` into the pair's directory, naming the base, head, bundle
digest and Run number. If `core` already names the head and that pair's marker
matches its verified bundle, a rerun reports `landed` rather than "nothing to
land". A pair without the marker (never submitted, its Run failed, or refused)
still reports "nothing to land", whoever moved `core`.

Fetch and push inherit your environment, so they use your own git credentials
for `origin`, but not a caller's `GIT_DIR`/`GIT_WORK_TREE` selection. Nothing in
the cluster gains push access. The command prints one JSON line: `landed` (exit
0) or `refused` (exit 1) with `reason`, `run_number`, `base_commit`,
`head_commit`, `verdict` and the `blocking` finding IDs. A failure after
submission (exit 1) prints the same line with an empty `outcome`, the
`run_number` to inspect with `status` and `result`, and the error in `message`;
a failure before submission prints only the error. The gate is a tool, not a
policy the remote enforces: anyone with push rights can still push by hand. The
pass/fail rule is `review.Evaluate`, a pure function over the report;
`verdict()` and the `review/v1` schema are unchanged.

## Running one review

[`codex-version`](../session/codex-version) and
[`codex-checksums.txt`](../session/codex-checksums.txt) pin the supported Codex
release for every worker mode; the provider session in `agent/session` checks the
pin on each run. The Dockerfile verifies the release archive and uses immutable base-image digests.
The worker requires an explicit model; it does not choose billing or another model.

```sh
docker build -f deploy/Dockerfile.review-worker -t jb-review-worker:dev .
mkdir -p /path/to/review-results
docker run --rm -i --read-only \
  --user "$(id -u):$(id -g)" \
  --tmpfs /dev/shm:rw,nosuid,nodev,noexec,size=256m \
  --mount type=bind,src=/path/outside/repo/change,dst=/input,readonly \
  --mount type=bind,src=/path/to/review-results,dst=/output \
  jb-review-worker:dev \
  --input /input --output /output/review --model YOUR_CODEX_MODEL \
  --auth-stdin --timeout 30m < /owner/selected/auth.json
```

A task that receives the credential as a param, as the landing queue's review
gate (`deploy/landing-gate-review-template.yml`) receives `((codex-auth))`,
writes it to an owner-only (0600) file on `/dev/shm` and passes
`--auth-file /dev/shm/<name>`. The worker refuses a relative path, a link, a
file anyone else can read and a file off a tmpfs, removes the file as soon as
it holds it open, and prints nothing of it. Exactly one of `--auth-stdin`,
`--auth-socket` and `--auth-file` is given. Codex may refresh the tokens during
the session and cannot write them back, so a stored copy goes stale as the
refresh token rotates: refresh it from a logged-in `~/.codex/auth.json`.

`jb-review-worker verdict --report review.json --block-at high` applies a
severity floor to a published report and answers in its exit status: 1 when a
finding is at or above the floor (complete review or not), listing each one
(id, severity, title, location); 0 when the review is complete and none is;
and 3, no verdict, when the review is incomplete with nothing at the floor or
the report or a flag cannot be used. Only 1 is a failed review: the landing
queue's review gate rejects a candidate on it alone, and turns no verdict into
an errored Run, which the queue retries once and then pauses on.

The private-fixture subscription smoke passes with Codex 0.153.1 and `gpt-6-astra`.
The owner accepted this deployment's account-auth risks on 2026-09-16, resolving
**AUTH-1** for reviewing JetBridge on controlled private workers. This is an owner
deployment decision, not provider confirmation: the
[advanced account-auth CI guide](https://learn.chatgpt.com/docs/auth/ci-cd-auth)
excludes public/open-source repositories from its persistent-auth workflow. The
general [headless authentication guide](https://learn.chatgpt.com/docs/auth)
documents cache copying. This implementation instead discards all session auth,
including refreshes, when the run ends; it provides no durable auth renewal.
The deterministic test suite uses synthetic credentials and makes no real model
calls. A successful test with those fixtures does not establish live account
eligibility or subscription behavior on the platform.

Credentials travel on stdin separately from the input. Each invocation creates a
private mode-0700 home on tmpfs, with a mode-0600 auth file. The worker forces
ChatGPT auth, rejects API-key auth files, and gives the child a clean environment.
It does not inherit local Codex configuration, repository hooks, MCP connections,
API keys, or the caller's home. Refreshed files stay in that same temporary home.
The source file on the owner's machine is never modified.

Success, error, cancellation and timeout all remove the runtime before publication.
The timeout includes an abandoned credential stream. A disposable container is
required so abrupt process/container loss also destroys the tmpfs; **a bare process
using a shared host `/dev/shm` does not provide that guarantee**. Remote handoff
installs a bounded Pod deadline before sending credentials. C12 removes the
unrun disposable-kubelet checks for read-only input, kubelet deadline enforcement,
credential removal after a killed worker or node runtime loss, and installed
CLI/MCP completion. Local credential tests remain, but do not prove those physical
properties. The live review/implement workload tests skip when capture/results
are disabled and do not replace these checks. Do not bind a host credential
directory or persist this runtime in a Secret, volume or artifact.
There is no credential recovery, cross-run reuse or write-back. If a later local
copy is stale, reauthenticate and submit a new review.

The foreground worker exits with its container; use `jb review submit` to run it as a platform Run. Its result survives in `/path/to/review-results/review`.

For integration with an already-started worker, `--auth-socket /runtime/auth.sock
--run-id RUN_ID` replaces `--auth-stdin`. `/runtime` must be that container's
private mode-0700 tmpfs runtime directory, also supplied as `--runtime-dir`.
The in-container helper `jb-review-worker auth-handoff --socket
/runtime/auth.sock --run-id RUN_ID` consumes auth on stdin and returns a small
`ready` response only after the worker has staged it and verified its installed
Codex version. The helper may then disconnect. This acknowledges staging, not
successful provider authentication or a completed review.

The socket accepts one connection and disappears when that connection is
accepted. Wrong Run identity or an interrupted handoff consumes the attempt;
there is no reseeding. `--handoff-timeout` defaults to two minutes and the worker's
overall timeout still bounds the session. The transport does not authorize a
remote caller: the platform endpoint verifies the original invocation owner,
current roles, Run and the node-acknowledged execution/Pod before claiming a single handoff.

A step Job's pod cannot be exec'd into, so on the web's `job` step runtime,
where every producer of a Run runs as a step Job, there is no helper to run.
There the runtime gives the task's container
`JETBRIDGE_RUN_CREDENTIAL_URL` and `JETBRIDGE_STEP_TOKEN_FILE`. A worker
started with the same `--auth-socket` command line that finds them pulls the
credential instead of listening: it asks that URL, presenting the pod's step
token, until the web offers it, stages it, verifies its installed Codex
version, and acknowledges. It opens the session only if the web answers that
the pod was still the Run's pod; on any other answer it destroys what it
staged and exits. `--handoff-timeout` bounds the wait for the credential, and
the error names what the web last said. The template is the same for both
runtimes. **A worker image built before the pull never asks**: in a step
Job's pod the web refuses the handoff after 30 seconds, before the Run's
one-use claim is spent, and it is refused again until the pinned image has
the pull, so a deployment on the `job` step runtime pins such an image.

Before it claims the Run's one delivery, under either runtime, the web looks
at the worker's pod. If the worker is not there to receive, the handoff is
refused with nothing claimed, the client says so, and the same command makes
it again.

The pull's route is the web's step channel. With an https step envelope URL,
which is what the chart renders, the runtime also gives the container
`JETBRIDGE_STEP_CA_FILE`, the web's trust anchor, and the worker tells its
step token, and takes a credential, only to and from a web that anchor
vouches for; a certificate it does not accept fails the handoff within
`--handoff-timeout`, naming it
([ADR-0019](../../docs/adr/0019-the-step-channel-is-the-webs-own-tls-listener.md)).
A web started with a plain-HTTP step envelope URL sets no such file: there
the credential and the pod's step token cross the pod network in clear, and
whatever can answer in the web's place can hand the worker a credential of
its own and tell it ready
([ADR-0017](../../docs/adr/0017-a-step-jobs-producer-pulls-its-run-credential.md)).

## Inspection and findings

The default operator profile is `review-profile.md`; `--profile` can select another
operator-controlled criteria file. Codex runs in an empty control directory with
shell/unified execution, web access, apps, plugins and subagents disabled. Its
private stdio MCP server exposes only `list`, `read` and literal `search` over the
verified input inventory. Submitted paths never grant access to the credential
home. The event checker rejects command execution, edits, other MCP servers and
unknown tool kinds; raw provider stdout/stderr is not published or logged.

The output schema is derived from `$defs.assessment` in `review.schema.json`, the
single production declaration. The model supplies only that assessment. The
harness stamps provenance, derives the verdict and replaces provisional IDs once
with `f-001`, `f-002`, etc. A finding must name an inspected changed file, an
existing base/head side and valid text line bounds. Deleted files can point to the
base. Findings are not proof that code ran; the report always states non-execution.

Both `review.json` and `review.md` are published together after validation. Existing
reports cannot be overwritten. No output, schema failure, policy violation or
provider error yields an authoritative report. Partial or missing declared file
coverage yields `incomplete`; otherwise the verdict is `findings` or `no_findings`.
Findings do not make the worker fail. `run_id` is null for local reviews; the installed template supplies its durable identity using `--run-id`.

```sh
/tmp/jb review render --input /path/outside/repo/change \
  --report /path/to/review-results/review/review.json
/tmp/jb review schema
```

The input digest binds the complete canonical manifest and its file/diff/plan
digests. It detects changes against the captured input; it does not independently
authenticate the submitter. Durable ownership and authorization belong to the
Run admission service.

## Validation

Behavioral coverage lives in the existing JetBridge Brine adapter. Build that
adapter before running it, using the Brine CLI/engine revision pinned by its
module and CI image. From `atc/worker/jetbridge/brine`:

```sh
go build -o .build/brine-adapter-jetbridge ./cmd/brine-adapter-jetbridge
brine run features/review-artifacts.feature --mode sync
brine run features/review-worker.feature --mode sync
```

Worker scenarios require Linux tmpfs. On macOS, run the artifact feature only;
it includes the portable stdio scenarios. The CI Brine job discovers both files.
The scenarios use compiled production commands, real Git repositories, real
stdio pipes and real credential cleanup. Only the model process is substituted,
with deterministic assessment/event output and synthetic auth. Run, database
and HTTP operations use their actual implementations. API-only scenarios supply
Pod status explicitly; they do not establish kubelet behavior.

Low-level schema, containment and protocol checks remain in Go:

```sh
go test ./agent/review ./cmd/jb ./cmd/jb-review-worker
go test -count=1 -run TestAgentic .
go vet ./agent/review ./cmd/jb ./cmd/jb-review-worker
```

Named input routing is declared on a template task as `run_inputs: [{name: change, input: source}]` beside its stable `task_id`. Routes require inline task inputs and literal relative mount paths, with no overlapping writable mounts or `input_mapping` for that slot. Validation, durable binding and worker delivery are implemented. Authenticated upload admission publishes through the node and issues a short-lived source grant only after acquiring a temporary claim. Expiry releases that claim; admitted Runs retain their own claims. Shared submission uses this upload and admission path.

The input API is `POST /api/v1/teams/:team/pipelines/:template/run-inputs/:name`,
with a tar body and the caller's platform login. It returns a typed source grant;
the bearer is transient and the Run retains only the immutable source identity.
It requires the Hangar output plane in service and the web-only `--run-input-signing-key` file (exactly 32 raw bytes). This service key
must differ from both the Hangar key and the artifact resolve key. It is unrelated to
the user's Codex credentials. Missing setup refuses intake. The route checks
the upload-specific team role before reading and at each publication boundary.

Versioned admission is `POST /api/v2/teams/:team/pipelines/:template/runs` with
`invocation_key`, optional `vars`, and named `inputs`. The shared client provides
`UploadInput` and `CreateRun`. Keep the same invocation key after an uncertain
response: new admission returns 201, exact replay returns 200, and changed
intent returns 409. An admitted source may be replayed without its bearer. The
server repeats authorization on admission and replay. New input intake and
credential delivery require Hangar in service; replay does not.
Submission follows admission with `POST /api/v2/teams/:team/pipelines/:template/runs/:number/credentials/findings`. The corresponding GET returns only delivery state; claimed/ready replay cannot resend credentials.
