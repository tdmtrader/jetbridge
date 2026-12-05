package atccmd

import (
	"strings"
	"testing"

	"github.com/concourse/concourse/atc/worker/jetbridge"
)

// Under the job step runtime the Run credential URL is derived from the step
// envelope URL, so one it cannot be derived from is refused at startup: it
// would otherwise start the web and fail every task of a Run. The exec step
// runtime uses neither URL and asks nothing of the flag.
func TestAStepEnvelopeURLTheRunCredentialURLCannotBeDerivedFromFailsStartupUnderJob(t *testing.T) {
	command := func(stepRuntime, envelopeURL string) *RunCommand {
		cmd := &RunCommand{}
		cmd.Kubernetes.Namespace = "concourse"
		cmd.Kubernetes.ArtifactDaemonHostPath = "/var/concourse/artifacts"
		cmd.Kubernetes.StepRuntime = stepRuntime
		cmd.Kubernetes.LauncherImage = "registry.example/jetbridge:1"
		cmd.Kubernetes.StepEnvelopeURL = envelopeURL
		return cmd
	}
	const refusal = "--kubernetes-step-envelope-url: "

	for name, envelopeURL := range map[string]string{
		"another path": "http://web.ci.svc:8080/elsewhere",
		"no scheme":    "web.ci.svc:8080/runtime/v1/step-envelope",
		"no host":      "http:///runtime/v1/step-envelope",
		"not a URL":    "http://web.ci.svc:80%80/runtime/v1/step-envelope",
	} {
		t.Run(name, func(t *testing.T) {
			err := command(jetbridge.StepRuntimeJob, envelopeURL).validateK8sRuntime()
			if err == nil || !strings.HasPrefix(err.Error(), refusal) {
				t.Fatalf("job, %q: %v, want a refusal naming the flag", envelopeURL, err)
			}
			if err := command(jetbridge.StepRuntimeExec, envelopeURL).validateK8sRuntime(); err != nil && strings.Contains(err.Error(), "step-envelope-url") {
				t.Fatalf("exec, %q: refused for a URL the exec step runtime does not use: %v", envelopeURL, err)
			}
		})
	}

	// The URL the chart renders, a plain-HTTP one, and one behind a path
	// prefix, pass this check: whatever else the bare command lacks, it is
	// not the URL.
	for _, envelopeURL := range []string{
		"https://jb-concourse-jetbridge-web-step.cicd.svc:8444/runtime/v1/step-envelope",
		"http://jb-concourse-jetbridge-web.cicd.svc:8080/runtime/v1/step-envelope",
		"https://ci.example/concourse/runtime/v1/step-envelope",
	} {
		if err := command(jetbridge.StepRuntimeJob, envelopeURL).validateK8sRuntime(); err != nil && strings.Contains(err.Error(), "step-envelope-url") {
			t.Errorf("job, %q: %v, want the URL accepted", envelopeURL, err)
		}
	}
	// And an exec web with no envelope URL at all is asked for none.
	if err := command(jetbridge.StepRuntimeExec, "").validateK8sRuntime(); err != nil && strings.Contains(err.Error(), "step-envelope-url") {
		t.Errorf("exec with no envelope URL: %v", err)
	}
}
