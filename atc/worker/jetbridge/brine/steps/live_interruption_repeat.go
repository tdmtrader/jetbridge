package steps

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/brine-dev/brine-go/pkg/brine"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/compression"
	"github.com/concourse/concourse/atc/creds/noop"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/engine"
	"github.com/concourse/concourse/atc/event"
	atcworker "github.com/concourse/concourse/atc/worker"
	"github.com/concourse/concourse/atc/worker/jetbridge"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// A step whose pod is lost is run again in place (docs/adr/0015), and a build
// that cannot go on is rerun (docs/adr/0016), on a real kubelet.
//
// The build is a job's build with one task, run by the production engine: the
// step factory decides what is repeated, the build's own delegates write its
// log, and the build is finished the way the web finishes it. The scenario
// takes the task's pod away -- a pod the build itself made, in the scenario's
// own namespace -- and never touches a node. What a node's loss leaves in the
// API is what is produced here: a pod that is gone (the pod garbage collector
// removes the pods of a node that no longer exists), a pod that is deleted
// and ends, and a pod that is being deleted and does not end (a node that
// stopped answering). No pod status is written by hand; the kubelet says what
// became of each pod.

const (
	lostPodStarted  = "command-started"
	lostPodFinished = "command-finished"
	// The command says it started, runs long enough to be met running, and
	// ends by itself in the run nobody takes.
	lostPodScript = "echo " + lostPodStarted + "; sleep 12; echo " + lostPodFinished
	// lostPodLingerer is a sidecar that does not end when its pod is deleted:
	// the pod then stays, being deleted and not terminal, for as long as the
	// deletion's grace.
	lostPodLingerer      = "lingerer"
	lostPodLingererGrace = int64(900)
	lostPodHandleLabel   = "concourse.ci/handle"
	lostPodRepeatLabel   = "concourse.ci/interruption-repeat"
)

// LostPodBuild is a job's build of one step, on the live cluster, not yet run.
type LostPodBuild struct {
	core    *execCore
	worker  WorkerReady
	engine  engine.Engine
	lingers bool
	put     bool
}

// lostPodSight is one pod of the task as the cluster showed it.
type lostPodSight struct {
	UID    types.UID
	Name   string
	Node   string
	Repeat string
	// Taken is set when the scenario took this pod away.
	Taken bool
}

// LostPodOutcome is what the build and the cluster showed once the build
// ended.
type LostPodOutcome struct {
	core   *execCore
	Status db.BuildStatus
	Log    string
	Errors []string
	// Pods is every pod of the task the cluster ever showed, in the order
	// they were first seen.
	Pods []lostPodSight
	// MostAtOnce is the most pods of the task that were not terminal at one
	// time.
	MostAtOnce int
	// Others is the nodes, other than the one that lost the first pod, that
	// were Ready and schedulable when the build ended.
	Others []string
	// Left is the pod that was being deleted, read after the build ended.
	Left *corev1.Pod
	// Reruns is how many automatic reruns of the build exist.
	Reruns int
	// Published is the versions the build published, and PutFinishes the
	// exit status of each put the build said had finished.
	Published   []string
	PutFinishes []int
}

func LiveInterruptionRepeatDefinitions() []brine.StepDefinition {
	given := func(lingers, put bool) func(brine.Empty, brine.Params, *brine.Recorder, brine.Resources) (LostPodBuild, error) {
		return func(_ brine.Empty, _ brine.Params, rec *brine.Recorder, res brine.Resources) (LostPodBuild, error) {
			return newLostPodBuild(rec, res, lingers, put)
		}
	}
	return []brine.StepDefinition{
		brine.DefineMapUsing[brine.Empty, LostPodBuild]("a job's build whose task runs on Kubernetes", []string{"jetbridge-db"}, given(false, false)),
		brine.DefineMapUsing[brine.Empty, LostPodBuild]("a job's build whose task runs on Kubernetes beside a sidecar that does not end when its pod is deleted", []string{"jetbridge-db"}, given(true, false)),
		brine.DefineMapUsing[brine.Empty, LostPodBuild]("a job's build whose put of the actual time resource runs on Kubernetes", []string{"jetbridge-db"}, given(false, true)),
		brine.DefineMap[LostPodBuild, LostPodOutcome]("the put's pod is removed with no grace as soon as it is on a node", func(in LostPodBuild, _ brine.Params, rec *brine.Recorder) (LostPodOutcome, error) {
			if !in.put {
				return LostPodOutcome{}, errors.New("the build has no put")
			}
			return in.lose(rec, 1, lostPodRemoval(0))
		}),
		CheckThat[LostPodOutcome]("the put published one version, in the one run that finished", checkLostPodPublication),

		brine.DefineMap[LostPodBuild, LostPodOutcome]("the task's pod is {string} while its command runs", func(in LostPodBuild, p brine.Params, rec *brine.Recorder) (LostPodOutcome, error) {
			how, _ := p.GetString(0)
			switch how {
			case "removed with no grace":
				return in.lose(rec, 1, lostPodRemoval(0))
			case "deleted with its grace":
				return in.lose(rec, 1, metav1.DeleteOptions{})
			}
			return LostPodOutcome{}, fmt.Errorf("unknown way to lose a pod %q", how)
		}),
		brine.DefineMap[LostPodBuild, LostPodOutcome]("the task's pod is removed with no grace every time its command runs", func(in LostPodBuild, _ brine.Params, rec *brine.Recorder) (LostPodOutcome, error) {
			return in.lose(rec, 3, lostPodRemoval(0))
		}),
		brine.DefineMap[LostPodBuild, LostPodOutcome]("the task's pod is deleted while its command runs and does not end", func(in LostPodBuild, _ brine.Params, rec *brine.Recorder) (LostPodOutcome, error) {
			if !in.lingers {
				return LostPodOutcome{}, errors.New("a pod with nothing that outlives its deletion ends when it is deleted")
			}
			return in.lose(rec, 1, lostPodRemoval(lostPodLingererGrace))
		}),

		CheckString[LostPodOutcome]("the build ends {string}", "the build's status",
			func(in LostPodOutcome) (string, error) { return string(in.Status), nil },
			func(in LostPodOutcome) string { return "errors: " + strings.Join(in.Errors, " | ") }),
		CheckContains[LostPodOutcome]("the step's log says {string}", "the step's log",
			func(in LostPodOutcome) (string, error) { return in.Log, nil }),
		// The log says the step is running again only once the runtime has
		// set a repeat up: a repeat that was refused leaves no such line.
		CheckInt[LostPodOutcome]("the step's log says {int} times that the step is running again", "how many times the step's log says the step is running again",
			func(in LostPodOutcome) (int, error) {
				return strings.Count(in.Log, "running the step again on another node"), nil
			}),
		CheckContains[LostPodOutcome]("the build's errors say {string}", "the build's errors",
			func(in LostPodOutcome) (string, error) { return strings.Join(in.Errors, "\n"), nil }),
		CheckInt[LostPodOutcome]("the command was started {int} times", "how many times the command was started",
			func(in LostPodOutcome) (int, error) { return strings.Count(in.Log, lostPodStarted), nil }),
		CheckInt[LostPodOutcome]("the step had {int} pods, one after the other and each repeat's carrying its number", "the pods the cluster showed for the step",
			func(in LostPodOutcome) (int, error) { return in.podsInTurn() }),
		CheckInt[LostPodOutcome]("the command finished {int} times", "how many times the command finished",
			func(in LostPodOutcome) (int, error) { return strings.Count(in.Log, lostPodFinished), nil }),
		CheckThat[LostPodOutcome]("each repeat's pod kept off the nodes that lost a pod before it, where another node could take it", checkLostPodPlacement),
		CheckThat[LostPodOutcome]("the pod that is being deleted is left as it was, and no other pod was made for the task", checkLostPodLeft),
		CheckInt[LostPodOutcome]("{int} automatic reruns of the build were started", "the automatic reruns of the build",
			func(in LostPodOutcome) (int, error) { return in.Reruns, nil }),
	}
}

func lostPodRemoval(grace int64) metav1.DeleteOptions {
	return metav1.DeleteOptions{GracePeriodSeconds: &grace}
}

func newLostPodBuild(rec *brine.Recorder, res brine.Resources, lingers, put bool) (LostPodBuild, error) {
	pipeline := execPlainPipeline()
	if put {
		pipeline.Resources = atc.ResourceConfigs{{Name: "some-resource", Type: "time", Source: atc.Source{"location": "UTC"}}}
	}
	core, err := newExecCore(res, "some-team", "some-pipeline", pipeline)
	if err != nil {
		return LostPodBuild{}, err
	}
	rec.RegisterDisposer(core.Cancel)
	// A repeat waits two minutes for a pod that does not end, and three runs
	// of the command follow one another: the fixture outlives both.
	w, err := newLiveRuntimeWorkerWithin(core.DB, rec, 8*time.Minute)
	if err != nil {
		return LostPodBuild{}, err
	}
	// A repeat's pod may land on a node that has not pulled the image.
	w.Config.PodStartupTimeout, w.Config.PodSchedulingTimeout = time.Minute, time.Minute
	// A repeat is kept off the node that lost its pod, so the task must be
	// able to go to another: it tolerates what reserves the nodes approved
	// for the live fixtures, as the deployed web's step pods do.
	if w.Config.StepTolerations, err = lostPodTolerations(w); err != nil {
		return LostPodBuild{}, err
	}
	w = w.rebuild()

	plan := atc.Plan{ID: "lost-task", Task: &atc.TaskPlan{Name: "lost-task", Config: &atc.TaskConfig{
		Platform:  "linux",
		RootfsURI: "docker:///busybox:1.37.0",
		Run:       atc.TaskRunConfig{Path: "sh", Args: []string{"-c", lostPodScript}},
	}}}
	if lingers {
		plan.Task.Sidecars = []atc.SidecarSource{{Config: &atc.SidecarConfig{
			Name: lostPodLingerer, Image: "busybox:1.37.0",
			Command: []string{"sh", "-c", "trap '' TERM; while :; do sleep 1; done"},
		}}}
	}
	if put {
		_, err = core.DB.WorkerFactory.SaveWorker(atc.Worker{Name: w.DBWorker.Name(), Platform: "linux", Version: "1.2.3", State: string(db.WorkerStateRunning),
			ResourceTypes: []atc.WorkerResourceType{{Type: "time", Image: timeResourceImage, Version: "pinned-time"}}}, 0)
		if err != nil {
			return LostPodBuild{}, err
		}
		plan = atc.Plan{ID: "lost-put", Put: &atc.PutPlan{Name: "lost-put", Resource: "some-resource", Type: "time",
			TypeImage: atc.TypeImage{ImageRef: "docker:///" + timeResourceImage}, Source: atc.Source{"location": "UTC"},
			Inputs: &atc.InputsConfig{Specified: []string{}}}}
	}
	if started, err := core.Build.Start(plan); err != nil || !started {
		return LostPodBuild{}, fmt.Errorf("start the build: started=%t: %v", started, err)
	}

	workerDB := newExecWorkerDB(core.DB)
	pool := atcworker.NewPool(atcworker.DefaultFactory{DB: workerDB, K8sClientset: w.Clientset, K8sConfig: &w.Config, K8sExecutor: w.Executor}, workerDB)
	steps := engine.NewCoreStepFactory(pool, atcworker.NewStreamer(compression.NewGzipCompression()),
		core.DB.LockFactory, core.DB.TeamFactory, core.DB.BuildFactory, core.Caches, nil,
		atc.ContainerLimits{}, atc.ContainerLimits{}, 0, 0, 0, 0)
	// The web's own wiring (atccmd): the stepper wraps what is repeated, and
	// the build's pods are asked about through the runtime.
	return LostPodBuild{core: core, worker: w, lingers: lingers, put: put,
		engine: engine.NewEngine(
			engine.NewStepperFactory(steps, "http://jetbridge.test", nil, core.DB.WorkerFactory, core.DB.LockFactory, nil, core.Caches, nil),
			noop.Noop{}, nil, jetbridge.NewBuildPods(w.Clientset, w.Config)),
	}, nil
}

// lostPodWatch records every pod of the task the namespace shows.
type lostPodWatch struct {
	mu         sync.Mutex
	pods       []lostPodSight
	mostAtOnce int
	err        error
}

func (o *lostPodWatch) look(w WorkerReady) ([]corev1.Pod, error) {
	list, err := w.Clientset.CoreV1().Pods(w.Namespace).List(w.Ctx, metav1.ListOptions{LabelSelector: lostPodHandleLabel})
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	live := 0
	for i := range list.Items {
		pod := &list.Items[i]
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			live++
		}
		known := false
		for j := range o.pods {
			if o.pods[j].UID == pod.UID {
				known = true
				if o.pods[j].Node == "" {
					o.pods[j].Node = pod.Spec.NodeName
				}
			}
		}
		if !known {
			o.pods = append(o.pods, lostPodSight{UID: pod.UID, Name: pod.Name, Node: pod.Spec.NodeName, Repeat: pod.Labels[lostPodRepeatLabel]})
		}
	}
	if live > o.mostAtOnce {
		o.mostAtOnce = live
	}
	return list.Items, nil
}

func (o *lostPodWatch) took(uid types.UID) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := range o.pods {
		if o.pods[i].UID == uid {
			o.pods[i].Taken = true
		}
	}
}

// lose runs the build and takes the task's pod away, with deletion, each of
// the first times its command is running. The build then ends by itself.
func (in LostPodBuild) lose(rec *brine.Recorder, times int, deletion metav1.DeleteOptions) (LostPodOutcome, error) {
	w := in.worker
	out := LostPodOutcome{core: in.core}
	watch := &lostPodWatch{}
	ctx, cancel := context.WithCancel(w.Ctx)
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		in.engine.NewBuild(in.core.Build).Run(ctx)
	}()
	joined := false
	defer func() {
		cancel()
		if !joined {
			select {
			case <-done:
			case <-time.After(30 * time.Second):
			}
		}
	}()
	watching := make(chan struct{})
	stopWatching := make(chan struct{})
	go func() {
		defer close(watching)
		for {
			if _, err := watch.look(w); err != nil && ctx.Err() == nil {
				watch.mu.Lock()
				watch.err = err
				watch.mu.Unlock()
			}
			select {
			case <-stopWatching:
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()

	taken := map[types.UID]bool{}
	var first *corev1.Pod
	for n := 1; n <= times; n++ {
		pod, err := in.awaitRunningCommand(watch, done, n, taken)
		if err != nil {
			close(stopWatching)
			<-watching
			return out, err
		}
		if first == nil {
			first = pod
		}
		uid := pod.UID
		deletion.Preconditions = &metav1.Preconditions{UID: &uid}
		if err := w.Clientset.CoreV1().Pods(w.Namespace).Delete(w.Ctx, pod.Name, deletion); err != nil {
			close(stopWatching)
			<-watching
			return out, fmt.Errorf("take pod %s away: %w", pod.Name, err)
		}
		taken[uid] = true
		watch.took(uid)
		fmt.Printf("took the step's pod %s/%s UID %s on node %s away (run %d)\n", w.Namespace, pod.Name, uid, pod.Spec.NodeName, n)
	}
	if in.lingers {
		// Whatever the build decides, the pod that does not end is removed
		// with the scenario.
		name, uid := first.Name, first.UID
		TrackDisposer(rec, "the pod that does not end "+name, func() error {
			return releasedIfGone(w.Clientset.CoreV1().Pods(w.Namespace).Delete(context.Background(), name,
				metav1.DeleteOptions{GracePeriodSeconds: new(int64), Preconditions: &metav1.Preconditions{UID: &uid}}))
		})
	}

	select {
	case <-done:
		joined = true
	case <-w.Ctx.Done():
		close(stopWatching)
		<-watching
		return out, fmt.Errorf("the build did not end: %w", w.Ctx.Err())
	}
	// One more look, so that the pod the build ended with is counted.
	_, lookErr := watch.look(w)
	close(stopWatching)
	<-watching
	if lookErr != nil {
		return out, lookErr
	}
	if watch.err != nil {
		return out, fmt.Errorf("the step's pods could not be watched throughout: %w", watch.err)
	}
	out.Pods, out.MostAtOnce = watch.pods, watch.mostAtOnce

	if _, err := in.core.Build.Reload(); err != nil {
		return out, err
	}
	out.Status = in.core.Build.Status()
	var err error
	if out.Log, err = in.core.log(); err != nil {
		return out, err
	}
	if out.Errors, err = in.core.errorMessages(); err != nil {
		return out, err
	}
	_, published, err := in.core.Build.Resources()
	if err != nil {
		return out, err
	}
	for _, output := range published {
		out.Published = append(out.Published, fmt.Sprintf("%s %v", output.Name, output.Version))
	}
	finishes, err := in.core.finishes(event.EventTypeFinishPut)
	if err != nil {
		return out, err
	}
	for _, finish := range finishes {
		out.PutFinishes = append(out.PutFinishes, finish.ExitStatus)
	}
	if err = in.core.DB.Conn.QueryRow(`SELECT count(*) FROM builds WHERE interrupted_build_id = $1`, in.core.Build.ID()).Scan(&out.Reruns); err != nil {
		return out, err
	}
	nodes, err := w.Clientset.CoreV1().Nodes().List(w.Ctx, metav1.ListOptions{})
	if err != nil {
		return out, err
	}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if node.Name == first.Spec.NodeName || node.Spec.Unschedulable || !lostPodNodeReady(node) {
			continue
		}
		out.Others = append(out.Others, node.Name)
	}
	sort.Strings(out.Others)
	if in.lingers {
		left, err := w.Clientset.CoreV1().Pods(w.Namespace).Get(w.Ctx, first.Name, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return out, err
		}
		if err == nil {
			out.Left = left
		}
	}
	fmt.Printf("the build ended %s; pods of the step: %+v; most at once %d; other nodes %v; errors %q\n", out.Status, out.Pods, out.MostAtOnce, out.Others, out.Errors)
	fmt.Printf("the step's log:\n%s\n", out.Log)
	return out, nil
}

// awaitRunningCommand returns the task's pod once the command's n-th start
// is in the build's log and a pod that was not taken before is running it.
func (in LostPodBuild) awaitRunningCommand(watch *lostPodWatch, done <-chan struct{}, n int, taken map[types.UID]bool) (*corev1.Pod, error) {
	w := in.worker
	for {
		log, err := in.core.log()
		if err != nil {
			return nil, err
		}
		// A put's command says nothing of its start and is over at once, so
		// its pod is taken when the cluster first shows it bound to a node,
		// before its container runs. The web is waiting to exec into it, and
		// may have done so by the time the pod is gone: either way the pod
		// is lost before the put could be said to have finished.
		if in.put || strings.Count(log, lostPodStarted) >= n {
			pods, err := watch.look(w)
			if err != nil {
				return nil, err
			}
			for i := range pods {
				if taken[pods[i].UID] || pods[i].DeletionTimestamp != nil {
					continue
				}
				if in.put && pods[i].Spec.NodeName != "" && pods[i].Status.Phase == corev1.PodPending {
					return pods[i].DeepCopy(), nil
				}
				if in.put && pods[i].Status.Phase != corev1.PodPending {
					return nil, fmt.Errorf("the put's pod was first met %s: too late to take it before its command", pods[i].Status.Phase)
				}
				if !in.put && pods[i].Status.Phase == corev1.PodRunning {
					return pods[i].DeepCopy(), nil
				}
			}
		}
		select {
		case <-done:
			errored, _ := in.core.errorMessages()
			return nil, fmt.Errorf("the build ended before start %d of the command was met running; log %q, errors %q", n, log, errored)
		case <-w.Ctx.Done():
			return nil, fmt.Errorf("start %d of the command was never met running: %w", n, w.Ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// lostPodTolerations are the tolerations of the NoSchedule taints that
// reserve the nodes approved for the live fixtures (reservationTolerations),
// each once.
func lostPodTolerations(w WorkerReady) ([]corev1.Toleration, error) {
	nodes, err := w.Clientset.CoreV1().Nodes().List(w.Ctx, metav1.ListOptions{LabelSelector: liveArtifactApproval + "=approved"})
	if err != nil {
		return nil, err
	}
	var tolerations []corev1.Toleration
	for i := range nodes.Items {
		for _, toleration := range reservationTolerations(&nodes.Items[i]) {
			if !slices.Contains(tolerations, toleration) {
				tolerations = append(tolerations, toleration)
			}
		}
	}
	return tolerations, nil
}

func lostPodNodeReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// podsInTurn is how many pods the cluster showed for the step, once it holds
// that no two of them were not terminal at one time and that each after the
// first is a repeat carrying its number.
func (in LostPodOutcome) podsInTurn() (int, error) {
	if in.MostAtOnce > 1 {
		return 0, fmt.Errorf("%d pods of the step were not terminal at one time: %+v", in.MostAtOnce, in.Pods)
	}
	for i, pod := range in.Pods {
		want := ""
		if i > 0 {
			want = fmt.Sprint(i)
		}
		if pod.Repeat != want {
			return 0, fmt.Errorf("pod %d of the step carries repeat %q, want %q: %+v", i+1, pod.Repeat, want, in.Pods)
		}
	}
	return len(in.Pods), nil
}

// checkLostPodPublication requires the build to have published exactly one
// version, and exactly one put to have finished, successfully.
func checkLostPodPublication(in LostPodOutcome) error {
	if len(in.Published) != 1 {
		return fmt.Errorf("the build published %d versions, want 1: %v", len(in.Published), in.Published)
	}
	if len(in.PutFinishes) != 1 || in.PutFinishes[0] != 0 {
		return fmt.Errorf("the build reports puts finishing with %v, want one that exited 0", in.PutFinishes)
	}
	return nil
}

// checkLostPodPlacement requires each repeat's pod to be on a node that lost
// no earlier pod of the task when a node other than the first lost one was
// Ready and schedulable, and lets it back where there was none.
func checkLostPodPlacement(in LostPodOutcome) error {
	if len(in.Pods) < 2 {
		return fmt.Errorf("the task was not run again: %+v", in.Pods)
	}
	lost := map[string]bool{}
	for i, pod := range in.Pods {
		if pod.Node == "" {
			return fmt.Errorf("pod %d of the task was never seen on a node: %+v", i+1, in.Pods)
		}
		if i > 0 && lost[pod.Node] {
			// Back on a lost node: only when every other node was lost too,
			// or there is no other.
			for _, other := range in.Others {
				if !lost[other] {
					return fmt.Errorf("repeat %d ran on node %s, which lost an earlier pod, while node %s could take it: %+v", i, pod.Node, other, in.Pods)
				}
			}
		}
		if pod.Taken {
			lost[pod.Node] = true
		}
	}
	return nil
}

// checkLostPodLeft requires the pod the scenario deleted to be there still,
// the same pod, being deleted, not terminal and not forced, with its sidecar
// running, and no other pod to have been made for the task.
func checkLostPodLeft(in LostPodOutcome) error {
	if len(in.Pods) != 1 {
		return fmt.Errorf("the cluster showed %d pods of the task, want the one that is being deleted: %+v", len(in.Pods), in.Pods)
	}
	left := in.Left
	if left == nil {
		return fmt.Errorf("the pod that was being deleted is gone: it was forced away, or it ended")
	}
	if left.UID != in.Pods[0].UID {
		return fmt.Errorf("the task's pod was replaced: UID %s, was %s", left.UID, in.Pods[0].UID)
	}
	if left.DeletionTimestamp == nil || left.Status.Phase != corev1.PodRunning {
		return fmt.Errorf("the pod is %s (being deleted: %t), want Running and being deleted", left.Status.Phase, left.DeletionTimestamp != nil)
	}
	if grace := left.DeletionGracePeriodSeconds; grace == nil || *grace != lostPodLingererGrace {
		return fmt.Errorf("the pod's deletion grace is %v, want the %ds it was deleted with: something deleted it again", grace, lostPodLingererGrace)
	}
	for _, status := range left.Status.ContainerStatuses {
		if status.Name == lostPodLingerer && status.State.Running != nil {
			return nil
		}
	}
	return fmt.Errorf("the pod's %s container is not running: %+v", lostPodLingerer, left.Status.ContainerStatuses)
}
