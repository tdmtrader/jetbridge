package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const notesFile = `# JetBridge 9.9.9 (running notes)

## Changes

### Authentication

- **First.** Already there.

### Resources

- **Second.** Already there.

## Verification

Nothing yet.
`

func fold(t *testing.T, notes string, pending ...Note) string {
	t.Helper()
	folded, err := Fold(notes, pending)
	if err != nil {
		t.Fatal(err)
	}
	return folded
}

func TestANoteGoesToTheEndOfItsSection(t *testing.T) {
	got := fold(t, notesFile,
		Note{Section: "Authentication", Body: "- **Third.** New."},
		Note{Section: "Authentication", Body: "- **Fourth.** New.\n  - With a child."},
	)
	want := strings.Replace(notesFile,
		"- **First.** Already there.\n",
		"- **First.** Already there.\n- **Third.** New.\n- **Fourth.** New.\n  - With a child.\n", 1)
	if got != want {
		t.Fatalf("folded notes:\n%s\nwant:\n%s", got, want)
	}
}

func TestANoteFindsAHeadingAtAnyLevel(t *testing.T) {
	got := fold(t, notesFile, Note{Section: "Verification", Body: "- **Proved.** Live."})
	if !strings.HasSuffix(got, "Nothing yet.\n- **Proved.** Live.\n") {
		t.Fatalf("the note is not at the end of the ## section:\n%s", got)
	}
}

func TestANewSectionIsAddedLastUnderChanges(t *testing.T) {
	got := fold(t, notesFile,
		Note{Section: "Chart", Body: "- **Fifth.** New."},
		Note{Section: "Chart", Body: "- **Sixth.** New."},
	)
	want := strings.Replace(notesFile,
		"- **Second.** Already there.\n",
		"- **Second.** Already there.\n\n### Chart\n\n- **Fifth.** New.\n- **Sixth.** New.\n", 1)
	if got != want {
		t.Fatalf("folded notes:\n%s\nwant:\n%s", got, want)
	}
}

func TestFoldingNothingChangesNothing(t *testing.T) {
	if got := fold(t, notesFile); got != notesFile {
		t.Fatalf("folded notes:\n%s", got)
	}
}

func TestAMalformedNoteIsRefused(t *testing.T) {
	for name, raw := range map[string]string{
		"no section":    "- **A change.** Text.\n",
		"empty section": "section:\n\n- **A change.** Text.\n",
		"prose body":    "section: Chart\n\nA change. Text.\n",
		"no body":       "section: Chart\n",
	} {
		if _, err := ParseNote("some-change.md", raw); err == nil {
			t.Errorf("%s: parsed without error", name)
		} else if !strings.Contains(err.Error(), "some-change.md") {
			t.Errorf("%s: the error does not name the file: %v", name, err)
		}
	}
}

func TestFoldingWritesTheNotesAndRemovesTheirFiles(t *testing.T) {
	dir := t.TempDir()
	notesPath := filepath.Join(dir, "jb-9.9.9.md")
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(notesPath, notesFile)
	write(filepath.Join(PendingDir(notesPath), "b-change.md"), "section: Resources\n\n- **B.** New.\n")
	write(filepath.Join(PendingDir(notesPath), "a-change.md"), "section: Resources\n\n- **A.** New.\n")

	if err := run(notesPath, false); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(notesPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "- **Second.** Already there.\n- **A.** New.\n- **B.** New.\n") {
		t.Fatalf("the notes were not folded in name order:\n%s", got)
	}
	left, err := filepath.Glob(filepath.Join(PendingDir(notesPath), "*.md"))
	if err != nil || len(left) != 0 {
		t.Fatalf("note files left behind: %v (%v)", left, err)
	}
}

// Every note waiting in the tree must fold into its release's notes file, so
// a malformed one fails here and not on the day of the release.
func TestEveryPendingNoteInTheTreeFolds(t *testing.T) {
	dirs, err := filepath.Glob("../../docs/releases/*.d")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range dirs {
		notesPath := strings.TrimSuffix(dir, ".d") + ".md"
		notes, err := os.ReadFile(notesPath)
		if err != nil {
			t.Errorf("%s holds notes for a notes file that cannot be read: %v", dir, err)
			continue
		}
		pending, _, err := Pending(notesPath)
		if err != nil {
			t.Error(err)
			continue
		}
		if _, err := Fold(string(notes), pending); err != nil {
			t.Errorf("%s: %v", dir, err)
		}
	}
}
