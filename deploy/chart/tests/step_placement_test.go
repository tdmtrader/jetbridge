package tests

import (
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// gkeSpot is the label GKE puts on every spot node, and the key and value of
// the taint it puts on a tainted spot pool
// (cloud.google.com/gke-spot=true:NoSchedule).
const gkeSpot = `kubernetes.requiredStepNode=cloud.google.com/gke-spot=true`

var gkeSpotToleration = corev1.Toleration{
	Key: "cloud.google.com/gke-spot", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule,
}

func daemonSetTolerations(t *testing.T, out string) []corev1.Toleration {
	t.Helper()
	var daemonSet appsv1.DaemonSet
	if err := yaml.UnmarshalStrict([]byte(objectNamed(t, out, "DaemonSet", "-artifact-daemon").body), &daemonSet); err != nil {
		t.Fatal(err)
	}
	return daemonSet.Spec.Template.Spec.Tolerations
}

// The flag exists in every released web, but a flag rendered with no value
// would not parse; and a chart that always rendered a newer flag would
// crash-loop a deployment whose image lags it.
func TestTheRequiredStepNodeReachesTheWebOnlyWhenSet(t *testing.T) {
	const flag = "--kubernetes-required-step-node"
	if out := render(t); strings.Contains(out, flag) {
		t.Fatalf("the default render hands the web %s", flag)
	}
	var args []string
	for _, container := range strictWebDeployment(t, render(t, gkeSpot)).Spec.Template.Spec.Containers {
		args = append(args, container.Args...)
	}
	if want := flag + "=cloud.google.com/gke-spot=true"; !slices.Contains(args, want) {
		t.Fatalf("the web's args lack %s:\n%s", want, strings.Join(args, "\n"))
	}
}

// A step pod requires a node whose artifact daemon is ready. On a tainted
// step pool the daemon schedules only with the toleration the web gives every
// step pod, so the chart derives it: without it no step could ever start.
func TestTheArtifactDaemonFollowsTheStepsOntoTheRequiredStepNode(t *testing.T) {
	if got := daemonSetTolerations(t, render(t)); len(got) != 0 {
		t.Fatalf("the default daemon tolerates %+v, want nothing", got)
	}
	if got := daemonSetTolerations(t, render(t, gkeSpot)); len(got) != 1 || got[0] != gkeSpotToleration {
		t.Fatalf("the daemon tolerates %+v, want [%+v]", got, gkeSpotToleration)
	}

	own := corev1.Toleration{Key: "example.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}
	got := daemonSetTolerations(t, render(t, gkeSpot,
		"artifactDaemon.tolerations[0].key=example.com/gpu",
		"artifactDaemon.tolerations[0].operator=Exists",
		"artifactDaemon.tolerations[0].effect=NoSchedule"))
	if len(got) != 2 || got[0] != gkeSpotToleration || got[1] != own {
		t.Fatalf("the daemon tolerates %+v, want the step pool's taint and then its own", got)
	}

	// A preferred step node is not followed: concourse.home prefers a node
	// that is not tainted, and its DaemonSet must not change under it.
	if got := daemonSetTolerations(t, render(t, "kubernetes.preferredStepNode=ci.example/big=true")); len(got) != 0 {
		t.Fatalf("a preferred step node gave the daemon %+v", got)
	}
}
