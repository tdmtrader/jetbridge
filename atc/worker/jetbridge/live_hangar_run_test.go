//go:build live
// +build live

package jetbridge_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/go-concourse/concourse"
	"github.com/concourse/concourse/hangar"
	"golang.org/x/oauth2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// The Hangar checks of hangar_stores_enabled_in_cluster (B2): the disk store's
// output namespace behind a v2 Run's managed input (an input publication read
// back by a managed read) and its captured result.
//
// Each check reads the deployment manifest first. While every feature it
// covers expects off it skips, so the tier stays green until the rollout turns
// the feature on; once one expects on, every missing precondition fails it.

const (
	// liveHangarRunPipeline is fixed rather than per-invocation: a re-run
	// downloads the earlier Runs' results before it makes its own, which is how
	// a store restart between two runs of the tier is checked.
	liveHangarRunPipeline = "live-hangar-run"
	liveHangarRunTaskID   = "6f1d3c2a-8b4e-4c5d-9a7f-2e1b0c3d4e5f"
	liveHangarRunUser     = "live-tests"
)

// liveHangarRequire skips the check while every feature it covers expects
// off, and otherwise returns. A feature missing from the manifest counts as
// off; TestLiveDeployedFeatureSet is what refuses an unlisted observer.
func liveHangarRequire(t *testing.T, features ...string) {
	t.Helper()
	manifest := loadLiveManifest(t)
	for _, feature := range features {
		if manifest.Features[feature].Expect == "on" {
			return
		}
	}
	t.Skipf("%s all expect off in the live deployment manifest", strings.Join(features, ", "))
}

// TestLiveHangarRunConsumesAManagedInputAndDownloadsItsResult logs in as the
// live-tests user, sets a template whose task copies a managed input into its
// declared result, and creates a v2 Run with an uploaded input. The task
// copies the two files by name: a materialized input is read-only, and a
// recursive copy would carry that onto directories it still has to fill. The
// Run must succeed and its result download byte-for-byte; earlier Runs'
// results must still download, and the new one again after the disk store
// restarts when this identity may restart it.
func TestLiveHangarRunConsumesAManagedInputAndDownloadsItsResult(t *testing.T) {
	password := liveHangarRequireRunResults(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	clientset, _ := kubeClient(t)
	api := liveHangarLogin(t, ctx, password)
	api.setTemplate(t)

	// Earlier Runs first: their results were written before whatever has
	// happened to the store since.
	expected := liveHangarRunTree(t, "fixed")
	for _, earlier := range api.succeededRuns(t, ctx, 3) {
		body := api.downloadResult(t, ctx, earlier, "copy")
		api.requireResultTree(t, earlier, body, "fixed")
		t.Logf("Run %d's result still downloads (%d bytes)", earlier.Number, len(body))
	}

	source := api.uploadInput(t, ctx, expected)
	run := api.createRun(t, ctx, atc.CreatePipelineRunV2Request{
		InvocationKey: "live-hangar-run-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		Inputs:        map[string]atc.RunInputSource{"change": source},
	})
	run = api.waitForTerminal(t, ctx, run.Number)
	if run.Status != atc.RunStatusSucceeded || run.Terminal == nil {
		t.Fatalf("Run %d finished %q (terminal %+v), want succeeded", run.Number, run.Status, run.Terminal)
	}
	first := api.downloadResult(t, ctx, run, "copy")
	api.requireResultTree(t, run, first, "fixed")

	if !liveHangarRestartStore(t, ctx, clientset) {
		return
	}
	again := api.downloadResult(t, ctx, run, "copy")
	if !bytes.Equal(again, first) {
		t.Fatalf("after the store restarted, Run %d's result downloads as %d bytes that differ from the %d before", run.Number, len(again), len(first))
	}
}

// liveHangarRequireRunResults gates a check that runs a v2 Run to a published
// result: it skips while web.hangarOutputCapture expects off, and once it
// expects on, every other feature a Run's result needs must expect on too and
// the live-tests password must be set. It returns the password.
func liveHangarRequireRunResults(t *testing.T) string {
	t.Helper()
	liveHangarRequire(t, "web.hangarOutputCapture")
	manifest := loadLiveManifest(t)
	for _, feature := range []string{"daemon.hangarOutput", "web.hangarOutput", "web.hangarOutputCapture", "store.disk"} {
		if manifest.Features[feature].Expect != "on" {
			t.Fatalf("the manifest expects Run results on but %s %q; a Run's result needs it", feature, manifest.Features[feature].Expect)
		}
	}
	password := os.Getenv("CONCOURSE_LIVE_PASSWORD")
	if password == "" {
		t.Fatal("CONCOURSE_LIVE_PASSWORD is unset; the pipeline passes ((live-tests-password)) to the live tier")
	}
	return password
}

// liveHangarRunTree is the managed input the template copies: a fixed tree,
// so every Run's result is the same bytes and an earlier Run can be checked.
func liveHangarRunTree(t *testing.T, marker string) []byte {
	t.Helper()
	return liveHangarTar(t, map[string]string{"payload": "managed input " + marker, "nested/second": "second"})
}

func liveHangarTar(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var raw bytes.Buffer
	writer := tar.NewWriter(&raw)
	for name, content := range files {
		if err := writer.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content)), ModTime: time.Unix(123456789, 0)}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return raw.Bytes()
}

type liveHangarAPI struct {
	base string
	// token is the bearer the client sends, for a CLI's saved target.
	token  string
	http   *http.Client
	client concourse.Client
}

// liveHangarLogin takes a token for the live-tests user with fly's password
// grant and returns a client that sends it. Web is dialled at its pod
// address from inside the cluster, and at its external URL from outside.
func liveHangarLogin(t *testing.T, ctx context.Context, password string) liveHangarAPI {
	t.Helper()
	base, ok := deployed.webFlag("external-url")
	if inCluster() {
		port, err := deployed.webPort("http")
		if err != nil {
			t.Fatal(err)
		}
		base, ok = "http://"+net.JoinHostPort(deployed.webPod.Status.PodIP, port), true
	}
	if !ok || base == "" {
		t.Fatal("web has no --external-url and the tier is not in the cluster")
	}
	config := oauth2.Config{
		ClientID:     "fly",
		ClientSecret: "Zmx5",
		Endpoint:     oauth2.Endpoint{TokenURL: base + "/sky/issuer/token"},
		Scopes:       []string{"openid", "profile", "email", "federated:id", "groups"},
	}
	token, err := config.PasswordCredentialsToken(ctx, liveHangarRunUser, password)
	if err != nil {
		t.Fatalf("log in to %s as %s: %v", base, liveHangarRunUser, err)
	}
	// Dex's ID token carries the claims web authorizes on, as fly sends it.
	if idToken, _ := token.Extra("id_token").(string); idToken != "" {
		token = &oauth2.Token{AccessToken: idToken, TokenType: "Bearer", Expiry: token.Expiry}
	}
	httpClient := oauth2.NewClient(ctx, oauth2.StaticTokenSource(token))
	httpClient.Timeout = 2 * time.Minute
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return liveHangarAPI{base: base, token: token.AccessToken, http: httpClient, client: concourse.NewClient(base, httpClient, false)}
}

// setTemplate sets and unpauses the template, updating it in place when an
// earlier run of the tier left it.
func (api liveHangarAPI) setTemplate(t *testing.T) {
	t.Helper()
	config := fmt.Sprintf(`template: true
run_retention:
  keep_last: 10
jobs:
- name: copy
  plan:
  - task: copy
    task_id: %s
    run_inputs:
    - name: change
      input: source
    run_result:
      name: copy
      output: result
    config:
      platform: linux
      rootfs_uri: docker:///busybox
      inputs:
      - name: source
      outputs:
      - name: result
      run:
        path: /bin/sh
        args: [-ec, "mkdir -p result/nested && cat source/payload > result/payload && cat source/nested/second > result/nested/second"]
`, liveHangarRunTaskID)
	api.installTemplate(t, liveHangarRunPipeline, config)
}

// installTemplate sets and unpauses the named template in team main.
func (api liveHangarAPI) installTemplate(t *testing.T, name, config string) {
	t.Helper()
	team := api.client.Team("main")
	ref := atc.PipelineRef{Name: name}
	_, version, _, err := team.PipelineConfig(ref)
	if err != nil {
		t.Fatalf("read the %s template: %v", name, err)
	}
	if _, _, warnings, err := team.CreateOrUpdatePipelineConfig(ref, version, []byte(config), false); err != nil {
		t.Fatalf("set the %s template: %v", name, err)
	} else if len(warnings) > 0 {
		t.Logf("set the %s template with warnings: %+v", name, warnings)
	}
	if _, err := team.UnpausePipeline(ref); err != nil {
		t.Fatalf("unpause the %s template: %v", name, err)
	}
}

func (api liveHangarAPI) endpoint(version string) string {
	return api.endpointOf(liveHangarRunPipeline, version)
}

func (api liveHangarAPI) endpointOf(template, version string) string {
	return api.base + "/api/" + version + "/teams/main/pipelines/" + url.PathEscape(template)
}

// do sends the request and returns the body, failing on any status not in
// want.
func (api liveHangarAPI) do(t *testing.T, request *http.Request, want ...int) (*http.Response, []byte) {
	t.Helper()
	response, err := api.http.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", request.Method, request.URL.Path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if err != nil {
		t.Fatalf("read %s %s: %v", request.Method, request.URL.Path, err)
	}
	for _, status := range want {
		if response.StatusCode == status {
			return response, body
		}
	}
	t.Fatalf("%s %s returned %d: %s", request.Method, request.URL.Path, response.StatusCode, strings.TrimSpace(string(body)))
	return nil, nil
}

func (api liveHangarAPI) uploadInput(t *testing.T, ctx context.Context, archive []byte) atc.RunInputSource {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, api.endpoint("v1")+"/run-inputs/change", bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-tar")
	_, body := api.do(t, request, http.StatusCreated)
	var source atc.RunInputSource
	if err := json.Unmarshal(body, &source); err != nil || source.SourceID == "" || source.Bearer == "" {
		t.Fatalf("the input upload returned %q (%v), want a source id and bearer", body, err)
	}
	return source
}

func (api liveHangarAPI) createRun(t *testing.T, ctx context.Context, intent atc.CreatePipelineRunV2Request) atc.PipelineRun {
	t.Helper()
	payload, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, api.endpoint("v2")+"/runs", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	_, body := api.do(t, request, http.StatusCreated)
	var run atc.PipelineRun
	if err := json.Unmarshal(body, &run); err != nil {
		t.Fatalf("decode the created Run %q: %v", body, err)
	}
	if run.Number <= 0 {
		t.Fatalf("the created Run = %+v, want a numbered Run", run)
	}
	t.Logf("created Run %d", run.Number)
	return run
}

func (api liveHangarAPI) run(t *testing.T, ctx context.Context, number int) atc.PipelineRun {
	t.Helper()
	return api.runOf(t, ctx, liveHangarRunPipeline, number)
}

func (api liveHangarAPI) runOf(t *testing.T, ctx context.Context, template string, number int) atc.PipelineRun {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, api.endpointOf(template, "v1")+"/runs/"+strconv.Itoa(number), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, body := api.do(t, request, http.StatusOK)
	var run atc.PipelineRun
	if err := json.Unmarshal(body, &run); err != nil {
		t.Fatalf("decode Run %d %q: %v", number, body, err)
	}
	return run
}

func (api liveHangarAPI) waitForTerminal(t *testing.T, ctx context.Context, number int) atc.PipelineRun {
	t.Helper()
	return api.waitForRun(t, ctx, liveHangarRunPipeline, number)
}

func (api liveHangarAPI) waitForRun(t *testing.T, ctx context.Context, template string, number int) atc.PipelineRun {
	t.Helper()
	clientset, _ := kubeClient(t)
	steps := liveHangarRunSteps{template: template}
	deadline := time.Now().Add(10 * time.Minute)
	for {
		run := api.runOf(t, ctx, template, number)
		steps.observe(t, ctx, clientset, run.CreatedAt)
		if run.Status != atc.RunStatusRunning {
			steps.requireDeployedRuntime(t, number)
			return run
		}
		if time.Now().After(deadline) {
			t.Fatalf("Run %d still running after 10m; captures %+v", number, run.Captures)
		}
		liveHangarPause(t, ctx, 3*time.Second)
	}
}

// liveHangarRunSteps is what a Run's steps were seen running on: the step
// pods of its template made since the Run was created, and whether a Job
// owns each. A pod carries its pipeline's name, which every Run of a template
// shares, so a Run running beside this one is seen too; the deployed web ran
// both.
type liveHangarRunSteps struct {
	template string
	// jobOwned is each step pod seen, by name, and whether a Job owns it.
	jobOwned map[string]bool
}

func (steps *liveHangarRunSteps) observe(t *testing.T, ctx context.Context, clientset kubernetes.Interface, since time.Time) {
	t.Helper()
	pods, err := clientset.CoreV1().Pods(deployed.namespace).List(ctx, metav1.ListOptions{LabelSelector: "concourse.ci/pipeline=" + steps.template})
	if err != nil {
		t.Fatalf("list the %s template's step pods: %v", steps.template, err)
	}
	if steps.jobOwned == nil {
		steps.jobOwned = map[string]bool{}
	}
	// The API server's clock and the database's are not one clock.
	since = since.Add(-5 * time.Second)
	for _, pod := range pods.Items {
		switch pod.Labels["concourse.ci/type"] {
		case "task", "get", "put":
		default:
			continue
		}
		if pod.CreationTimestamp.Time.Before(since) {
			continue
		}
		owned := false
		for _, owner := range pod.OwnerReferences {
			owned = owned || owner.Kind == "Job"
		}
		steps.jobOwned[pod.Name] = owned
	}
}

// requireDeployedRuntime fails unless the Run's steps ran on what the
// deployed web's step runtime makes: a Job's pod for every step under job, a
// pause pod for every step under exec. A Run that passes on the other
// runtime's object proves nothing about the one the manifest names.
func (steps *liveHangarRunSteps) requireDeployedRuntime(t *testing.T, number int) {
	t.Helper()
	runtime := liveFeatures["web.stepRuntime"](deployed)
	if len(steps.jobOwned) == 0 {
		t.Fatalf("Run %d finished and none of its step pods was seen, so nothing shows it ran on the %s step runtime", number, runtime)
	}
	for name, owned := range steps.jobOwned {
		if owned != (runtime == "job") {
			t.Fatalf("Run %d's step pod %s is owned by a Job: %t, and the deployed web's step runtime is %s", number, name, owned, runtime)
		}
	}
	t.Logf("Run %d's %d step pods ran on the %s step runtime", number, len(steps.jobOwned), runtime)
}

// succeededRuns returns up to limit of the template's succeeded Runs, newest
// first, with their terminal results.
func (api liveHangarAPI) succeededRuns(t *testing.T, ctx context.Context, limit int) []atc.PipelineRun {
	t.Helper()
	listed, _, err := api.client.Team("main").PipelineRuns(liveHangarRunPipeline, concourse.Page{Limit: 20})
	if err != nil {
		t.Fatalf("list the %s template's Runs: %v", liveHangarRunPipeline, err)
	}
	var runs []atc.PipelineRun
	for _, run := range listed {
		if run.Status != atc.RunStatusSucceeded || run.Reclaimed || len(runs) == limit {
			continue
		}
		runs = append(runs, api.run(t, ctx, run.Number))
	}
	return runs
}

// downloadResult reads a Run's result. Web answers 503 with Retry-After while
// its download slots are busy, which is retried for a bounded two minutes.
func (api liveHangarAPI) downloadResult(t *testing.T, ctx context.Context, run atc.PipelineRun, name string) []byte {
	t.Helper()
	return api.downloadResultOf(t, ctx, liveHangarRunPipeline, run, name)
}

func (api liveHangarAPI) downloadResultOf(t *testing.T, ctx context.Context, template string, run atc.PipelineRun, name string) []byte {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, api.endpointOf(template, "v1")+"/runs/"+strconv.Itoa(run.Number)+"/results/"+url.PathEscape(name), nil)
		if err != nil {
			t.Fatal(err)
		}
		response, body := api.do(t, request, http.StatusOK, http.StatusServiceUnavailable)
		if response.StatusCode == http.StatusOK {
			if response.ContentLength != int64(len(body)) {
				t.Fatalf("Run %d's result declared %d bytes and sent %d", run.Number, response.ContentLength, len(body))
			}
			return body
		}
		if time.Now().After(deadline) {
			t.Fatalf("Run %d's result still refused 503 after 2m: %s", run.Number, strings.TrimSpace(string(body)))
		}
		liveHangarPause(t, ctx, 5*time.Second)
	}
}

// requireResultTree checks a downloaded result against the Run's terminal
// binding -- the canonical archive of exactly the bound digest -- and against
// the input the template copied into it.
func (api liveHangarAPI) requireResultTree(t *testing.T, run atc.PipelineRun, body []byte, marker string) {
	t.Helper()
	liveHangarRequireBoundResult(t, run, "copy", body)
	files := map[string]string{}
	reader := tar.NewReader(bytes.NewReader(body))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read Run %d's result: %v", run.Number, err)
		}
		if header.Typeflag == tar.TypeReg {
			content, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			files[strings.TrimPrefix(header.Name, "./")] = string(content)
		}
	}
	if files["payload"] != "managed input "+marker || files["nested/second"] != "second" {
		t.Fatalf("Run %d's result holds %v, want the managed input copied", run.Number, files)
	}
}

// liveHangarRequireBoundResult checks a downloaded result against the Run's
// terminal binding the way agent/runclient/result.go does before it trusts a
// result: the body must canonicalize to exactly the bound digest, at the
// downloaded size. The binding must also name the read claim that keeps the
// tree from reclaim, and a tree in a scope.
func liveHangarRequireBoundResult(t *testing.T, run atc.PipelineRun, name string, body []byte) atc.RunResultBinding {
	t.Helper()
	if run.Terminal == nil {
		t.Fatalf("Run %d has no terminal result", run.Number)
	}
	binding, ok := run.Terminal.Results[name]
	if !ok {
		t.Fatalf("Run %d's terminal results %+v name no %s result", run.Number, run.Terminal.Results, name)
	}
	if err := binding.ClaimID.Validate(); err != nil {
		t.Fatalf("Run %d's %s binding %+v holds no claim: %v", run.Number, name, binding, err)
	}
	if binding.Ref.Scope == "" || binding.Ref.Generation <= 0 {
		t.Fatalf("Run %d's %s binding %+v names no stored tree", run.Number, name, binding)
	}
	tree, err := (hangar.Canonicalizer{MaxContentBytes: 32 << 20, MaxEntries: 64, TempDir: t.TempDir()}).Capture(context.Background(), bytes.NewReader(body))
	if err != nil {
		t.Fatalf("Run %d's %s result is not a canonical tree: %v", run.Number, name, err)
	}
	defer tree.Close()
	if tree.Digest != binding.Ref.Digest || tree.ByteSize != int64(len(body)) {
		t.Fatalf("Run %d's %s result is %s (%d bytes); its binding is %s", run.Number, name, tree.Digest, tree.ByteSize, binding.Ref.Digest)
	}
	return binding
}

// liveHangarRestartStore deletes the disk store's pod and waits for its
// replacement to be Ready. It reports false, without failing, when this
// identity may not delete pods in the release namespace: runbook S15 then
// restarts the store and re-runs the tier, whose earlier-Run downloads are the
// check.
func liveHangarRestartStore(t *testing.T, ctx context.Context, clientset kubernetes.Interface) bool {
	t.Helper()
	const selector = "app.kubernetes.io/component=hangar-store"
	pods, err := clientset.CoreV1().Pods(deployed.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		t.Fatalf("list the disk store's pods: %v", err)
	}
	if len(pods.Items) != 1 {
		t.Fatalf("want one disk store pod in %s, found %d", deployed.namespace, len(pods.Items))
	}
	previous := pods.Items[0]
	if err := clientset.CoreV1().Pods(deployed.namespace).Delete(ctx, previous.Name, metav1.DeleteOptions{}); err != nil {
		if apierrors.IsForbidden(err) {
			t.Logf("this identity may not restart the disk store (%v); the re-run after runbook S15's restart downloads this Run's result", err)
			return false
		}
		t.Fatalf("delete the disk store pod %s: %v", previous.Name, err)
	}
	deadline := time.Now().Add(5 * time.Minute)
	for {
		pods, err := clientset.CoreV1().Pods(deployed.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			t.Fatalf("list the disk store's pods: %v", err)
		}
		for _, pod := range pods.Items {
			if pod.UID == previous.UID || pod.DeletionTimestamp != nil {
				continue
			}
			for _, condition := range pod.Status.Conditions {
				if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
					t.Logf("disk store restarted: %s replaced %s", pod.Name, previous.Name)
					return true
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no Ready disk store pod replaced %s within 5m", previous.Name)
		}
		liveHangarPause(t, ctx, 2*time.Second)
	}
}

func liveHangarPause(t *testing.T, ctx context.Context, d time.Duration) {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatalf("timed out: %v", ctx.Err())
	case <-time.After(d):
	}
}
