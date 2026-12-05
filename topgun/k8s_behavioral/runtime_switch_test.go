package behavioral_test

import (
	"context"
	"embed"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"
	"github.com/onsi/gomega/gexec"
	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// The production deployment runs stepRuntime job and stepPrivilege any, so
// three 0.4.6 changes have no live home there: the reaper collecting step Jobs
// under exec, the reaper's quiet report of a Role without batch/jobs, and the
// granted privilege mode. These specs move this proc's deployment through
// them with helm upgrades and put it back as the suite set it.
//
// One Ordered container, two upgrades: to job + granted (BeforeAll), then back
// to the suite's own values, which is exec + any, in the middle of the switch
// spec. AfterAll repeats the second if a failure left the deployment elsewhere.

const (
	grantedJob    = "granted-job"
	ungrantedJob  = "ungranted-job"
	grantedType   = "priv-mock"
	ungrantedType = "priv-mock-ungranted"

	taskGrantName  = "beh-granted-task"
	checkGrantName = "beh-granted-check"

	// holdPolicyName is the ValidatingAdmissionPolicy that keeps the web's
	// ServiceAccount from deleting one pipeline's step Jobs. It holds the
	// Jobs a job-runtime web leaves through the helm upgrade: the upgrade
	// gives the Role list and delete before the old web is gone, and the old
	// web would collect them itself.
	holdPolicyName = "k8s-beh-hold-step-jobs"

	deployedBase       = "base"
	deployedJobGranted = "job-granted"
	deployedUnknown    = "unknown"
)

var _ = Describe("0.4.6 step runtime and privilege mode, through the chart", Ordered, func() {
	var (
		// privPipeline is the pipeline the job-granted deployment's grants
		// name. A grant binds a pipeline's name, so it is chosen before the
		// upgrade and the privilege spec sets it as its pipelineName.
		privPipeline string
		// deployed is what this proc's chart release currently holds.
		deployed string
		// savedRoleRules is the pod-manager Role's rules while a spec has
		// taken batch/jobs out of it; nil otherwise.
		savedRoleRules []rbacv1.PolicyRule
		// holdPipeline is the pipeline whose step Jobs the hold policy
		// protects, for AfterAll to clear what a failure left.
		holdPipeline string
	)

	ensureDeployed := func(want string) {
		GinkgoHelper()
		if deployed == want {
			return
		}
		var sets []string
		if want == deployedJobGranted {
			sets = []string{
				"kubernetes.stepRuntime=job",
				"kubernetes.stepPrivilege=granted",
				"kubernetes.stepPodGrants[0].name=" + taskGrantName,
				"kubernetes.stepPodGrants[0].owner=main/" + privPipeline + "/" + grantedJob,
				"kubernetes.stepPodGrants[0].privileged=true",
				"kubernetes.stepPodGrants[1].name=" + checkGrantName,
				"kubernetes.stepPodGrants[1].owner=main/" + privPipeline + "/resource-type/" + grantedType,
				"kubernetes.stepPodGrants[1].privileged=true",
			}
		}
		deployed = deployedUnknown
		upgradeConcourse(sets...)
		deployed = want
	}

	BeforeAll(func() {
		privPipeline = randomPipelineName()
		deployed = deployedBase
		expectLauncherInImage(envOr("CONCOURSE_IMAGE", "concourse-local:latest"))
		ensureDeployed(deployedJobGranted)
	})

	// Before AfterAll, which replaces the web pod whose log tells why.
	JustAfterEach(dumpWebPodLogsOnFailure)

	AfterAll(func() {
		removeHoldPolicy()
		if savedRoleRules != nil {
			restorePodManagerRules(savedRoleRules)
			savedRoleRules = nil
		}
		if holdPipeline != "" {
			deleteStepJobsOfPipeline(holdPipeline)
		}
		if privPipeline != "" {
			// The suite's AfterEach deletes pods only; a Job of the job
			// runtime outlives its pod.
			deleteStepJobsOfPipeline(privPipeline)
		}
		ensureDeployed(deployedBase)
	})

	It("admits privilege under granted only through a grant that declares it", func() {
		ensureDeployed(deployedJobGranted)
		pipelineName = privPipeline

		By("the web logs the mode and its privileged grants at startup")
		line := webLogLine("step-privilege-mode")
		Expect(line).To(ContainSubstring(`"mode":"granted"`))
		Expect(line).To(ContainSubstring(taskGrantName + "=main/" + privPipeline + "/" + grantedJob))
		Expect(line).To(ContainSubstring(checkGrantName + "=main/" + privPipeline + "/resource-type/" + grantedType))

		privilegeConfig := runtimeSwitchConfig("step-privilege.yml")
		for _, name := range []string{grantedType, ungrantedType, grantedJob, ungrantedJob} {
			Expect(privilegeConfig).To(ContainSubstring("- name: "+name+"\n"), "the config names %s, as the grants do", name)
		}
		pipelineFile := writePipelineFile("step-privilege.yml", privilegeConfig)
		setAndUnpausePipeline(pipelineFile)

		By("a privileged task of the granted job runs privileged: it mounts a tmpfs")
		granted := recordStepObjects(fmt.Sprintf("concourse.ci/pipeline=%s,concourse.ci/job=%s,concourse.ci/type=task", pipelineName, grantedJob))
		triggerJob(grantedJob)
		session := waitForBuildAndWatch(grantedJob)
		Expect(session).To(gexec.Exit(0))
		Expect(session.Out).To(gbytes.Say("privileged-mount-ok"))
		grantedPods, grantedJobs := granted()
		Expect(grantedJobs).ToNot(BeEmpty(), "the job step runtime runs the task as a Job")
		Expect(grantedPods).ToNot(BeEmpty())
		for _, pod := range grantedPods {
			main := containerByName(&pod, "main")
			Expect(main).ToNot(BeNil(), "pod %s has no main container", pod.Name)
			Expect(main.SecurityContext).ToNot(BeNil())
			Expect(main.SecurityContext.Privileged).To(HaveValue(BeTrue()), "pod %s main is not privileged", pod.Name)
		}

		By("a privileged task of a job no grant names fails naming its owner, and makes no pod or Job")
		ungranted := recordStepObjects(fmt.Sprintf("concourse.ci/pipeline=%s,concourse.ci/job=%s,concourse.ci/type=task", pipelineName, ungrantedJob))
		triggerJob(ungrantedJob)
		session = waitForBuildAndWatch(ungrantedJob)
		output := string(session.Out.Contents()) + string(session.Err.Contents())
		Expect(session.ExitCode()).ToNot(Equal(0))
		Expect(output).To(ContainSubstring(`container "main" is privileged`))
		Expect(output).To(ContainSubstring("--kubernetes-step-privilege=granted"))
		Expect(output).To(ContainSubstring("Owner main/" + pipelineName + "/" + ungrantedJob + " has no step pod grant"))
		Expect(output).ToNot(ContainSubstring("ungranted-task-ran"))
		refusedPods, refusedJobs := ungranted()
		Expect(refusedPods).To(BeEmpty())
		Expect(refusedJobs).To(BeEmpty())

		By("a privileged one-off is refused: main/one-off holds no grant")
		oneOff := recordStepObjects("concourse.ci/type=task,!concourse.ci/pipeline")
		taskFile := writeTaskFile("privileged-one-off.yml", runtimeSwitchConfig("privileged-one-off.yml"))
		session = fly.Start("execute", "-p", "-c", taskFile)
		Eventually(session, 3*time.Minute).Should(gexec.Exit())
		output = string(session.Out.Contents()) + string(session.Err.Contents())
		Expect(session.ExitCode()).ToNot(Equal(0))
		Expect(output).To(ContainSubstring("Owner main/one-off has no step pod grant"))
		Expect(output).ToNot(ContainSubstring("privileged-one-off-ran"))
		oneOffPods, oneOffJobs := oneOff()
		Expect(oneOffPods).To(BeEmpty())
		Expect(oneOffJobs).To(BeEmpty())

		By("a privileged resource type's check runs privileged under its resource-type grant")
		checks := recordStepObjects("concourse.ci/type=check")
		newMockVersion("granted-res", "granted")
		checkPods, _ := checks()
		var granteds []corev1.Pod
		for _, pod := range checkPods {
			if pod.Annotations["concourse.dev/step-pod-grant"] == checkGrantName {
				granteds = append(granteds, pod)
			}
		}
		Expect(granteds).ToNot(BeEmpty(), "no check pod was annotated with grant %q", checkGrantName)
		for _, pod := range granteds {
			Expect(privilegedContainers(&pod)).ToNot(BeEmpty(), "check pod %s holds no privilege", pod.Name)
		}

		By("a privileged resource type no grant names cannot run its check")
		session = fly.Start("check-resource", "-r", inPipeline("ungranted-res"))
		Eventually(session, 3*time.Minute).Should(gexec.Exit())
		output = string(session.Out.Contents()) + string(session.Err.Contents())
		Expect(session.ExitCode()).ToNot(Equal(0))
		Expect(output).To(ContainSubstring("Owner main/" + pipelineName + "/resource-type/" + ungrantedType + " has no step pod grant"))
	})

	It("sends step pods to a step channel of its own, which they verify under the trust anchor the web logs", func() {
		ensureDeployed(deployedJobGranted)
		pipelineName = privPipeline

		By("the web says where its step channel listens and under which trust anchor")
		line := webLogLine("step-channel-listening")
		anchor := stepChannelAnchorLogged(line)
		Expect(line).To(ContainSubstring(`"step_envelope_url_scheme":"https"`), "the chart sends step pods to the step channel")

		By("the step channel has a ClusterIP Service of its own, and the web's Service does not carry its port")
		service := stepChannelService()
		Expect(service.Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))
		Expect(service.Spec.Ports).To(HaveLen(1))
		Expect(fmt.Sprint(service.Spec.Ports[0].Port)).To(Equal(stepChannelPort))
		web, err := kubeClient.CoreV1().Services(config.Namespace).Get(context.Background(), strings.TrimSuffix(service.Name, "-step"), metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		for _, port := range web.Spec.Ports {
			Expect(fmt.Sprint(port.Port)).ToNot(Equal(stepChannelPort))
		}
		Expect(line).To(ContainSubstring(`"host":"`+service.Name+"."+config.Namespace+`.svc"`), "the web's certificate names the step channel Service")

		By("the listener speaks TLS and serves the step pod routes, and nothing else of the web")
		expectStepPodRoutes("https", stepChannelPort, http.StatusUnauthorized)
		for _, path := range []string{"/", "/api/v1/info", "/sky/login"} {
			Expect(webStatus("https", stepChannelPort, http.MethodGet, path)).To(Equal(http.StatusNotFound), "GET %s on the step channel", path)
		}

		By("the web's own port still serves the step pod routes, to step pods created before")
		expectStepPodRoutes("http", webHTTPPort, http.StatusUnauthorized)

		By("a check fetches its envelope over the step channel, under the anchor the web logged, and succeeds")
		pipelineFile := writePipelineFile("step-privilege.yml", runtimeSwitchConfig("step-privilege.yml"))
		setAndUnpausePipeline(pipelineFile)
		checks := recordStepObjects("concourse.ci/type=check")
		newMockVersion("granted-res", "step-channel")
		_, checkJobs := checks()
		Expect(checkJobs).ToNot(BeEmpty(), "the check ran as no step Job")
		for _, job := range checkJobs {
			expectStepJobVerifiesTheWeb(job, service.Name+"."+config.Namespace+".svc:"+stepChannelPort, anchor)
		}
	})

	It("collects under exec the step Jobs a job deployment left, and reports a Role without batch/jobs once", func() {
		// A retried attempt starts where the first did. The Role goes back
		// first: an attempt that failed after the switch saved the exec rules,
		// and the upgrade below must be what sets the job rules.
		if savedRoleRules != nil {
			restorePodManagerRules(savedRoleRules)
			savedRoleRules = nil
		}
		removeHoldPolicy()
		ensureDeployed(deployedJobGranted)
		holdPipeline = pipelineName
		serviceAccount := webServiceAccount()

		By("holding every step Job of this pipeline from the web's deletes")
		applyHoldPolicy(serviceAccount, pipelineName, "")

		pipelineFile := writePipelineFile("runtime-switch.yml", runtimeSwitchConfig("runtime-switch.yml"))
		setAndUnpausePipeline(pipelineFile)

		By("under job, a finished step and three aborted ones leave their Jobs")
		triggerJob("leave")
		session := waitForBuildAndWatch("leave")
		Expect(session).To(gexec.Exit(0))
		Expect(session.Out).To(gbytes.Say("left-behind"))

		// The held step is created between two freed ones, so a pass that
		// walks them in creation order, or its reverse, meets a freed one
		// after the held one: a pass that stopped there would leave it.
		for _, job := range []string{"freed-before", "held", "freed-after"} {
			triggerJob(job)
			waitForPodWithLabel(fmt.Sprintf("concourse.ci/pipeline=%s,concourse.ci/job=%s,concourse.ci/type=task", pipelineName, job), corev1.PodRunning)
			if job == "held" {
				By("under job, fly intercept into a running step is refused, saying how to reach its pod")
				expectInterceptRefused("held", "hold")
			}
			fly.Run("abort-build", "-j", inPipeline(job), "-b", "1")
			Eventually(func() string {
				rows := flyTable("builds", "-j", inPipeline(job))
				if len(rows) == 0 {
					return ""
				}
				return rows[0]["status"]
			}, 2*time.Minute, time.Second).Should(Equal("aborted"), "build %s/1", job)
		}

		// Keyed by the Concourse job label, which build 240 showed on real
		// step Jobs and pods; each job here runs one task.
		left := map[string]types.UID{}
		for _, job := range stepJobsOfPipeline(pipelineName) {
			Expect(job.Labels["concourse.ci/runtime"]).To(Equal("job"), "Job %s", job.Name)
			if job.Labels["concourse.ci/type"] == "task" {
				left[job.Labels["concourse.ci/job"]] = job.UID
			}
		}
		for _, job := range []string{"leave", "freed-before", "held", "freed-after"} {
			Expect(left).To(HaveKey(job))
		}
		allLeft := []types.UID{left["leave"], left["freed-before"], left["held"], left["freed-after"]}
		leftUIDs := func(g Gomega) []types.UID {
			uids, err := stepJobUIDsOfPipeline(pipelineName)
			g.Expect(err).ToNot(HaveOccurred())
			return uids
		}
		Consistently(leftUIDs, 25*time.Second, time.Second).Should(ContainElements(allLeft),
			"the job runtime's web collected a held step Job")
		holdPods := getPods(fmt.Sprintf("concourse.ci/worker,concourse.ci/pipeline=%s,concourse.ci/job=held,concourse.ci/type=task", pipelineName))
		Expect(holdPods).To(HaveLen(1), "the held step's pod")
		holdPod := holdPods[0].Name

		By("switching the step runtime back to exec")
		ensureDeployed(deployedBase)
		Expect(leftUIDs(Default)).To(ContainElements(allLeft))

		By("the chart's exec Role lets the web list and delete step Jobs, and nothing more")
		for _, verb := range []string{"list", "delete"} {
			Expect(serviceAccountMay(serviceAccount, verb, "batch", "jobs")).To(BeTrue(), "batch/jobs %s under exec", verb)
		}
		for _, verb := range []string{"get", "watch", "create", "update", "patch"} {
			Expect(serviceAccountMay(serviceAccount, verb, "batch", "jobs")).To(BeFalse(), "batch/jobs %s under exec", verb)
		}

		By("one step Job the web cannot delete does not stop the pass: the others are collected")
		// Only what the web logs once the hold is narrowed is evidence about
		// the narrowed passes; earlier passes refused every Job.
		narrowedAt := len(currentWebPodLog())
		applyHoldPolicy(serviceAccount, pipelineName, "held")
		for _, job := range []string{"leave", "freed-before", "freed-after"} {
			Eventually(leftUIDs, 3*time.Minute, time.Second).ShouldNot(ContainElement(left[job]), "step Job of %s", job)
		}
		for _, job := range []string{"leave", "freed-before", "freed-after"} {
			Eventually(func(g Gomega) []corev1.Pod {
				pods, err := podsWithLabel(fmt.Sprintf("concourse.ci/worker,concourse.ci/pipeline=%s,concourse.ci/job=%s", pipelineName, job))
				g.Expect(err).ToNot(HaveOccurred())
				return pods
			}, 3*time.Minute, time.Second).Should(BeEmpty(), "pods of %s", job)
		}
		Consistently(leftUIDs, 25*time.Second, time.Second).Should(ContainElement(left["held"]))
		Eventually(func(g Gomega) string {
			return webPodLogSince(g, narrowedAt)
		}, time.Minute, time.Second).Should(MatchRegexp(`failed-to-delete-pod"[^\n]*"pod":"`+holdPod+`"`),
			"the refused delete is logged and left for the next pass")

		By("an older chart's Role, with no batch/jobs at all, is reported once at info")
		Expect(currentWebPodLog()).ToNot(ContainSubstring(`step-jobs-not-collected"`))
		savedRoleRules = stripStepJobRules()
		Eventually(func(g Gomega) bool {
			return serviceAccountMayG(g, serviceAccount, "list", "batch", "jobs")
		}, time.Minute, time.Second).Should(BeFalse())
		notes := func(g Gomega) int {
			return strings.Count(webPodLogSince(g, 0), `step-jobs-not-collected"`)
		}
		Eventually(notes, time.Minute, time.Second).Should(Equal(1))
		// Three passes or more: the note is not repeated, and no pass errors on
		// the step Jobs it can no longer list or delete.
		Consistently(notes, 35*time.Second, time.Second).Should(Equal(1))
		webLog := currentWebPodLog()
		Expect(webLog).To(MatchRegexp(`"level":"info"[^\n]*step-jobs-not-collected"`))
		Expect(webLog).ToNot(ContainSubstring(`failed-to-list-step-jobs"`))
		afterNote := webLog[strings.Index(webLog, `step-jobs-not-collected"`):]
		afterNote = afterNote[strings.Index(afterNote, "\n")+1:]
		Expect(afterNote).ToNot(ContainSubstring(`failed-to-delete-pod"`))
		Expect(afterNote).ToNot(ContainSubstring(`failed-to-cleanup-completed-pod"`))
		Expect(leftUIDs(Default)).To(ContainElement(left["held"]))

		By("restoring the chart's Role and lifting the hold")
		restorePodManagerRules(savedRoleRules)
		savedRoleRules = nil
		Eventually(func(g Gomega) bool {
			return serviceAccountMayG(g, serviceAccount, "delete", "batch", "jobs")
		}, time.Minute, time.Second).Should(BeTrue())
		removeHoldPolicy()

		By("the exec web collects the last step Job and its pod")
		Eventually(leftUIDs, 3*time.Minute, time.Second).Should(BeEmpty())
		waitForNoConcourseWorkloadPods()
		holdPipeline = ""
	})
})

// runtimeSwitchConfigs are the configs the specs here set. They are files,
// not literals, so the unit tier can hold them to the API's validation
// (atc/configvalidate/k8s_behavioral_configs_test.go): this tier only runs in
// CI, and a config the API refuses fails it there, deep into a run.
//
//go:embed testdata/runtime-switch/*.yml
var runtimeSwitchConfigs embed.FS

func runtimeSwitchConfig(name string) string {
	GinkgoHelper()
	content, err := runtimeSwitchConfigs.ReadFile("testdata/runtime-switch/" + name)
	Expect(err).ToNot(HaveOccurred())
	for _, marker := range runtimeSwitchMarkers {
		Expect(string(content)).ToNot(ContainSubstring(marker),
			"%s writes the marker %q literally: fly echoes the command line, so the marker would show up whether or not it ran", name, marker)
	}
	return string(content)
}

// runtimeSwitchMarkers are the strings the specs here look for, or look for
// the absence of, in build output as proof a command ran. Each is built by the
// shell in the configs (atc/configvalidate/k8s_behavioral_configs_test.go
// holds the same list).
var runtimeSwitchMarkers = []string{"privileged-mount-ok", "ungranted-task-ran", "privileged-one-off-ran", "left-behind"}

// upgradeConcourse runs the suite's helm upgrade with extra values and waits
// until the new web is the only web and answers.
func upgradeConcourse(sets ...string) {
	GinkgoHelper()
	image := envOr("CONCOURSE_IMAGE", "concourse-local:latest")
	chartPath := filepath.Join(mustRepoRoot(), "deploy", "chart")
	helmDeployConcourse(config.Kubeconfig, config.Namespace, chartPath, image, sets...)
	waitForWebRollout()
	waitForAPI(config.ATCURL, 5*time.Minute)
}

// waitForWebRollout waits until the web Deployment's rollout is over and its
// old pod is gone, terminating included, so only the new web's process runs.
// helmDeployConcourse's own wait can be satisfied by the old pod.
func waitForWebRollout() {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		deployments, err := kubeClient.AppsV1().Deployments(config.Namespace).List(context.Background(), metav1.ListOptions{})
		g.Expect(err).ToNot(HaveOccurred())
		var found int
		for _, deployment := range deployments.Items {
			if deployment.Spec.Template.Labels["app.kubernetes.io/component"] != "web" {
				continue
			}
			found++
			want := int32(1)
			if deployment.Spec.Replicas != nil {
				want = *deployment.Spec.Replicas
			}
			g.Expect(deployment.Status.ObservedGeneration).To(BeNumerically(">=", deployment.Generation))
			g.Expect(deployment.Status.UpdatedReplicas).To(Equal(want))
			g.Expect(deployment.Status.AvailableReplicas).To(Equal(want))
			g.Expect(deployment.Status.Replicas).To(Equal(want))
			pods, err := podsWithLabel("app.kubernetes.io/component=web")
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(pods).To(HaveLen(int(want)))
		}
		g.Expect(found).To(Equal(1), "web Deployments")
	}, 6*time.Minute, 2*time.Second).Should(Succeed())
}

// podsWithLabel lists the namespace's pods matching labelSelector, answering
// an API error rather than failing the spec, for polled closures.
func podsWithLabel(labelSelector string) ([]corev1.Pod, error) {
	pods, err := kubeClient.CoreV1().Pods(config.Namespace).List(context.Background(),
		metav1.ListOptions{LabelSelector: labelSelector})
	if err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// webPodLogOf is one web pod's web container log since its process started.
func webPodLogOf(podName string) (string, error) {
	raw, err := kubeClient.CoreV1().Pods(config.Namespace).GetLogs(podName, &corev1.PodLogOptions{
		Container: "concourse-web",
	}).DoRaw(context.Background())
	return string(raw), err
}

// webPodLog is the one web pod's whole log. Specs here run after
// waitForWebRollout, so a second web pod is an error.
func webPodLog() (string, error) {
	pods, err := podsWithLabel("app.kubernetes.io/component=web")
	if err != nil {
		return "", err
	}
	if len(pods) != 1 {
		return "", fmt.Errorf("want one web pod, found %d", len(pods))
	}
	return webPodLogOf(pods[0].Name)
}

// webPodLogSince is the web pod's log from byte offset on, for polled
// closures: an error fails only this poll.
func webPodLogSince(g Gomega, offset int) string {
	webLog, err := webPodLog()
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(len(webLog)).To(BeNumerically(">=", offset), "the web log is shorter than before: another web process?")
	return webLog[offset:]
}

// currentWebPod is the one web pod. Specs here run after waitForWebRollout.
func currentWebPod() corev1.Pod {
	GinkgoHelper()
	pods := getPods("app.kubernetes.io/component=web")
	Expect(pods).To(HaveLen(1), "web pods")
	return pods[0]
}

// currentWebPodLog is the web container's whole log since its process started.
func currentWebPodLog() string {
	GinkgoHelper()
	webLog, err := webPodLog()
	Expect(err).ToNot(HaveOccurred())
	return webLog
}

// webLogLine is the web's first log line holding message.
func webLogLine(message string) string {
	GinkgoHelper()
	var line string
	Eventually(func(g Gomega) string {
		for _, l := range strings.Split(webPodLogSince(g, 0), "\n") {
			if strings.Contains(l, message+`"`) {
				line = l
				return line
			}
		}
		return ""
	}, time.Minute, time.Second).ShouldNot(BeEmpty(), "the web never logged %s", message)
	return line
}

// dumpWebPodLogsOnFailure prints every web pod's whole log when the current
// spec failed. It runs as this container's JustAfterEach: the suite's
// AfterEach dump comes after AfterAll, which replaces the web pod.
func dumpWebPodLogsOnFailure() {
	if !CurrentSpecReport().Failed() || config.Kubeconfig == "" {
		return
	}
	pods, err := podsWithLabel("app.kubernetes.io/component=web")
	if err != nil {
		log.Printf("dumpWebPodLogsOnFailure: listing web pods: %v", err)
		return
	}
	for _, pod := range pods {
		webLog, err := webPodLogOf(pod.Name)
		if err != nil {
			log.Printf("dumpWebPodLogsOnFailure: log of %s: %v", pod.Name, err)
			continue
		}
		log.Printf("=== web pod %s full log for FAILED spec %q ===\n%s=== end web pod %s log ===",
			pod.Name, CurrentSpecReport().FullText(), webLog, pod.Name)
	}
}

// launcherPath is where the job step runtime's launcher init copies
// jb-launcher from, in the web's own image.
const launcherPath = "/usr/local/concourse/bin/jb-launcher"

// expectLauncherInImage fails, saying why, unless image holds jb-launcher.
// Without it every step of a stepRuntime=job deployment dies in its launcher
// init, and the specs fail far from the cause.
func expectLauncherInImage(image string) {
	GinkgoHelper()
	out, err := exec.Command("docker", "create", image).Output()
	Expect(err).ToNot(HaveOccurred(), "docker create %s", image)
	id := strings.TrimSpace(string(out))
	defer exec.Command("docker", "rm", id).Run()

	copyOut := exec.Command("docker", "cp", id+":"+launcherPath, "-")
	copyOut.Stdout = io.Discard
	var stderr strings.Builder
	copyOut.Stderr = &stderr
	if err := copyOut.Run(); err != nil {
		Fail(fmt.Sprintf("image %s has no %s, which a stepRuntime=job web copies into every step pod (%v: %s). "+
			"In CI the k8s-e2e/k8s-behavioral-tests task builds this image: the k8s-e2e pipeline must be re-set "+
			"from deploy/k8s-e2e-pipeline.yml, whose task copies jb-launcher in. Locally, rebuild the image "+
			"from Dockerfile.build (CONCOURSE_REBUILD_IMAGE=1).", image, launcherPath, err, strings.TrimSpace(stderr.String())))
	}
}

// webServiceAccount is the ServiceAccount the web pod runs as.
func webServiceAccount() string {
	GinkgoHelper()
	pod := currentWebPod()
	Expect(pod.Spec.ServiceAccountName).ToNot(BeEmpty())
	return pod.Spec.ServiceAccountName
}

func serviceAccountUser(serviceAccount string) string {
	return "system:serviceaccount:" + config.Namespace + ":" + serviceAccount
}

// serviceAccountMay asks the API server whether serviceAccount may verb the
// resource in the suite's namespace.
func serviceAccountMay(serviceAccount, verb, group, resource string) bool {
	GinkgoHelper()
	return serviceAccountMayG(Default, serviceAccount, verb, group, resource)
}

// serviceAccountMayG is serviceAccountMay asserting through g, so a polled
// closure retries an API error.
func serviceAccountMayG(g Gomega, serviceAccount, verb, group, resource string) bool {
	review, err := kubeClient.AuthorizationV1().SubjectAccessReviews().Create(context.Background(), &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   serviceAccountUser(serviceAccount),
			Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + config.Namespace, "system:authenticated"},
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: config.Namespace,
				Verb:      verb,
				Group:     group,
				Resource:  resource,
			},
		},
	}, metav1.CreateOptions{})
	g.Expect(err).ToNot(HaveOccurred())
	if err != nil {
		return false
	}
	return review.Status.Allowed
}

// podManagerRole is the chart's pod-manager Role, the web's namespaced grant.
func podManagerRole() *rbacv1.Role {
	GinkgoHelper()
	role, err := findPodManagerRole()
	Expect(err).ToNot(HaveOccurred())
	return role
}

// findPodManagerRole is podManagerRole answering an error, for polled closures.
func findPodManagerRole() (*rbacv1.Role, error) {
	roles, err := kubeClient.RbacV1().Roles(config.Namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var found []rbacv1.Role
	for _, role := range roles.Items {
		if strings.HasSuffix(role.Name, "-pod-manager") {
			found = append(found, role)
		}
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("want one pod-manager Role, found %d", len(found))
	}
	return &found[0], nil
}

func isStepJobRule(rule rbacv1.PolicyRule) bool {
	return slices.Contains(rule.APIGroups, "batch") && slices.Contains(rule.Resources, "jobs")
}

// stripStepJobRules takes the batch/jobs rule out of the pod-manager Role, as
// a chart older than the web renders it, and returns the rules it had.
func stripStepJobRules() []rbacv1.PolicyRule {
	GinkgoHelper()
	role := podManagerRole()
	saved := slices.Clone(role.Rules)
	before := len(role.Rules)
	role.Rules = slices.DeleteFunc(role.Rules, isStepJobRule)
	Expect(before-len(role.Rules)).To(Equal(1), "batch/jobs rules in the pod-manager Role")
	_, err := kubeClient.RbacV1().Roles(config.Namespace).Update(context.Background(), role, metav1.UpdateOptions{})
	Expect(err).ToNot(HaveOccurred())
	return saved
}

func restorePodManagerRules(rules []rbacv1.PolicyRule) {
	GinkgoHelper()
	Eventually(func() error {
		role, err := findPodManagerRole()
		if err != nil {
			return err
		}
		role.Rules = rules
		_, err = kubeClient.RbacV1().Roles(config.Namespace).Update(context.Background(), role, metav1.UpdateOptions{})
		return err
	}, time.Minute, time.Second).Should(Succeed())
}

// stepJobsOfPipeline lists the step Jobs (the worker's label: the reaper's own
// selector) labelled with pipeline's name.
func stepJobsOfPipeline(pipeline string) []batchv1.Job {
	GinkgoHelper()
	jobs, err := kubeClient.BatchV1().Jobs(config.Namespace).List(context.Background(), metav1.ListOptions{
		LabelSelector: "concourse.ci/worker,concourse.ci/pipeline=" + pipeline,
	})
	Expect(err).ToNot(HaveOccurred())
	return jobs.Items
}

// stepJobUIDsOfPipeline is the UIDs of stepJobsOfPipeline, answering an API
// error rather than failing the spec, for polled closures.
func stepJobUIDsOfPipeline(pipeline string) ([]types.UID, error) {
	jobs, err := kubeClient.BatchV1().Jobs(config.Namespace).List(context.Background(), metav1.ListOptions{
		LabelSelector: "concourse.ci/worker,concourse.ci/pipeline=" + pipeline,
	})
	if err != nil {
		return nil, err
	}
	uids := []types.UID{}
	for _, job := range jobs.Items {
		uids = append(uids, job.UID)
	}
	return uids, nil
}

// deleteStepJobsOfPipeline deletes, as the suite's admin, the Jobs a failed
// spec left, so the next specs on this cluster start without them.
func deleteStepJobsOfPipeline(pipeline string) {
	propagation := metav1.DeletePropagationBackground
	_ = kubeClient.BatchV1().Jobs(config.Namespace).DeleteCollection(context.Background(),
		metav1.DeleteOptions{PropagationPolicy: &propagation},
		metav1.ListOptions{LabelSelector: "concourse.ci/pipeline=" + pipeline})
}

// applyHoldPolicy refuses every delete, by the web's ServiceAccount, of a Job
// labelled with pipeline's name (and, when onlyJob is set, with that job
// name), and waits until the API server enforces exactly that. The refusal is
// 422 Invalid, not 403: a refusal the reaper must log as an error and step
// past, distinct from the Forbidden of a Role without batch/jobs, which it
// reports once and keeps quiet about. Applying it again replaces it.
func applyHoldPolicy(serviceAccount, pipeline, onlyJob string) {
	GinkgoHelper()
	held := fmt.Sprintf("has(oldObject.metadata.labels) && "+
		"'concourse.ci/pipeline' in oldObject.metadata.labels && oldObject.metadata.labels['concourse.ci/pipeline'] == '%s'", pipeline)
	if onlyJob != "" {
		held += fmt.Sprintf(" && 'concourse.ci/job' in oldObject.metadata.labels && oldObject.metadata.labels['concourse.ci/job'] == '%s'", onlyJob)
	}
	manifest := fmt.Sprintf(`
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: %[1]s
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
    - apiGroups: ["batch"]
      apiVersions: ["v1"]
      operations: ["DELETE"]
      resources: ["jobs"]
  matchConditions:
  - name: web-service-account
    expression: "request.userInfo.username == '%[2]s'"
  validations:
  - expression: "!(%[3]s)"
    reason: Invalid
    message: "held by the k8s-behavioral runtime switch spec"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: %[1]s
spec:
  policyName: %[1]s
  validationActions: [Deny]
`, holdPolicyName, serviceAccountUser(serviceAccount), held)
	apply := exec.Command("kubectl", "--kubeconfig", config.Kubeconfig, "apply", "-f", "-")
	apply.Stdin = strings.NewReader(manifest)
	apply.Stdout = os.Stderr
	apply.Stderr = os.Stderr
	Expect(apply.Run()).To(Succeed())

	// Canary Jobs of the pipeline, unknown to the reaper (no worker label),
	// show when the policy in force is this one: a dry-run delete as the web's
	// ServiceAccount is refused for a held step, and admitted for another.
	impersonated := rest.CopyConfig(restConfig)
	impersonated.Impersonate = rest.ImpersonationConfig{UserName: serviceAccountUser(serviceAccount)}
	asWeb, err := kubernetes.NewForConfig(impersonated)
	Expect(err).ToNot(HaveOccurred())
	dryRunDelete := func(name string) func() error {
		return func() error {
			return asWeb.BatchV1().Jobs(config.Namespace).Delete(context.Background(), name, metav1.DeleteOptions{
				DryRun: []string{metav1.DryRunAll},
			})
		}
	}

	heldJob := onlyJob
	if heldJob == "" {
		heldJob = "canary"
	}
	heldCanary := createCanaryJob(pipeline, heldJob)
	defer deleteJobAsAdmin(heldCanary)
	Eventually(dryRunDelete(heldCanary), time.Minute, time.Second).Should(SatisfyAll(
		WithTransform(apierrors.IsInvalid, BeTrue()),
		MatchError(ContainSubstring(holdPolicyName)),
	))
	if onlyJob != "" {
		freeCanary := createCanaryJob(pipeline, onlyJob+"-not")
		defer deleteJobAsAdmin(freeCanary)
		Eventually(dryRunDelete(freeCanary), time.Minute, time.Second).Should(Succeed())
	}
}

// createCanaryJob creates a suspended Job labelled with pipeline and job and
// no worker label, so the reaper never sees it, and returns its name.
func createCanaryJob(pipeline, job string) string {
	GinkgoHelper()
	suspend := true
	canary, err := kubeClient.BatchV1().Jobs(config.Namespace).Create(context.Background(), &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "k8s-beh-hold-canary-",
			Labels:       map[string]string{"concourse.ci/pipeline": pipeline, "concourse.ci/job": job},
		},
		Spec: batchv1.JobSpec{
			Suspend: &suspend,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{{Name: "main", Image: "busybox:latest", Command: []string{"true"}}},
				},
			},
		},
	}, metav1.CreateOptions{})
	Expect(err).ToNot(HaveOccurred())
	return canary.Name
}

func deleteJobAsAdmin(name string) {
	propagation := metav1.DeletePropagationBackground
	_ = kubeClient.BatchV1().Jobs(config.Namespace).Delete(context.Background(), name, metav1.DeleteOptions{PropagationPolicy: &propagation})
}

// removeHoldPolicy deletes the hold policy and its binding, if present.
func removeHoldPolicy() {
	GinkgoHelper()
	for _, kind := range []string{"validatingadmissionpolicybinding", "validatingadmissionpolicy"} {
		cmd := exec.Command("kubectl", "--kubeconfig", config.Kubeconfig, "delete", kind, holdPolicyName, "--ignore-not-found")
		cmd.Stdout = os.Stderr
		cmd.Stderr = os.Stderr
		Expect(cmd.Run()).To(Succeed())
	}
}

// recordStepObjects watches the pods and Jobs matching selector from now on
// and returns a stop function that answers each one created meanwhile, as
// first seen. A watch that ends before stop fails the spec: it could have
// missed a creation.
func recordStepObjects(selector string) func() ([]corev1.Pod, []batchv1.Job) {
	GinkgoHelper()
	ctx, cancel := context.WithCancel(context.Background())
	listOpts := metav1.ListOptions{LabelSelector: selector}

	podList, err := kubeClient.CoreV1().Pods(config.Namespace).List(ctx, listOpts)
	Expect(err).ToNot(HaveOccurred())
	podWatch, err := kubeClient.CoreV1().Pods(config.Namespace).Watch(ctx, metav1.ListOptions{
		LabelSelector: selector, ResourceVersion: podList.ResourceVersion,
	})
	Expect(err).ToNot(HaveOccurred())
	jobList, err := kubeClient.BatchV1().Jobs(config.Namespace).List(ctx, listOpts)
	Expect(err).ToNot(HaveOccurred())
	jobWatch, err := kubeClient.BatchV1().Jobs(config.Namespace).Watch(ctx, metav1.ListOptions{
		LabelSelector: selector, ResourceVersion: jobList.ResourceVersion,
	})
	Expect(err).ToNot(HaveOccurred())

	// The watches start at their lists' resource versions, so an object
	// created between a list and its watch is still delivered; one listed is
	// not new.
	before := map[string]bool{}
	for _, pod := range podList.Items {
		before["pod/"+pod.Name] = true
	}
	for _, job := range jobList.Items {
		before["job/"+job.Name] = true
	}

	var (
		mu          sync.Mutex
		pods        []corev1.Pod
		jobs        []batchv1.Job
		seen        = map[string]bool{}
		endedEarly  []string
		stopping    bool
		wg          sync.WaitGroup
		recordEvent = func(kind string, ev watch.Event) {
			mu.Lock()
			defer mu.Unlock()
			if ev.Type != watch.Added && ev.Type != watch.Modified {
				return
			}
			switch obj := ev.Object.(type) {
			case *corev1.Pod:
				if !seen["pod/"+obj.Name] {
					seen["pod/"+obj.Name] = true
					pods = append(pods, *obj)
				}
			case *batchv1.Job:
				if !seen["job/"+obj.Name] {
					seen["job/"+obj.Name] = true
					jobs = append(jobs, *obj)
				}
			}
		}
	)
	follow := func(kind string, w watch.Interface) {
		defer wg.Done()
		for ev := range w.ResultChan() {
			if ev.Type == watch.Error {
				// Stopping a watch can itself deliver an Error: client-go's
				// StreamWatcher, its stream closed under it, selects between
				// its done channel and sending "unable to decode an event from
				// the watch stream", and either may win while this loop still
				// reads. Only an error before stop is a gap (build 240).
				mu.Lock()
				if !stopping {
					endedEarly = append(endedEarly, fmt.Sprintf("%s watch error: %v", kind, apierrors.FromObject(ev.Object)))
				}
				mu.Unlock()
				continue
			}
			recordEvent(kind, ev)
		}
		mu.Lock()
		if !stopping {
			endedEarly = append(endedEarly, kind+" watch ended early")
		}
		mu.Unlock()
	}
	wg.Add(2)
	go follow("pod", podWatch)
	go follow("job", jobWatch)

	return func() ([]corev1.Pod, []batchv1.Job) {
		GinkgoHelper()
		mu.Lock()
		stopping = true
		mu.Unlock()
		podWatch.Stop()
		jobWatch.Stop()
		cancel()
		wg.Wait()
		Expect(endedEarly).To(BeEmpty(), "watching %q", selector)

		// An event still in flight at stop is not lost: whatever matches now
		// and did not before the watch began was created meanwhile.
		podsNow, err := kubeClient.CoreV1().Pods(config.Namespace).List(context.Background(), listOpts)
		Expect(err).ToNot(HaveOccurred())
		for _, pod := range podsNow.Items {
			if !before["pod/"+pod.Name] && !seen["pod/"+pod.Name] {
				seen["pod/"+pod.Name] = true
				pods = append(pods, pod)
			}
		}
		jobsNow, err := kubeClient.BatchV1().Jobs(config.Namespace).List(context.Background(), listOpts)
		Expect(err).ToNot(HaveOccurred())
		for _, job := range jobsNow.Items {
			if !before["job/"+job.Name] && !seen["job/"+job.Name] {
				seen["job/"+job.Name] = true
				jobs = append(jobs, job)
			}
		}
		return pods, jobs
	}
}

// privilegedContainers names the containers and init containers of pod that
// run privileged.
func privilegedContainers(pod *corev1.Pod) []string {
	var names []string
	for _, container := range append(slices.Clone(pod.Spec.InitContainers), pod.Spec.Containers...) {
		if container.SecurityContext != nil && container.SecurityContext.Privileged != nil && *container.SecurityContext.Privileged {
			names = append(names, container.Name)
		}
	}
	return names
}

// expectInterceptRefused intercepts the task step of the job's first build
// and expects the job step runtime's refusal: fly exits 1 having printed the
// web's reason, with the step namespace in the kubectl commands it names.
func expectInterceptRefused(job, step string) {
	GinkgoHelper()
	session := fly.Start("intercept", "-j", inPipeline(job), "-b", "1", "-s", step, "--step-type", "task", "--", "true")
	Eventually(session, time.Minute).Should(gexec.Exit(1))
	output := string(session.Out.Contents()) + string(session.Err.Contents())
	Expect(output).To(ContainSubstring("409 Conflict: intercept refused for container"))
	Expect(output).To(ContainSubstring("--kubernetes-step-runtime=job"))
	Expect(output).To(ContainSubstring("kubectl -n " + config.Namespace + " get pods -l concourse.ci/handle="))
	Expect(output).To(ContainSubstring("kubectl -n " + config.Namespace + " exec -it <pod> -c main -- sh"))
}
