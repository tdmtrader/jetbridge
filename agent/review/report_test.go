package review

import (
	"encoding/json"
	"strings"
	"testing"
)

const cleanAssessment = `{"summary":"No defects found.","complete":true,"reviewed_files":["parser.go","deleted.txt"],"limitations":[],"findings":[]}`
const locatedAssessment = `{"summary":"Index is outside the intended byte.","complete":true,"reviewed_files":["parser.go","deleted.txt"],"limitations":[],"findings":[{"id":"model-id","severity":"high","dimension":"correctness","title":"Check the length","explanation":"One-byte input panics at index 1.","recommendation":"Validate length before indexing.","location":{"side":"head","path":"parser.go","start_line":2,"end_line":2}}]}`

func reportTest(t *testing.T, b *Bundle, raw string) (*Report, error) {
	t.Helper()
	return BuildReport(b, []byte(raw), Metadata{ModelRequested: "test-model", CodexVersion: "test-cli", Profile: DefaultProfile()})
}

func TestReportVerdictsAndIdentity(t *testing.T) {
	b := captureTest(t)
	for _, tc := range []struct{ raw, verdict string }{
		{cleanAssessment, "no_findings"},
		{locatedAssessment, "findings"},
		{strings.Replace(cleanAssessment, `"complete":true`, `"complete":false`, 1), "incomplete"},
		{strings.Replace(cleanAssessment, `"parser.go","deleted.txt"`, `"parser.go"`, 1), "incomplete"},
	} {
		r, err := reportTest(t, b, tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		if r.Verdict != tc.verdict {
			t.Fatalf("got %s want %s", r.Verdict, tc.verdict)
		}
		if r.Provenance.InputDigest != b.Digest || r.Provenance.HeadCommit != b.Manifest.HeadCommit {
			t.Fatal("provenance is not from input")
		}
		if !strings.Contains(strings.Join(r.Assessment.Limitations, " "), "not executed") {
			t.Fatal("missing static-review limitation")
		}
		if len(r.Assessment.Findings) > 0 && r.Assessment.Findings[0].ID != "f-001" {
			t.Fatal("model assigned the identity")
		}
		data, _ := json.Marshal(r)
		roundtrip, err := ParseReport(data, b)
		if err != nil {
			t.Fatal(err)
		}
		if roundtrip.Verdict != tc.verdict {
			t.Fatal("roundtrip changed result")
		}
		md := r.Markdown()
		if !strings.Contains(md, r.Assessment.Summary) {
			t.Fatal("rendering omits summary")
		}
	}
}

// The standing limitations are added once: a model that already wrote one,
// as the prompt invites, does not get it twice.
func TestReportDoesNotRepeatALimitationTheModelWrote(t *testing.T) {
	b := captureTest(t)
	raw := strings.Replace(cleanAssessment, `"limitations":[]`, `"limitations":["tests and repository code were not executed"]`, 1)
	r, err := reportTest(t, b, raw)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, l := range r.Assessment.Limitations {
		if strings.Contains(strings.ToLower(l), "not executed") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("the not-executed limitation appears %d times: %q", count, r.Assessment.Limitations)
	}
}

func TestRejectInvalidAssessments(t *testing.T) {
	b := captureTest(t)
	for name, raw := range map[string]string{
		"missing": "", "malformed": "{", "unknown": strings.Replace(cleanAssessment, `"complete":true`, `"complete":true,"extra":1`, 1),
		"missing-required": strings.Replace(cleanAssessment, `"complete":true,`, "", 1),
		"null":             strings.Replace(cleanAssessment, `"findings":[]`, `"findings":null`, 1),
		"traversal":        strings.Replace(locatedAssessment, `"path":"parser.go"`, `"path":"../parser.go"`, 1),
		"absolute":         strings.Replace(locatedAssessment, `"path":"parser.go"`, `"path":"/parser.go"`, 1),
		"unknown-side":     strings.Replace(locatedAssessment, `"side":"head"`, `"side":"other"`, 1),
		"unknown-file":     strings.Replace(cleanAssessment, `"deleted.txt"`, `"invented.go"`, 1),
		"unknown-severity": strings.Replace(locatedAssessment, `"severity":"high"`, `"severity":"critical"`, 1),
		"trailing-json":    cleanAssessment + ` {}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := reportTest(t, b, raw); err == nil {
				t.Fatal("accepted invalid assessment")
			}
		})
	}
}

func TestDeletedLocationAndForgedProvenance(t *testing.T) {
	b := captureTest(t)
	raw := strings.ReplaceAll(locatedAssessment, `"side":"head","path":"parser.go","start_line":2,"end_line":2`, `"side":"base","path":"deleted.txt","start_line":1,"end_line":1`)
	r, err := reportTest(t, b, raw)
	if err != nil {
		t.Fatal(err)
	}
	r.Provenance.InputDigest = strings.Repeat("0", 64)
	data, _ := json.Marshal(r)
	if _, err := ParseReport(data, b); err == nil {
		t.Fatal("accepted forged provenance")
	}
	r, err = reportTest(t, b, raw)
	if err != nil {
		t.Fatal(err)
	}
	r.Verdict = "no_findings"
	data, _ = json.Marshal(r)
	if _, err := ParseReport(data, b); err == nil {
		t.Fatal("accepted false clean verdict")
	}
}

// A line range outside the file must not cost the review its findings. The
// finding stays, at its severity, and says its location could not be verified.
func TestReportKeepsFindingsWithABadLineRange(t *testing.T) {
	b := captureTest(t)
	good := `{"id":"g","severity":"low","dimension":"testing","title":"Other","explanation":"Still delivered.","recommendation":"Keep it.","location":{"side":"head","path":"parser.go","start_line":1,"end_line":1}}`
	for name, lines := range map[string]string{
		"past the end":      `"start_line":900,"end_line":901`,
		"ends past the end": `"start_line":2,"end_line":901`,
		"reversed":          `"start_line":2,"end_line":1`,
		"line zero":         `"start_line":0,"end_line":0`,
		"negative":          `"start_line":-3,"end_line":2`,
	} {
		t.Run(name, func(t *testing.T) {
			raw := strings.Replace(locatedAssessment, `"start_line":2,"end_line":2`, lines, 1)
			raw = strings.Replace(raw, `"findings":[`, `"findings":[`+good+`,`, 1)
			r, err := reportTest(t, b, raw)
			if err != nil {
				t.Fatal(err)
			}
			if len(r.Assessment.Findings) != 2 || r.Assessment.Findings[0].Explanation != "Still delivered." {
				t.Fatalf("lost a finding: %+v", r.Assessment.Findings)
			}
			bad := r.Assessment.Findings[1]
			if bad.Severity != "high" || !strings.Contains(bad.Explanation, "Location unverified") {
				t.Fatalf("bad location is not marked: %+v", bad)
			}
			if !strings.Contains(strings.Join(r.Assessment.Limitations, " "), "f-002") {
				t.Fatalf("limitations do not name the finding: %q", r.Assessment.Limitations)
			}
			d, err := Evaluate(r, Policy{BlockAt: "high"})
			if err != nil || d.Pass {
				t.Fatalf("the finding no longer blocks: %+v %v", d, err)
			}
			data, _ := json.Marshal(r)
			if _, err := ParseReport(data, b); err != nil {
				t.Fatalf("the published report does not read back: %v", err)
			}
		})
	}
}
