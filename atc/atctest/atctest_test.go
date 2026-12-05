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
	"time"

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

// The transport looks at the producer before the one-use claim is committed
// and before the credential is read. A producer that is not ready costs the
// owner nothing: the session stays available, the upload was never read, and
// the same handoff succeeds once the producer is ready.
func TestAProducerThatIsNotReadySpendsNoClaim(t *testing.T) {
	p := atctest.Get(t)
	team := p.NewTeam(t)
	p.Install(t, team, "work", producerTemplate("outcome"))
	run := p.Admit(t, team, "work")
	client := p.Client(t)
	session := p.URL + "/api/v2/teams/" + team + "/pipelines/work/runs/" + strconv.Itoa(run.Number) + "/credentials/outcome"
	p.Start(t, team, "work", run.Number, "outcome")
	p.ProducerUnready(team, true)

	var state atc.RunCredentialSession
	get(t, client, session, &state)
	if state.Status != "available" || p.Preflights(run.ID) != 0 {
		t.Fatalf("inspecting the session looked at the producer: %+v, %d preflights", state, p.Preflights(run.ID))
	}

	// The upload is withheld until the transport has looked: the look did
	// not wait to read it.
	upload, withheld := io.Pipe()
	answered := make(chan *http.Response, 1)
	go func() {
		response, err := client.Post(session, "application/json", upload)
		if err != nil {
			t.Error(err)
		}
		answered <- response
	}()
	for deadline := time.Now().Add(30 * time.Second); p.Preflights(run.ID) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the transport did not look at the producer before the upload arrived")
		}
	}
	_, _ = withheld.Write([]byte(`{"synthetic":"owner-auth"}`))
	withheld.Close()
	response := <-answered
	if response == nil {
		t.FailNow()
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusConflict || len(body) != 0 {
		t.Fatalf("a handoff to a producer that is not ready: HTTP %d %q, want a bare 409", response.StatusCode, body)
	}
	get(t, client, session, &state)
	if _, deliveries := p.Delivered(run.ID); state.Status != "available" || deliveries != 0 || p.Preflights(run.ID) != 1 {
		t.Fatalf("the refused handoff spent something: %+v, %d deliveries, %d preflights", state, deliveries, p.Preflights(run.ID))
	}

	p.ProducerUnready(team, false)
	response, err := client.Post(session, "application/json", strings.NewReader(`{"synthetic":"owner-auth"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&state) != nil || state.Status != "ready" {
		t.Fatalf("the handoff made again: HTTP %d, %+v", response.StatusCode, state)
	}
	if delivered, deliveries := p.Delivered(run.ID); deliveries != 1 || string(delivered) != `{"synthetic":"owner-auth"}` || p.Preflights(run.ID) != 2 {
		t.Fatalf("the handoff made again delivered %q in %d deliveries after %d preflights", delivered, deliveries, p.Preflights(run.ID))
	}
}

// A preflight that passes grants nothing. The claim is committed after it,
// the delivery is the transport's own, and one that fails has spent the claim
// exactly as it did before there was a preflight.
func TestAPassedPreflightDoesNotSaveAFailedDelivery(t *testing.T) {
	p := atctest.Get(t)
	team := p.NewTeam(t)
	p.Install(t, team, "work", producerTemplate("outcome"))
	run := p.Admit(t, team, "work")
	client := p.Client(t)
	session := p.URL + "/api/v2/teams/" + team + "/pipelines/work/runs/" + strconv.Itoa(run.Number) + "/credentials/outcome"
	p.Start(t, team, "work", run.Number, "outcome")
	p.RefuseDelivery(team)

	response, err := client.Post(session, "application/json", strings.NewReader(`{"synthetic":"owner-auth"}`))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	var state atc.RunCredentialSession
	get(t, client, session, &state)
	if _, deliveries := p.Delivered(run.ID); response.StatusCode != http.StatusServiceUnavailable || state.Status != "claimed" ||
		deliveries != 1 || p.Preflights(run.ID) != 1 {
		t.Fatalf("a delivery severed after its preflight passed: HTTP %d, %+v, %d deliveries, %d preflights",
			response.StatusCode, state, deliveries, p.Preflights(run.ID))
	}

	// Claimed is final: nothing is looked at, or delivered, again.
	response, err = client.Post(session, "application/json", strings.NewReader(`{"synthetic":"owner-auth"}`))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if _, deliveries := p.Delivered(run.ID); deliveries != 1 || p.Preflights(run.ID) != 1 {
		t.Fatalf("a claimed session was tried again: %d deliveries, %d preflights", deliveries, p.Preflights(run.ID))
	}
}

// The preflight runs only for the Run's owner. Another principal with the
// same role on the team is refused before the transport looks at anything, so
// the refusal tells them nothing about the producer.
func TestSomeoneElsesHandoffLooksAtNothing(t *testing.T) {
	p := atctest.Get(t)
	team := p.NewTeam(t)
	p.Join(t, team)
	p.Install(t, team, "work", producerTemplate("outcome"))
	run := p.Admit(t, team, "work")
	session := p.URL + "/api/v2/teams/" + team + "/pipelines/work/runs/" + strconv.Itoa(run.Number) + "/credentials/outcome"
	p.Start(t, team, "work", run.Number, "outcome")

	for _, unready := range []bool{false, true} {
		p.ProducerUnready(team, unready)
		response, err := p.ColleagueClient(t).Post(session, "application/json", strings.NewReader(`{"synthetic":"colleague-auth"}`))
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if _, deliveries := p.Delivered(run.ID); response.StatusCode != http.StatusForbidden || deliveries != 0 || p.Preflights(run.ID) != 0 {
			t.Fatalf("a colleague's handoff (producer unready: %v): HTTP %d, %d deliveries, %d preflights",
				unready, response.StatusCode, deliveries, p.Preflights(run.ID))
		}
	}
}
