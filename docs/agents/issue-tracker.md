# Issue tracker: Linear

Work is tracked in Linear, in the **Jetbridge** project of the KoiAndClover
team (issue keys `KOI-`), not in GitHub Issues or `.scratch/`. Use the Linear
MCP tools (`list_issues`, `get_issue`, `save_issue`, `save_comment`,
`list_documents`, `save_document`). The anvil hearth at `../jetbridge-hearth`
is retired: it is a read-only archive of work up to November 2026. Read it
when an issue links to it; never write to it.

## Vocabulary

| Skill says            | Linear                                                                         |
| --------------------- | ------------------------------------------------------------------------------ |
| issue / ticket        | an **issue** in the Jetbridge project                                          |
| epic / feature        | a **milestone** of the Jetbridge project, or a parent issue with sub-issues    |
| idea, not yet scoped  | an issue in **Backlog** with no milestone                                      |
| decision record       | a comment on the issue (only if hard to reverse, surprising, a real trade-off); standing decisions are ADRs in `docs/adr/` |

`issue`, `ticket`, `milestone` and `workflow` are tracker words and must not
leak into repo code or glossaries (see `CONTEXT-MAP.md`).

## Phases

An issue moves through these phases, each a label in the team's **Phase**
label group, so an issue carries one at a time. Linear does not enforce the
order, so keep to it yourself and change the label as you go:

1. **Spec** — what and why, the done-when line, and what is out of scope.
2. **Plan** — the steps and the tests that prove them.
3. **Implementing** — the change itself (`tdd`, `diagnosing-bugs`).
4. **Review** — `code-review` against the smell baseline; the landing queue's
   review gate is separate and still applies.
5. **Reflect** — what to keep doing and what to change (`retro`).

The status (Backlog, Todo, In Progress, In Review, Done, Canceled) says
whether the issue is being worked on; the label says which phase it is in.

Keep the spec, plan and handoff as Linear documents attached to the issue,
not files in the repo: `## Spec`, `## Plan` and the latest `## Handoff`.
Record which agent and model did a phase in a comment when it starts.

## What the engineering skills may and may not do

The skills `grilling`, `domain-modeling`, `codebase-design`, `tdd`,
`diagnosing-bugs`, `code-review`, `retro` and `handoff` are used from inside
the phase that calls them.

Never invoke `to-tickets`, `to-spec`, `implement`, `implement-spec`, `triage`
or `wayfinder` without being asked: each assumes it owns the issue queue, and
Linear is that queue.

## When a skill says "publish to the issue tracker"

Do not create a GitHub issue or a `.scratch/` file. Either:

- add it to the **current issue** as a comment or in its documents, or
- if it is out of scope, create a Backlog issue in the Jetbridge project and stop.

## When a skill says "fetch the relevant ticket"

`get_issue` by key (for example `KOI-12`), then `list_comments` and the
issue's documents for its spec, plan and latest handoff.

## PRs as a request surface

Off. External PRs do not enter any queue.
