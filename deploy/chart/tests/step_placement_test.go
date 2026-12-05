package tests

import (
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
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

func TestTheBundledDatabaseIsPlacedByItsOwnValues(t *testing.T) {
	podSpec := func(out string) corev1.PodSpec {
		var deployment appsv1.Deployment
		if err := yaml.UnmarshalStrict([]byte(objectNamed(t, out, "Deployment", "-db").body), &deployment); err != nil {
			t.Fatal(err)
		}
		return deployment.Spec.Template.Spec
	}
	if spec := podSpec(render(t)); spec.NodeSelector != nil || spec.Tolerations != nil {
		t.Fatalf("the default database pod is placed: %+v %+v", spec.NodeSelector, spec.Tolerations)
	}
	spec := podSpec(render(t, gkeSpot,
		`postgresql.nodeSelector.cloud\.google\.com/gke-nodepool=control-plane`,
		"postgresql.tolerations[0].key=ci.example/control-plane",
		"postgresql.tolerations[0].operator=Exists"))
	if spec.NodeSelector["cloud.google.com/gke-nodepool"] != "control-plane" {
		t.Fatalf("node selector = %+v", spec.NodeSelector)
	}
	if len(spec.Tolerations) != 1 || spec.Tolerations[0].Key != "ci.example/control-plane" {
		t.Fatalf("tolerations = %+v", spec.Tolerations)
	}
}

// The store's Deployment and its one-shot initialize Job mount the same
// volume, so both are placed.
func TestTheHangarDiskStoreIsPlacedByItsOwnValues(t *testing.T) {
	sets := append(append([]string{}, diskSets...), gkeSpot,
		"hangarStorage.disk.initialize=true",
		`hangarStorage.disk.nodeSelector.cloud\.google\.com/gke-nodepool=control-plane`,
		"hangarStorage.disk.tolerations[0].key=ci.example/control-plane",
		"hangarStorage.disk.tolerations[0].operator=Exists")
	out := renderOutput(t, sets...)

	var deployment appsv1.Deployment
	if err := yaml.UnmarshalStrict([]byte(objectNamed(t, out, "Deployment", "-hangar-store").body), &deployment); err != nil {
		t.Fatal(err)
	}
	var job batchv1.Job
	if err := yaml.UnmarshalStrict([]byte(objectNamed(t, out, "Job", "-hangar-store-initialize").body), &job); err != nil {
		t.Fatal(err)
	}
	for name, spec := range map[string]corev1.PodSpec{"store": deployment.Spec.Template.Spec, "initialize": job.Spec.Template.Spec} {
		if spec.NodeSelector["cloud.google.com/gke-nodepool"] != "control-plane" {
			t.Errorf("%s: node selector = %+v", name, spec.NodeSelector)
		}
		if len(spec.Tolerations) != 1 || spec.Tolerations[0].Key != "ci.example/control-plane" {
			t.Errorf("%s: tolerations = %+v", name, spec.Tolerations)
		}
	}

	var unplaced appsv1.Deployment
	if err := yaml.UnmarshalStrict([]byte(objectNamed(t, renderOutput(t, diskSets...), "Deployment", "-hangar-store").body), &unplaced); err != nil {
		t.Fatal(err)
	}
	if spec := unplaced.Spec.Template.Spec; spec.NodeSelector != nil || spec.Tolerations != nil {
		t.Fatalf("the default store pod is placed: %+v %+v", spec.NodeSelector, spec.Tolerations)
	}
}

// The required step node is the pool a deployment lets be preempted. The
// database and the disk store each run one pod that owns a disk, so selecting
// either onto that pool is refused, naming both values.
func TestStateIsNotSelectedOntoTheRequiredStepNode(t *testing.T) {
	const onSpot = `nodeSelector.cloud\.google\.com/gke-spot=true`
	for value, args := range map[string][]string{
		"postgresql.nodeSelector": {"--set", gkeSpot, "--set", "postgresql." + onSpot},
		"hangarStorage.disk.nodeSelector": append(setFlags(append(append([]string{}, outputSets...), diskSets...)),
			"--set", gkeSpot, "--set", "hangarStorage.disk."+onSpot),
	} {
		t.Run(value, func(t *testing.T) {
			message := renderError(t, args...)
			for _, want := range []string{value, "kubernetes.requiredStepNode", "cloud.google.com/gke-spot=true"} {
				if !strings.Contains(message, want) {
					t.Errorf("the refusal does not name %s:\n%s", want, message)
				}
			}
		})
	}

	// Without a required step node the same selector is the operator's, and
	// so is another value under the same key.
	render(t, "postgresql."+onSpot)
	render(t, gkeSpot, `postgresql.nodeSelector.cloud\.google\.com/gke-spot=false`)
	// An external database has no pod to place.
	render(t, gkeSpot, "postgresql."+onSpot, "postgresql.enabled=false", "postgresql.host=db.example")
}

func setFlags(sets []string) []string {
	var args []string
	for _, set := range sets {
		args = append(args, "--set", set)
	}
	return args
}
