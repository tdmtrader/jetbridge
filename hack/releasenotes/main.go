// Command releasenotes folds a release's per-change notes into its notes
// file.
//
// A release's notes are one file, docs/releases/jb-X.Y.Z.md, and every
// change that deserves a note used to edit it. Two changes in the landing
// queue that each added a line under the same heading conflicted, though
// neither had anything to do with the other. So a change writes its note to
// a file of its own, docs/releases/jb-X.Y.Z.d/<name>.md:
//
//	section: Authentication
//
//	- **What changed.** What an operator needs to know about it.
//
// and this command folds them in when the release is declared:
//
//	go run ./hack/releasenotes docs/releases/jb-X.Y.Z.md         # fold and delete the notes
//	go run ./hack/releasenotes -print docs/releases/jb-X.Y.Z.md  # show the result, change nothing
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func main() {
	print := flag.Bool("print", false, "print the folded notes and change nothing")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: releasenotes [-print] docs/releases/jb-X.Y.Z.md")
		os.Exit(2)
	}

	if err := run(flag.Arg(0), *print); err != nil {
		fmt.Fprintln(os.Stderr, "releasenotes:", err)
		os.Exit(1)
	}
}

func run(notesPath string, print bool) error {
	notes, err := os.ReadFile(notesPath)
	if err != nil {
		return err
	}
	pending, paths, err := Pending(notesPath)
	if err != nil {
		return err
	}
	folded, err := Fold(string(notes), pending)
	if err != nil {
		return err
	}

	if print {
		_, err = os.Stdout.WriteString(folded)
		return err
	}
	if err := os.WriteFile(notesPath, []byte(folded), 0o644); err != nil {
		return err
	}
	for _, path := range paths {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}

// Note is one change's note: the heading it belongs under and its text.
type Note struct {
	Name    string
	Section string
	Body    string
}

// PendingDir is where the notes not yet folded into a notes file live:
// beside it, under its name with .d for .md.
func PendingDir(notesPath string) string {
	return strings.TrimSuffix(notesPath, ".md") + ".d"
}

// Pending reads the notes waiting to be folded into notesPath, in name
// order, and the files they came from. A release with none has no directory.
func Pending(notesPath string) ([]Note, []string, error) {
	paths, err := filepath.Glob(filepath.Join(PendingDir(notesPath), "*.md"))
	if err != nil {
		return nil, nil, err
	}
	sort.Strings(paths)

	var notes []Note
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, nil, err
		}
		note, err := ParseNote(filepath.Base(path), string(raw))
		if err != nil {
			return nil, nil, err
		}
		notes = append(notes, note)
	}
	return notes, paths, nil
}

// ParseNote reads a note file: a "section: <heading>" line, a blank line,
// and one or more list items.
func ParseNote(name, raw string) (Note, error) {
	header, body, _ := strings.Cut(raw, "\n")
	section, ok := strings.CutPrefix(header, "section:")
	section = strings.TrimSpace(section)
	if !ok || section == "" {
		return Note{}, fmt.Errorf("%s: the first line must be \"section: <heading>\", naming the heading the note belongs under", name)
	}

	body = strings.TrimSpace(body)
	if !strings.HasPrefix(body, "- ") {
		return Note{}, fmt.Errorf("%s: the note must be a list item, starting \"- \"", name)
	}
	return Note{Name: name, Section: section, Body: body}, nil
}

// Fold puts each note at the end of the section its heading names, at
// whatever level that heading is. A section the notes file does not have
// yet is added as the last "###" section of "## Changes".
func Fold(notes string, pending []Note) (string, error) {
	lines := strings.Split(strings.TrimRight(notes, "\n"), "\n")

	for _, note := range pending {
		start := headingLine(lines, note.Section)
		if start < 0 {
			changes := headingLine(lines, "Changes")
			if changes < 0 {
				return "", errors.New("the notes file has no \"## Changes\" section to add \"" + note.Section + "\" to")
			}
			at := sectionEnd(lines, changes, 2)
			lines = insert(lines, at, "", "### "+note.Section)
			start = at + 1
		}

		level := headingLevel(lines[start])
		at := sectionEnd(lines, start, level)
		body := strings.Split(note.Body, "\n")
		if at == start+1 {
			body = append([]string{""}, body...)
		}
		lines = insert(lines, at, body...)
	}

	return strings.Join(lines, "\n") + "\n", nil
}

func headingLevel(line string) int {
	hashes := len(line) - len(strings.TrimLeft(line, "#"))
	if hashes == 0 || !strings.HasPrefix(line[hashes:], " ") {
		return 0
	}
	return hashes
}

// headingLine is the line holding the heading with this text, or -1.
func headingLine(lines []string, text string) int {
	for i, line := range lines {
		if level := headingLevel(line); level > 0 && strings.TrimSpace(line[level:]) == text {
			return i
		}
	}
	return -1
}

// sectionEnd is the line after the last non-blank line of the section whose
// heading is at start: its content stops at the next heading of its level
// or above.
func sectionEnd(lines []string, start, level int) int {
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if l := headingLevel(lines[i]); l > 0 && l <= level {
			end = i
			break
		}
	}
	for end > start+1 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return end
}

func insert(lines []string, at int, added ...string) []string {
	out := make([]string, 0, len(lines)+len(added))
	out = append(out, lines[:at]...)
	out = append(out, added...)
	return append(out, lines[at:]...)
}
