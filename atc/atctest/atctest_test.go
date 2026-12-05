package atctest_test

import (
	"archive/tar"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/atctest"
)

func TestMain(m *testing.M) { os.Exit(atctest.Run(m)) }

func producerTemplate(result string) atc.Config {
	return atc.Config{Jobs: atc.JobConfigs{{Name: "work", PlanSequence: []atc.Step{{Config: &atc.TaskStep{
		Name: "produce", TaskID: "2f0e9c1a-7d1b-4c56-9a53-3d6f7c1e8b10", RunResult: &atc.RunResult{Name: result, Output: "out"},
		Config: &atc.TaskConfig{Platform: "linux", RootfsURI: "docker:///" + atctest.Pin, Outputs: []atc.TaskOutputConfig{{Name: "out"}},
			Run: atc.TaskRunConfig{Path: "true"}},
	}}}}}}
}

func get(t *testing.T, client *http.Client, url string, into any) *http.Response {
	t.Helper()
	response, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	if into != nil {
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: HTTP %d", url, response.StatusCode)
		}
		if err := json.NewDecoder(response.Body).Decode(into); err != nil {
			t.Fatal(err)
		}
	}
	return response
}

// A Run the runtime starts, publishes and finishes is observed through the
// public routes exactly as the runtime left it: credentials available once
// its producer starts, and the published file served back as the result.
func TestARunIsDrivenToAPublishedResult(t *testing.T) {
	p := atctest.Get(t)
	team := p.NewTeam(t)
	p.Install(t, team, "work", producerTemplate("outcome"))
	run := p.Admit(t, team, "work")
	client := p.Client(t)
	runURL := p.URL + "/api/v1/teams/" + team + "/pipelines/work/runs/" + strconv.Itoa(run.Number)
	session := p.URL + "/api/v2/teams/" + team + "/pipelines/work/runs/" + strconv.Itoa(run.Number) + "/credentials/outcome"

	var state atc.RunCredentialSession
	get(t, client, session, &state)
	if state.Status != "waiting" || state.RunID != run.ID {
		t.Fatalf("an unstarted producer's session: %+v", state)
	}
	producer := p.Start(t, team, "work", run.Number, "outcome")
	get(t, client, session, &state)
	if state.Status != "available" {
		t.Fatalf("a started producer's session: %+v", state)
	}
	producer.Publish(t, map[string][]byte{"result.json": []byte(`{"ok":true}`)})
	p.Succeed(t, team, "work", run.Number, nil)

	var observed atc.PipelineRun
	get(t, client, runURL, &observed)
	if observed.Status != atc.RunStatusSucceeded || observed.Terminal == nil || observed.Terminal.Results["outcome"].Ref.Digest == "" {
		t.Fatalf("the finished Run: %+v", observed)
	}
	response := get(t, client, runURL+"/results/outcome", nil)
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.ContentLength < 0 {
		t.Fatalf("result read: HTTP %d, length %d, uncompressed %v", response.StatusCode, response.ContentLength, response.Uncompressed)
	}
	files := map[string]string{}
	archive := tar.NewReader(response.Body)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(archive)
		files[header.Name] = string(body)
	}
	if files["result.json"] != `{"ok":true}` {
		t.Fatalf("the served result is not what the producer published: %v", files)
	}
}

// The one-use claim is committed before the transport is handed anything, and
// the credential the transport was handed is cleared once the handoff returns:
// a transport that fails has still spent the claim, and nothing it kept a
// reference to holds the credential afterwards.
func TestACredentialIsClaimedBeforeItIsDeliveredAndClearedAfter(t *testing.T) {
	p := atctest.Get(t)
	team := p.NewTeam(t)
	p.Install(t, team, "work", producerTemplate("outcome"))
	run := p.Admit(t, team, "work")
	client := p.Client(t)
	session := p.URL + "/api/v2/teams/" + team + "/pipelines/work/runs/" + strconv.Itoa(run.Number) + "/credentials/outcome"
	p.Start(t, team, "work", run.Number, "outcome")

	const credential = `{"synthetic":"owner-auth"}`
	var handed []byte
	var during atc.RunCredentialSession
	var seen string
	p.WatchDeliveries(t, func(runID int, delivered []byte) {
		if runID != run.ID {
			return
		}
		handed, seen = delivered, string(delivered)
		get(t, client, session, &during)
	})

	response, err := client.Post(session, "application/json", strings.NewReader(credential))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var after atc.RunCredentialSession
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&after) != nil || after.Status != "ready" {
		t.Fatalf("the handoff: HTTP %d, %+v", response.StatusCode, after)
	}
	if seen != credential {
		t.Fatalf("the transport was handed %q", seen)
	}
	if during.Status != "claimed" {
		t.Fatalf("the session was %q while the transport held the credential; the claim must be committed first", during.Status)
	}
	if len(handed) != len(credential) || strings.Trim(string(handed), "\x00") != "" {
		t.Fatalf("the credential the transport was handed was not cleared: %q", handed)
	}
}
