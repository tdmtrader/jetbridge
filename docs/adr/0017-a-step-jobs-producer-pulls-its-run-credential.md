---
status: accepted
date: 2026-12-04
amended-by: ADR-0019 (the step channel is the web's own TLS listener; closes the plain-HTTP limit under "What this gives up" for a web whose step envelope URL is https)
---

# Under the job step runtime a Run's credential is pulled by its producer

A Run credential handoff delivers the owner's credential to one result
producer after its command has started. On the `exec` step runtime the web
execs a helper into the producer's pause pod and writes the credential to the
helper's stdin; the helper passes it to the worker over a socket in the pod's
private tmpfs. A step Job's pod has no exec: the `job` step runtime exists so
the web's Role needs no `pods/exec`. There the producer asks for the
credential instead.

A worker started with the same `--auth-socket` command line that finds
`JETBRIDGE_RUN_CREDENTIAL_URL` in its environment polls that URL with the
pod's step token, the projected ServiceAccount token the launcher fetches the
step envelope with. The web authenticates the pod as the step envelope route
does (a TokenReview, then the pod read by name and matched by UID) and serves
only an exact execution's step Job pod. The delivery, running in the web that
took the owner's request, binds to the Run's retained start exactly as the
exec transport does (the node by UID, the node's ledger holding the execution
as executing under that start, the pod by UID and owner, main running and
never restarted), waits for that pod to ask, judges the ledger and the pod
again, holds the pod to the session lifetime as its `activeDeadlineSeconds`,
and only then offers the credential to the pod's next poll. The worker stages
it, checks its provider and acknowledges; the web checks the pod again, and
the answer to the acknowledgement is that verdict. Readiness is recorded for
the Run only on it, and a worker told anything else destroys what it staged.

Under `job` every producer of a Run runs as a step Job
([ADR-0018](0018-under-the-job-step-runtime-an-exact-execution-is-a-step-job.md)),
and the runtime names that URL, and the file holding the step token, in an
exact task's main container where it builds the step Job. A Run's task
with a param of either name, or of the CA file's, is refused on either step
runtime: the command reads what the runtime set, and on `exec` a template
cannot turn a pinned worker to the pull.

A web has one transport, its step runtime's: exec under `exec`, the pull
under `job`, where it holds no exec transport at all. The delivery still
reads the start's process identity, and a start the other step runtime made
(a pause pod met by a web on `job` after a runtime switch, or a step Job met
by a web on `exec`) is refused by name, never tried the other way. The exec
transport itself is unchanged.

## The look before the claim

A Run's claim on its handoff is one-use, and a delivery that fails is never
retried. A pulled delivery has a way to fail that exec's did not, and that
is nobody's fault: the pod is alive and is not asking this web. So the
handoff, under either transport, looks at its producer before it commits the
claim and before it reads the credential. The look only reads: the node's
ledger (the stored start is inspected, not replayed), the pod, and for the
pull the rendezvous, where it waits up to 30 seconds for the pod to ask. A
producer that fails it costs nothing. The owner is answered 409, the web logs
`run-credential-not-ready` with the reason, the session is still available
and the same command makes the handoff again.

The look decides nothing else. It runs only after the caller is authorized
as the Run's owner for an available session, so it tells nobody about a Run
that is not theirs. The second authorization and the claim still commit
together after the upload is read, and the delivery makes every one of the
look's checks again itself. What the look does change is that an owner may
now ask more than once: each handoff that is refused before its claim costs
the web a ledger read, a pod read and, for the pull, a wait of up to 30
seconds.

## What this gives up

> **Amended 2026-12-05 by
> [ADR-0019](0019-the-step-channel-is-the-webs-own-tls-listener.md).** The
> follow-up this section ends on is built: a web whose step envelope URL is
> https serves these routes on a TLS listener of its own and
> gives every step pod the trust anchor to verify it against, which closes
> the reading, the replay and the substitution described below. The chart
> renders such a URL, so the section below no longer describes a chart
> deployment. It still describes a web started with a plain-HTTP step
> envelope URL, which is accepted for now and which the chart no longer
> renders.

**The credential and the step token cross the pod network over plain
HTTP.** The route is derived from the step envelope URL, which the chart set
to the web's in-cluster Service over plain HTTP when this was written. Exec
carried the credential
over TLS, verified at each hop, to the API server and from there to the
kubelet. Against anything on the path between a step pod and the web inside
the cluster, plain HTTP gives up both things that gave:

- *Confidentiality.* Whatever can read that traffic reads the credential and
  the pod's step token.
- *Integrity.* The worker proves itself to the web with its token; nothing
  proves the web to the worker. Whatever can answer in the web's place can
  substitute the credential: it answers the worker's poll with a credential
  of its own and the acknowledgement with `ready`. The worker cannot tell. It
  opens a provider session under the attacker's account, and the Run's
  inputs go there. The web never recorded readiness for that Run, so the
  owner sees a handoff that did not complete, but the worker has already
  proceeded.
- *The step token is replayable.* It is a bearer token, the kubelet keeps
  rotating it into the pod, and each one read off the wire is good until it
  expires. For as long as the pod lives, whoever reads them can ask the web
  as that pod: for its Run's credential, which the web then hands to them.

Nothing in this protocol binds an answer to the web, and no mitigation short
of authenticating the web is offered here. It is accepted for now on one
ground: a resource command's request, with its interpolated source and
params, already crosses the same way under `job`, in clear and unauthenticated.
The follow-up is an https step envelope URL verified against a CA the pod is
given: the worker then speaks only to the web, which closes the substitution,
and the token and the credential are no longer readable off the path, which
closes the reading and the replay. The launcher has a `--ca-file` the runtime
never passes, and the worker reads an optional `JETBRIDGE_STEP_CA_FILE`, so
neither needs a new build.

**The meeting place is one web process's memory.** The owner's request lands
on one web replica, which holds the offer; the producer's requests are
balanced across all of them. The worker opens a connection per request so
each is balanced afresh, a poll that finds nothing is held about two seconds,
and with R replicas each try reaches the holder with probability 1/R. The
look before the claim waits 30 seconds for a poll to reach this replica; the
delivery then gives the pod a minute to take and acknowledge the offer, and
the acknowledgement is repeated for 20 seconds against replicas that answer
that they know no such delivery. With two or three replicas a miss is
improbable; it is never impossible, and it grows with R. A miss at the first
stage, where no poll reached the holder in time, is found before the claim:
nothing is spent and the same command tries again. A miss after the claim
(an acknowledgement that never reached the holder, a web that restarts
mid-delivery) fails the handoff, which says so, and the claim is spent, as
it is by any failed delivery; the owner submits again. Nothing is delivered
to the wrong pod and nothing hangs. A shared store would remove the
probability by putting the credential in a database or a Kubernetes object,
which the handoff has never done.

## Considered and rejected

- **The launcher fetches the credential with the step envelope.** It would
  put an agentic wire protocol, and the owner's credential, into the
  runtime's PID 1, which runs every step and knows nothing of Runs; and the
  envelope is fetched before the command starts, whereas the owner's handoff
  arrives after, bound to a start the node has recorded.
- **The node's artifact daemon relays it.** The artifact daemon would hold owners'
  credentials and need `tokenreviews`, on every node, to serve one pod.
- **Exec for the credential only.** It keeps `pods/exec` in the Role, which
  is what the `job` step runtime removes.

## Consequences

- A worker image built before this pull cannot receive a credential in a
  step Job's pod: it listens on its socket and never asks. The handoff is
  refused within 30 seconds, before its claim, and the web's log names why;
  nothing is patched, offered or claimed. Making it again fails the same way
  for as long as the image lacks the pull. A deployment on the `job` step
  runtime pins a worker image that has it.
- One image and one template serve both runtimes. Nothing in a template
  says which transport is used.
- The session lifetime is still the pod's `activeDeadlineSeconds`, installed
  before a byte is offered. The delivery waits for the pod's first poll
  before installing it: a step Job's start gate refuses a pod that already
  has a deadline, and a pod that polls has passed that gate.
- The pull adds nothing to the web's Role: the web already creates
  TokenReviews and patches pods. It is what lets a web on `job` deliver a
  credential with no exec. When this was written it added nothing to the
  NetworkPolicy or the flags either, because it shared the step envelope's
  route on the web's own port. ADR-0019 has since given the step channel a
  port, a Service, a NetworkPolicy port and a flag
  (`--kubernetes-step-channel-bind-port`) of its own.
- The rendezvous is closed when the web is told to stop, which answers every
  request waiting in it and zeroes what it holds.
- The web's shared servers set no timeouts, and the pull's routes sit
  outside web auth. Each request holds its own connection to one minute, set before it
  looks for a token, and a connection that cannot be held to it is refused.
  The step envelope route does the same.
- ADR-0007's helper path and socket are now the exec transport's alone.
