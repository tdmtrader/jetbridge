---
status: accepted
date: 2026-12-05
amends: ADR-0019 (what the pull gives up: the plain-HTTP route)
---

# The step channel is the web's own TLS listener, under a CA derived from the session signing key

Under the `job` step runtime a step Job's pod calls the web for itself: its
launcher fetches the step envelope, and a Run's result producer pulls the
Run's credential ([ADR-0019](0019-a-step-jobs-producer-pulls-its-run-credential.md)).
Those three routes are the **step channel**. They were served on the web's
plain HTTP port, so a resource command's request, the pod's step token and a
Run's credential crossed the pod network in clear, and nothing proved the web
to the pod: whatever could answer in the web's place could hand a worker a
credential of its own.

The step channel is now a TLS listener of the web's own, and a step pod
verifies it.

## The decision

**Server-authenticated TLS, not mutual.** The pod is already authenticated,
by its step token: a projected ServiceAccount token bound to the pod, which
the web verifies with a TokenReview and matches to the pod by UID. What was
missing is the other direction, and a server certificate the pod can verify
gives it.

**A listener of its own.** Under `--kubernetes-step-runtime=job` the web
listens on `--kubernetes-step-channel-bind-port` (default 8444) with its own
`http.Server`: TLS 1.3 only, HTTP/1.1 only, the three step routes and a 404
for everything else, and bounds on the handshake and headers (10s), on any
whole request (90s; the step routes hold their own connections to a minute),
on an idle connection (30s) and on the size of the headers. It drains with
the web's other servers. Under `exec` nothing listens there.

**The step routes are served nowhere else.** A web on `job` refuses to start
with a step envelope URL that is not https, and no step Job is built for one
or without a trust anchor. The web's own ports answer 404 for `/runtime/`,
saying where the routes are; left alone, those paths would fall to the web
UI, which answers any path it does not know with its page. Each route also
refuses a request that did not arrive over TLS (400, `step channel requires
TLS`) before it reads a token: the listener speaks nothing else, so that
answers only a wiring fault. With the chart's NetworkPolicy on, the rules
for step pods name the step channel's port and not 8080.

**The CA is derived from the session signing key.** Every web replica
already mounts one RSA key, the session signing key, and nothing but the web
holds it. From it the web derives, in process:

    IKM  = for each of N, E, then the primes in ascending order:
             a 4-byte big-endian length, then the integer's big-endian bytes
    seed = HKDF-SHA256(secret = IKM, salt = none,
                       info = "jetbridge step channel CA v1"), 32 bytes
    key  = Ed25519 from seed

and a certificate for that key that is the same bytes every time it is
computed: a fixed subject, a serial taken from a hash of the public key and
the host, a constant `NotBefore`, `NotAfter` 9999-12-31, `IsCA` with
`MaxPathLen` 0, key usage certificate signing only, and Ed25519's
deterministic signature. That certificate is the **step channel trust
anchor**. Every replica and every restart derives the same one, so a step
pod created by one web accepts any of them. The encoding of the key names
the key and not its file: PKCS#1 and PKCS#8, and either order of the primes,
give the same anchor.

The anchor vouches for one host. It carries a critical name constraint
permitting the host of `--kubernetes-step-envelope-url` (a DNS host excludes
every IP address; an IP host excludes every DNS name), so a certificate
issued under it for a name outside that host is not accepted. By X.509's
rule a permitted DNS name covers the names under it as well, so the anchor
would also accept a certificate for a subdomain of the host. That is
harmless here: only the web can issue under the anchor, it issues for the
host alone, and a step pod's client requires the certificate to name the
exact host it called. The CA's key depends on the session signing key alone;
the host changes only the certificate.

**The leaf is per process.** Each web process makes a random ECDSA P-256
key, kept in memory only, and issues itself a certificate for the host: 30
days, backdated an hour, replaced through `GetCertificate` once half its
life has passed. The CA key is derived again for each issue and not
retained: the web overwrites its own copies afterwards, which is best
effort (the libraries that sign make copies of their own) and protects
nothing from a reader of the process's memory, where the session signing
key stays. A
web that cannot replace its leaf serves the old one until an hour before it
expires.

**The anchor reaches the pod in its own spec.** The web stamps the anchor's
PEM into the step Job as an environment variable of the launcher init
container, `JB_STEP_CA`. The init, which is the launcher binary itself
(`jb-launcher install`, no shell), writes it to `/jb/step-ca.pem` in the
emptyDir it copies the launcher into; main mounts that read-only. The
launcher is given `--ca-file`, and an exact task is given
`JETBRIDGE_STEP_CA_FILE`, naming that file. No Kubernetes object is made, no
grant is added, both namespace layouts work the same, and the anchor cannot
change under a pod once the pod exists.

**A certificate that is not accepted ends the step at once.** The pod's
anchor does not change while it lives, so a retry would be refused the same
way. The launcher exits naming the cause (`the web's certificate was not
accepted by this pod's step channel trust anchor`), where a connection error
is retried for ten minutes. It follows no redirect, refuses `--ca-file` with
a URL that is not https, and speaks TLS 1.3 only.

**The session signing key must be given.** `concourse web` generates a
session signing key when it is given none. Such a key is one process's own,
and an anchor derived from it would be accepted by no other replica's steps
and by none after a restart. A web on `job` with a generated key refuses to
start, saying so. The chart has always
required the key (`secrets.signingKeySecret`).

## Where the tree is

The decision lands in three steps, because the chart tracks core while the
running image lags it by one pipeline run:

1. *Done.* The web served the listener under `job`, whatever the scheme of
   its step envelope URL, and logged `step-channel-listening` with the
   address, the host and the anchor's SHA-256. With an https URL it stamped
   the anchor and the pods verified. With an http URL no anchor was stamped,
   and the three routes were served on the web's plain port as well. The
   chart rendered the listener's Service (`<fullname>-web-step`, always
   ClusterIP), its container port, and 8444 beside 8080 in the NetworkPolicy
   rules that let step pods to the web.
2. *Done.* The chart sent step pods to
   `https://<fullname>-web-step.<namespace>.svc:8444`, so every step Job a
   chart deployment's web built carried the anchor and its pod verified the
   web. The plain port still served the routes, for step pods created before
   and for a web started by hand with an http URL.
3. *Done; this is the tree.* A web on `job` refuses a plain-HTTP step
   envelope URL at startup, the routes are on the step channel alone, and
   the chart's NetworkPolicy rules for step pods no longer name 8080.

`deploy/chart/MIGRATING.md` ("The step channel over TLS") has the checks an
operator makes between the steps.

## What remains

**Whoever holds the session signing key can impersonate the web to step
pods.** That is no new holder: the key already signs every web session, and
its holder can already act as any user. But it is a new use, and it means
the key's rotation now reaches steps.

**Rotation is "drain, then rotate".** A step pod holds the anchor of the key
its web had when the pod was created. After the key changes, the web's
certificate is issued under another anchor and that pod refuses it. A step
that has not yet fetched its envelope fails at once, by name. A Run's
producer that has not yet pulled its credential does not fail at once: its
worker asks again until `--handoff-timeout` and then fails the handoff,
naming the certificate. Steps already running their command are unaffected. So: drain builds
and Runs, rotate the Secret, restart the web.

**Changing the step envelope URL's host is the same kind of change.** The
anchor vouches for one host. Pods created before the host changed hold an
anchor, and a URL, for the old one.

**Web pods of two hosts are kept apart while the web rolls.** A web's
certificate names the host of the URL that web was started with, so during
a rolling update from one host to another (the first switch to the step
channel's Service, a renamed release) pods presenting either are running.
The chart labels each web pod with a hash of its step channel host and the
step channel Service selects on that label, so a step pod sent to a host is
handed only to a web pod whose certificate names it. A step created before
such a pod is Ready waits for one: no endpoints is a connection failure,
which the launcher and the producer's worker both ask again after. This
holds between two charts that both render the label. Going back to the
chart from before it, whose step channel Service selects every web pod, is
not kept apart: a step created under the newer chart can reach a reverted
pod and is refused by name, so that rollback is taken after a drain or with
the web replaced all at once.

**Ed25519 under a FIPS policy is unverified.** Whether a FIPS-restricted Go
runtime accepts Ed25519 certificate signatures in the configuration a
deployment would use has not been checked. The fallback is the same
derivation onto ECDSA P-256 with a deterministic (RFC 6979) signature for
the anchor; it is not built.

**NetworkPolicy keeps step pods from 8080 only in part.** The chart's rules
for step pods no longer name it, which returns them to what they are under
`exec`. The web's own policy still admits every caller to 8080 when
`networkPolicy.ingressFrom` is unset, and the task egress policy renders
only with `networkPolicy.taskEgressTo` and only in the release namespace.
Nothing of the step channel is served on 8080, whoever reaches it.

**Nothing here has run on a cluster.** The derivation, the listener, the
launcher and the worker's client are covered by unit tests over real TLS
connections. The live and behavioural tests compile and have not been run.

## Considered and rejected

- **A CA the operator supplies in a Secret.** One more Secret to create,
  rotate and keep in step with the web, for a channel no operator chooses
  anything about. A missing or mismatched Secret would be a new way for
  every step to fail.
- **A CA the chart generates.** Helm `lookup` returns nothing under `helm
  template`, which is how Argo renders, so a generated CA would be minted
  again on every sync and written into the manifest in clear: the reason the
  chart does not mint the session signing key either.
- **The web's existing TLS listener** (`web.tls`). Its certificate is the
  operator's, for the external name, from a CA the step pod has no reason to
  hold; it is off in deployments that terminate TLS at an ingress; and it
  serves the whole web, which step pods have no business reaching.
- **Mutual TLS.** A client certificate per step pod needs a key delivered to
  each pod and adds nothing to the step token, which already binds the
  caller to one pod.
- **The anchor in a ConfigMap.** The chart cannot render a value the web
  derives at run time, and a ConfigMap the web writes is a mutable object,
  in a namespace steps share, deciding whom every step trusts.
- **The anchor projected from a pod annotation by the downward API.**
  Annotations can be changed by anything that may patch pods, and the
  projected file follows them.
- **The artifact daemon key as the root.** Every node's daemon holds it; the
  session signing key is held by the web alone.
