package tests

import (
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	"sigs.k8s.io/yaml"
)

// A Job whose pod never starts never fails. The bootstrap's pod once sat in
// ImagePullBackOff for four days on a deleted image tag, and the Argo sync
// waiting on that Sync hook applied nothing in that time. Every Job the chart
// renders carries a Job-level deadline -- the field that covers a pod that
// never starts -- in every configuration that renders it.
const jobDeadlineSeconds = 600

// jobRenders is every render that can hold a Job: the typed-decode modes, each
// cumulative step of the in-cluster rollout, and every deployment profile.
func jobRenders(t *testing.T) map[string]string {
	t.Helper()
	renders := map[string]string{}
	for _, mode := range typedModes {
		renders["mode "+mode.name] = render(t, mode.sets...)
	}
	var sets []string
	for _, step := range rolloutSteps {
		sets = append(sets, step.sets...)
		args := []string{"template", "concourse", "deploy/chart", "--namespace", "cicd",
			"-f", "deploy/chart/tests/testdata/concourse-home-rollout.yaml"}
		for _, set := range sets {
			args = append(args, "--set", set)
		}
		raw, err := helmAtRoot(t, args...)
		if err != nil {
			t.Fatalf("rollout %s does not render: %v", step.name, err)
		}
		renders["rollout "+step.name] = string(raw)
	}
	for name, profile := range deploymentProfiles(t, repoRoot(t)) {
		renders["profile "+name] = profile(t)
	}
	return renders
}

func TestEveryRenderedJobFailsByItselfInBoundedTime(t *testing.T) {
	seen := map[string]int{}
	for name, out := range jobRenders(t) {
		for _, doc := range documentsIn(t, out) {
			if doc.kind != "Job" {
				continue
			}
			var job batchv1.Job
			if err := yaml.UnmarshalStrict([]byte(doc.body), &job); err != nil {
				t.Fatalf("%s: decode Job %s: %v", name, doc.name, err)
			}
			switch {
			case strings.HasSuffix(job.Name, "-hangar-bootstrap"):
				seen["bootstrap"]++
				// Failed, the hook is deleted and recreated on the next sync
				// rather than left in its way.
				if policy := job.Annotations["argocd.argoproj.io/hook-delete-policy"]; policy != "BeforeHookCreation" {
					t.Errorf("%s: the bootstrap hook's delete policy is %q, want BeforeHookCreation", name, policy)
				}
			case strings.HasSuffix(job.Name, "-hangar-store-initialize"):
				seen["initialize"]++
			default:
				seen[job.Name]++
			}
			if job.Spec.ActiveDeadlineSeconds == nil {
				t.Errorf("%s: Job %s has no activeDeadlineSeconds; a pod that never starts holds it active forever", name, job.Name)
				continue
			}
			if got := *job.Spec.ActiveDeadlineSeconds; got != jobDeadlineSeconds {
				t.Errorf("%s: Job %s has activeDeadlineSeconds %d, want %d", name, job.Name, got, jobDeadlineSeconds)
			}
		}
	}
	// Non-vacuous: both of the chart's Jobs were rendered and checked.
	for _, want := range []string{"bootstrap", "initialize"} {
		if seen[want] == 0 {
			t.Errorf("no render held the %s Job, so its deadline went unchecked", want)
		}
	}
	t.Logf("Jobs checked: %v", seen)
}
