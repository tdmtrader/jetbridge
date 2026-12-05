---
status: accepted
date: 2026-12-04
---

# Under the job step runtime a Run's credential is pulled by its producer

A Run credential handoff delivers the owner's credential to one result
producer after its command has started. On the `exec` step runtime the web
execs a helper into the producer's pause pod and writes the credential to the
helper's stdin; the helper passes it to the worker over a socket in the pod's
private tmpfs. A step Job's pod has no exec: the `job` step runtime exists so
the web's Role needs no `pods/exec`. There the producer asks for the
credential instead.

The worker, started with the same `--auth-socket` command line, finds
`JETBRIDGE_RUN_CREDENTIAL_URL` in its environment and polls that URL with the
pod's step token, the projected ServiceAccount token the launcher fetches the
step envelope with. The web authenticates the pod as the step envelope route
does (a TokenReview, then the pod read by name and matched by UID) and serves
only an exact execution's step Job pod. The delivery, running in the web that
took the owner's request, binds to the Run's retained start exactly as the
exec transport does (the node by UID, the node's ledger holding the execution
as executing under that start, the pod by UID and owner, main running and
never restarted), waits for that pod to ask, holds the pod to the session
lifetime as its `activeDeadlineSeconds`, and only then offers the credential
to the pod's next poll. The worker stages it, checks its provider and
acknowledges; the web checks the pod again, and the answer to the
acknowledgement is that verdict. Readiness is recorded for the Run only on
it, and a worker told anything else destroys what it staged.

The transport is chosen per start, from the start's process identity, not
from the web's flag: a pause pod started before a switch to `job` is still
handed its credential by exec, and a web without the side a start needs
refuses by name. The exec transport is unchanged.

## What this gives up

**The credential and the step token cross the pod network in clear.** The
route is derived from the step envelope URL, which the chart sets to the
web's in-cluster Service over plain HTTP. Exec carried the credential over
TLS to the API server and from there to the kubelet. This is a
confidentiality regression against anything that can read traffic between a
step pod and the web inside the cluster, and it is accepted for now: a
resource command's request, with its interpolated source and params, already
crosses the same way under `job`. The follow-up is an https step envelope
URL: the launcher has a `--ca-file` the runtime never passes, and the worker
reads an optional `JETBRIDGE_STEP_CA_FILE`, so neither needs a new build.

**The meeting place is one web process's memory.** The owner's request lands
on one web replica, which holds the offer; the producer's requests are
balanced across all of them. The worker opens a connection per request so
each is balanced afresh, a poll that finds nothing is held about two seconds,
and with R replicas each try reaches the holder with probability 1/R. The
delivery waits 30 seconds for a first poll, then a minute for the pod to take
and acknowledge the offer, and the acknowledgement is repeated for 20
seconds against replicas that answer that they know no such delivery. With
two or three replicas a miss is improbable; it is never impossible, and it
grows with R. A web that restarts mid-delivery loses the offer. Either way
the handoff fails and says so, the one-use claim is spent, as it is by any
failed delivery, and the owner submits again. Nothing is delivered to the
wrong pod and nothing hangs. A shared store would remove the probability by
putting the credential in a database or a Kubernetes object, which the
handoff has never done.

## Considered and rejected

- **The launcher fetches the credential with the step envelope.** It would
  put an agentic wire protocol, and the owner's credential, into the
  runtime's PID 1, which runs every step and knows nothing of Runs; and the
  envelope is fetched before the command starts, whereas the owner's handoff
  arrives after, bound to a start the node has recorded.
- **The node's artifact daemon relays it.** The daemon would hold owners'
  credentials and need `tokenreviews`, on every node, to serve one pod.
- **Exec for the credential only.** It keeps `pods/exec` in the Role, which
  is what the `job` step runtime removes.

## Consequences

- A worker image built before this pull cannot receive a credential in a
  step Job's pod: it listens on its socket and never asks. The delivery
  fails within 30 seconds naming that, nothing is patched or offered, and
  the claim is spent. A deployment that runs Run producers as step Jobs
  pins a worker image that has the pull.
- One image and one template serve both runtimes. Nothing in a template
  says which transport is used.
- The session lifetime is still the pod's `activeDeadlineSeconds`, installed
  before a byte is offered. The delivery waits for the pod's first poll
  before installing it: a step Job's start gate refuses a pod that already
  has a deadline, and a pod that polls has passed that gate.
- The web's Role, NetworkPolicy and flags are unchanged: a step Job's pod
  already reaches the web and the web already creates TokenReviews and
  patches pods.
- The rendezvous is closed when the web is told to stop, which answers every
  request waiting in it and zeroes what it holds.
- ADR-0007's helper path and socket are now the exec transport's alone.
