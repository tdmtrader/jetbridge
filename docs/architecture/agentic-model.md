# Agentic: relationships and invariants

Vocabulary: [`atc/agent/CONTEXT.md`](../../atc/agent/CONTEXT.md).

## Position

```
MCP client ──▶ MCP surface ──▶ wrapped API ──▶ Core
Build step ──▶ Composition ──▶ Run admission port ──▶ Core
jb / MCP tool ──▶ Run client ──▶ public API (admit, input upload, credential handoff, result read) ──▶ Core
```

The Run client verifies a published result with Hangar's canonicalization;
that is the context's only Hangar import.

Core never imports this context. Its packages may import only a pinned
list of core packages, and only the web composition root may import them.
Removing the context leaves core compiling once the composition root's three
touches are cut: `atc/atccmd/child_run_admitter.go`, the MCP mount in
`atc/atccmd/mcp.go`, and `validateMCPDisabledOperations` in
`atc/atccmd/run_flags.go`.

## MCP authorization

```
User ──consents──▶ MCP grant ──restricts──▶ Principal ──▶ Operation
```

- An **MCP grant** binds a client, an identity, a resource and a set of
  scopes, with idle and absolute expiry and revocation. It restricts the
  identity's team permissions and never adds a role.
- A **scope** is required by an operation and carried by a grant; an
  operation with a scope the grant lacks is refused as insufficient scope,
  after which ordinary team and role authorization still applies.
- **Account eligibility** proves only that an account could never be
  authorized. It authorizes nothing.
- A **disabled operation** is refused for every caller regardless of grant.

## Composition

```
Build ─ step ──▶ Composition call ──1:n──▶ Composition iteration ──▶ Child run
                 (build id, plan id)        (ordinal)                (pipeline run)
```

- A **composition call** is identified by build id and plan id alone; an
  iteration of it by those and its ordinal. The
  identity is derived, never minted, and is deliberately not a digest of
  the inputs: keying on inputs would move the key on pod eviction and admit
  one invocation twice.
- The identity is the contract key core's versioned admission scopes and
  replays on (the build's team and calling pipeline are the principal
  scope), so the port alone decides whether an admission creates a run or
  is a **replay**. The call and iteration rows are written after it
  decides, in the same transaction, and follow its decision.
- The **input digest** is recorded on first admission and verified on every
  replay. A mismatch is refused; it is never part of the key.
- A **composition iteration** records which child run an admission
  produced. A call's first is ordinal 1. A waited step whose child run was
  interrupted asks for the call again as its next readmission (ADR-0017):
  that is ordinal n+1, under the contract key of the call with `.again.<n>`
  appended, admitted only when ordinal n is recorded and the digest
  presented is the call's. The step asks only after it has observed the run
  before it terminal, so one child of a call runs at a time, and at most
  three iterations exist.
  Under `attempts:` each attempt is a call of its own, but the two
  readmissions are the step's, counted across its attempts and for that
  step alone, whatever template its siblings run; and a child run
  that says a lost run of it may be alive ends the attempts, whatever its
  status.
  A step that would admit no further run asks for the existing run only
  (`Request.ExistingOnly`): the next iteration if it is recorded, `Absent`
  if not, and nothing is admitted. The budget limits admission, never
  re-attachment.
  One child of a step runs at a time across its attempts too: a call names
  the calls of the earlier attempts (`Request.After`), and no run is
  admitted for it while the last run of one of them has not ended, or
  beside one that ended saying a lost run of it may be alive. The service
  answers with that run (`Result.Earlier`) and admits nothing; a call that
  already has its run re-attaches regardless.
  An attempt that a later one has followed is over: a call also names the
  calls of the later attempts (`Request.Before`), and once one of them has a
  run the service admits nothing for the earlier call that it does not
  already have (`Result.Superseded`). A plan run again from the top by a web
  that restarted re-attaches the earlier attempt and starts nothing beside
  the later attempt's run.
  The service also answers, for a build, the last run of each call it made
  (`Service.RunsOfBuild`). The engine asks it as a build finishes, to wait
  for the child runs that were asked to stop whatever the plan reached this
  time.

## Invariants the store enforces

- One call per (build, plan). No status column, and the unique key is not
  a dedupe: core's invocation record is the only one.
- An iteration names an existing run; ordinals are positive; one row per
  (call, ordinal).
- Every foreign key cascades on delete and never restricts, so this context
  can never veto a core delete. "Exactly one iteration names this run" is
  therefore an invariant over admission, not over the run's whole life.
