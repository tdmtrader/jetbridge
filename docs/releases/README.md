# Release notes

`jb-X.Y.Z.md` is a release's notes. The file for the release in progress is
kept as running notes and becomes the release notes when the release is
declared.

## Adding a note

A change that deserves a note adds a file of its own, and does not edit the
notes file:

```
docs/releases/jb-X.Y.Z.d/<name-of-the-change>.md
```

```markdown
section: Authentication

- **What changed, as a sentence.** What an operator needs to know: the flag,
  the default, what breaks, whether it was exercised live.
```

`section:` names the heading of the notes file the note belongs under, at any
level (`Authentication`, `Chart`, `Verification`). A heading the notes file
does not have yet is added under `## Changes`. The rest is one or more list
items, exactly as they should read in the notes.

One file per change is the point: two changes waiting in the landing queue
that each added a line under the same heading of one file conflicted with
each other. Two new files do not.

## Declaring a release

```bash
go run ./hack/releasenotes -print docs/releases/jb-X.Y.Z.md   # read the result
go run ./hack/releasenotes docs/releases/jb-X.Y.Z.md          # fold the notes in, delete their files
```

Notes are folded in file-name order, each at the end of its section. Edit
the notes file directly for anything a note file cannot say, such as
reordering or the release's opening paragraph. `hack/releasenotes`'s tests
fold every waiting note, so a malformed one fails in CI.
