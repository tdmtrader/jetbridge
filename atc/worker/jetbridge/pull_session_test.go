package jetbridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"code.cloudfoundry.org/lager/v3/lagertest"
	"github.com/concourse/concourse/hangar/executioncontrol"
	"github.com/concourse/concourse/hangar/output"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// The pull transport against a real node daemon's ledger, mirroring
// brine/features/bound-session.feature, which is the exec transport's
// contract: the credential reaches only the retained start's live pod, held
// to the session lifetime first, and readiness is refused if the pod was not
// that pod afterwards. The producer is played through the real routes.
var _ = Describe("a Run credential pulled by its producer", func() {
	const (
		producerPod = "producer"
		producerJob = types.UID("uid-producer-job")
		runID       = 7
		lifetime    = 90 * time.Second
	)
	identity := executioncontrol.Identity{ExecutionID: "cccccccc-cccc-4ccc-8ccc-cccccccccccc", Fence: 1}

	var (
		ctx       context.Context
		harness   *outputDaemonHarness
		clientset *fake.Clientset
		store     *RunCredentials
		logger    *lagertest.TestLogger
		routes    *RunCredentialHandler
		pull      *PullCredentialTransport
		transport CredentialTransport
		patches   atomic.Int32
	)

	// livePod is the producer's pod as a start's pod must be: an exact
	// execution's step Job pod, running its first main on node-1.
	livePod := func(uid types.UID) *corev1.Pod {
		pod := runningJobPod(producerPod, "node-1")
		controller := true
		pod.UID = uid
		pod.Namespace = "test-ns"
		pod.ResourceVersion = "1"
		pod.Labels = map[string]string{jobNameLabelKey: "producer-job", runtimeLabelKey: StepRuntimeJob, exactExecutionLabelKey: string(identity.ExecutionID)}
		pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: "producer-job", UID: producerJob, Controller: &controller}}
		pod.Spec.RestartPolicy = corev1.RestartPolicyNever
		pod.Status.ContainerStatuses[0].ContainerID = "containerd://first"
		return pod
	}
	currentPod := func() *corev1.Pod {
		pod, err := clientset.CoreV1().Pods("test-ns").Get(ctx, producerPod, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		return pod
	}
	writePod := func(change func(*corev1.Pod)) {
		pod := currentPod()
		change(pod)
		_, err := clientset.CoreV1().Pods("test-ns").Update(ctx, pod, metav1.UpdateOptions{})
		Expect(err).ToNot(HaveOccurred())
	}
	replacePod := func() {
		Expect(clientset.CoreV1().Pods("test-ns").Delete(ctx, producerPod, metav1.DeleteOptions{})).To(Succeed())
		_, err := clientset.CoreV1().Pods("test-ns").Create(ctx, livePod("uid-producer-replacement"), metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
	}

	// started admits the execution and records its start under process, as
	// the start gate does, and returns what the Run retains.
	started := func(process executioncontrol.ProcessIdentity) executioncontrol.Acknowledgement {
		_, err := harness.Client.Admit(ctx, executioncontrol.Envelope{
			ProtocolVersion: executioncontrol.ProtocolVersion, Identity: identity,
			NodeUID: executioncontrol.NodeUID(harnessNodeUID), Capability: "base-capability",
		})
		Expect(err).ToNot(HaveOccurred())
		start, err := harness.Client.RecordStart(ctx, identity, executioncontrol.PodUID("uid-"+producerPod), process)
		Expect(err).ToNot(HaveOccurred())
		return start
	}
	jobStart := func() executioncontrol.Acknowledgement {
		return started(executioncontrol.ProcessIdentity(jobIdentityPrefix + string(producerJob)))
	}

	// What the producer saw: the bytes it took, and the status its poll or
	// its acknowledgement ended on.
	type produced struct {
		Credential []byte
		Poll       int
		Ready      int
	}
	post := func(path, body string) *httptest.ResponseRecorder {
		request := overStepChannel(httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx))
		request.Header.Set("Authorization", "Bearer tok-producer")
		recorder := newConnRecorder()
		if path == RunCredentialReadyPath {
			routes.ServeReady(recorder, request)
		} else {
			routes.ServePoll(recorder, request)
		}
		return recorder.ResponseRecorder
	}
	// produce plays the producer: it asks for askedRun's credential until it
	// is answered something other than "ask again", runs staged, and
	// acknowledges until it has a verdict.
	produce := func(askedRun int, staged func() bool) <-chan produced {
		done := make(chan produced, 1)
		go func() {
			defer GinkgoRecover()
			var end produced
			defer func() { done <- end }()
			var answer struct {
				Delivery   string `json:"delivery"`
				Credential []byte `json:"credential"`
			}
			for ctx.Err() == nil {
				recorder := post(RunCredentialPath, fmt.Sprintf(`{"run_id":%d}`, askedRun))
				end.Poll = recorder.Code
				if recorder.Code == http.StatusNoContent {
					continue
				}
				if recorder.Code != http.StatusOK {
					return
				}
				Expect(json.Unmarshal(recorder.Body.Bytes(), &answer)).To(Succeed())
				end.Credential = answer.Credential
				break
			}
			if staged != nil && !staged() {
				return
			}
			for ctx.Err() == nil {
				end.Ready = post(RunCredentialReadyPath, fmt.Sprintf(`{"run_id":%d,"delivery":%q}`, askedRun, answer.Delivery)).Code
				if end.Ready != http.StatusServiceUnavailable {
					return
				}
			}
		}()
		return done
	}

	// heldBytes is every credential byte the rendezvous still holds.
	heldBytes := func() int {
		store.mu.Lock()
		defer store.mu.Unlock()
		held := 0
		for _, pod := range store.pods {
			if pod.offer != nil {
				held += len(pod.offer.credential)
			}
		}
		return held
	}

	// deliver runs one delivery through the dispatcher, and holds whatever it
	// returns to the rule that no error carries the credential.
	deliver := func(start executioncontrol.Acknowledgement) error {
		credential := bytes.Clone(canaryCredential)
		err := transport.DeliverCredential(ctx, "node-1", start, runID, lifetime, credential)
		Expect(credential).To(Equal(canaryCredential), "the delivery changed the caller's bytes")
		Expect(heldBytes()).To(BeZero(), "the rendezvous still holds credential bytes after the delivery returned")
		if err != nil {
			Expect(err.Error()).ToNot(ContainSubstring("CANARY"))
			Expect(err.Error()).ToNot(ContainSubstring(base64.StdEncoding.EncodeToString(canaryCredential)[:24]))
		}
		return err
	}

	// preflight is the look a Run takes before it spends its claim.
	preflight := func(start executioncontrol.Acknowledgement) error {
		return transport.PreflightCredential(ctx, "node-1", start, runID, lifetime)
	}
	// untouched is a pod nothing was written to and nothing offered: asking
	// now, it is told to ask again.
	untouched := func() {
		GinkgoHelper()
		Expect(patches.Load()).To(BeZero(), "a pod was patched")
		_, err := store.take(ctx, "uid-"+producerPod, runID, 0)
		Expect(err).To(MatchError(errNoCredentialOffer), "a credential was offered, or an offer's tombstone left")
	}

	BeforeEach(func() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
		DeferCleanup(cancel)

		daemon, err := startOutputDaemon()
		Expect(err).ToNot(HaveOccurred())
		harness = daemon
		DeferCleanup(harness.Stop)

		clientset = fake.NewSimpleClientset(&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-1", UID: types.UID(harnessNodeUID)},
			Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "127.0.0.1"}}},
		}, livePod("uid-"+producerPod))
		tokenReviewDouble(clientset, map[string]string{"tok-producer": producerPod})
		patches.Store(0)
		clientset.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			patches.Add(1)
			return false, nil, nil
		})

		store = NewRunCredentials()
		DeferCleanup(store.Close)
		logger = lagertest.NewTestLogger("pull")
		routes = &RunCredentialHandler{Logger: logger, Clientset: clientset, Namespace: "test-ns", Credentials: store,
			pollHold: 10 * time.Millisecond, verdictWait: 50 * time.Millisecond}
		// The pull needs no exec transport, and every spec here runs as a web
		// on the job step runtime does, with none: anything that reached for
		// one would be a nil dereference.
		source := harnessOutputSource(harness, clientset)
		Expect(source.HasExecTransport()).To(BeFalse(), "the source has an exec transport; the specs would not show the pull needs none")
		pull, err = NewPullCredentialTransport(source, store)
		Expect(err).ToNot(HaveOccurred())
		pull.pollGrace = 300 * time.Millisecond
		pull.acknowledgementWait = 5 * time.Second
		transport = CredentialTransport{Logger: logger, Pull: pull}
	})

	AfterEach(func() {
		logged := logger.Buffer().Contents()
		Expect(logged).ToNot(ContainSubstring("CANARY"), "a log line carries the credential")
		Expect(logged).ToNot(ContainSubstring(base64.StdEncoding.EncodeToString(canaryCredential)[:24]), "a log line carries the credential")
	})

	It("hands the credential to the start's pod, held to the session lifetime first", func() {
		start := jobStart()
		var deadlineWhenTaken *int64
		done := produce(runID, func() bool {
			deadlineWhenTaken = currentPod().Spec.ActiveDeadlineSeconds
			return true
		})

		Expect(deliver(start)).To(Succeed())

		var end produced
		Eventually(done, 5*time.Second).Should(Receive(&end))
		Expect(end.Credential).To(Equal(canaryCredential))
		Expect(end.Ready).To(Equal(http.StatusOK))
		Expect(deadlineWhenTaken).ToNot(BeNil(), "the pod took the credential before it was held to the session lifetime")
		Expect(*deadlineWhenTaken).To(Equal(int64(90)))
		Expect(*currentPod().Spec.ActiveDeadlineSeconds).To(Equal(int64(90)))
		Expect(logger.Buffer().Contents()).ToNot(ContainSubstring("run-credential-not-delivered"))
	})

	It("is looked at before the claim is spent, by a preflight that writes and offers nothing", func() {
		start := jobStart()
		done := produce(runID, nil)

		Expect(preflight(start)).To(Succeed())
		Expect(patches.Load()).To(BeZero(), "the preflight patched the pod")
		Expect(currentPod().Spec.ActiveDeadlineSeconds).To(BeNil())
		Consistently(done, 100*time.Millisecond).ShouldNot(Receive(), "the preflight answered the pod's poll")
		Expect(heldBytes()).To(BeZero())
		Expect(logger.Buffer().Contents()).ToNot(ContainSubstring("run-credential-not-ready"))

		By("the delivery that follows still succeeding")
		Expect(deliver(start)).To(Succeed())
		Eventually(done, 5*time.Second).Should(Receive(HaveField("Ready", http.StatusOK)))
	})

	It("is refused by the delivery as it ever was when the pod changes after the preflight passed", func() {
		start := jobStart()
		done := produce(runID, nil)
		Expect(preflight(start)).To(Succeed())

		writePod(func(pod *corev1.Pod) { pod.DeletionTimestamp = &metav1.Time{Time: time.Now()} })

		Expect(deliver(start)).To(MatchError(output.ErrUnresolved))
		Expect(patches.Load()).To(BeZero())
		Consistently(done, 100*time.Millisecond).ShouldNot(Receive(HaveField("Credential", Not(BeEmpty()))))
	})

	It("keeps a deadline the pod already has that is tighter", func() {
		start := jobStart()
		writePod(func(pod *corev1.Pod) {
			tighter := int64(10)
			pod.Spec.ActiveDeadlineSeconds = &tighter
		})
		done := produce(runID, nil)

		Expect(deliver(start)).To(Succeed())

		var end produced
		Eventually(done, 5*time.Second).Should(Receive(&end))
		Expect(end.Ready).To(Equal(http.StatusOK))
		Expect(*currentPod().Spec.ActiveDeadlineSeconds).To(Equal(int64(10)))
		Expect(patches.Load()).To(BeZero())
	})

	DescribeTable("gives nothing to anything but the start's live pod, and patches nothing, before the claim or after",
		func(process executioncontrol.ProcessIdentity, prepare func(start *executioncontrol.Acknowledgement), want error) {
			start := started(process)
			prepare(&start)
			done := produce(runID, nil)

			By("the preflight refusing it, with the claim unspent")
			Expect(preflight(start)).To(MatchError(want))
			Expect(logger.Buffer().Contents()).To(ContainSubstring("run-credential-not-ready"), "the preflight's reason was not logged")

			By("the delivery refusing it all the same")
			err := deliver(start)
			Expect(err).To(MatchError(want))

			Consistently(done, 100*time.Millisecond).ShouldNot(Receive(HaveField("Credential", Not(BeEmpty()))), "the pod took a credential the delivery refused")
			Expect(patches.Load()).To(BeZero(), "a refused delivery patched a pod")
			Expect(logger.Buffer().Contents()).To(ContainSubstring("run-credential-not-delivered"), "the refusal's reason was not logged")
		},
		Entry("a replacement pod", executioncontrol.ProcessIdentity(jobIdentityPrefix+string(producerJob)),
			func(*executioncontrol.Acknowledgement) { replacePod() }, output.ErrUnresolved),
		Entry("a foreign pod witness", executioncontrol.ProcessIdentity(jobIdentityPrefix+string(producerJob)),
			func(start *executioncontrol.Acknowledgement) { start.PodUID = "uid-another-pod" }, output.ErrInvalidIdentity),
		Entry("a foreign node witness", executioncontrol.ProcessIdentity(jobIdentityPrefix+string(producerJob)),
			func(start *executioncontrol.Acknowledgement) { start.NodeUID = "another-node" }, output.ErrInvalidIdentity),
		Entry("a pod another Job owns", executioncontrol.ProcessIdentity(jobIdentityPrefix+"uid-another-job"),
			func(*executioncontrol.Acknowledgement) {}, output.ErrInvalidIdentity),
		Entry("a completed execution", executioncontrol.ProcessIdentity(jobIdentityPrefix+string(producerJob)),
			func(*executioncontrol.Acknowledgement) {
				_, err := harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementFinish, executioncontrol.ExitOutcome{ExitCode: 0})
				Expect(err).ToNot(HaveOccurred())
			}, output.ErrConflict),
		Entry("a stopped execution", executioncontrol.ProcessIdentity(jobIdentityPrefix+string(producerJob)),
			func(*executioncontrol.Acknowledgement) {
				_, err := harness.Client.RequestStop(ctx, identity)
				Expect(err).ToNot(HaveOccurred())
				_, err = harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementStop, executioncontrol.ExitOutcome{ExitCode: 143})
				Expect(err).ToNot(HaveOccurred())
			}, output.ErrConflict),
		Entry("a terminating pod", executioncontrol.ProcessIdentity(jobIdentityPrefix+string(producerJob)),
			func(*executioncontrol.Acknowledgement) {
				writePod(func(pod *corev1.Pod) { pod.DeletionTimestamp = &metav1.Time{Time: time.Now()} })
			}, output.ErrUnresolved),
		Entry("a restarted container", executioncontrol.ProcessIdentity(jobIdentityPrefix+string(producerJob)),
			func(*executioncontrol.Acknowledgement) {
				writePod(func(pod *corev1.Pod) { pod.Status.ContainerStatuses[0].RestartCount = 1 })
			}, output.ErrUnresolved),
		Entry("an expired lifetime", executioncontrol.ProcessIdentity(jobIdentityPrefix+string(producerJob)),
			func(*executioncontrol.Acknowledgement) {
				writePod(func(pod *corev1.Pod) { pod.Status.StartTime = &metav1.Time{Time: time.Now().Add(-time.Hour)} })
			}, output.ErrConflict),
	)

	It("is not tried for a pause pod's start, which is the exec transport's", func() {
		start := started("supervisor-v1:/tmp/jb-exact-elsewhere")
		done := produce(runID, nil)

		By("a web with no exec transport refusing it by name")
		Expect(deliver(start)).To(MatchError(ContainSubstring("handed its credential by exec, and this web holds no exec transport")))
		Consistently(done, 100*time.Millisecond).ShouldNot(Receive())

		Expect(preflight(start)).To(MatchError(ContainSubstring("handed its credential by exec, and this web holds no exec transport")))

		By("the pull transport refusing it itself")
		err := pull.DeliverCredential(ctx, "node-1", start, runID, lifetime, bytes.Clone(canaryCredential))
		Expect(err).To(MatchError(output.ErrInvalidIdentity))
		Expect(pull.PreflightCredential(ctx, "node-1", start, runID, lifetime)).To(MatchError(output.ErrInvalidIdentity))
		Expect(patches.Load()).To(BeZero())
	})

	It("fails its preflight within the grace, naming why, when the pod never asks", func() {
		start := jobStart()
		began := time.Now()
		err := preflight(start)
		Expect(err).To(MatchError(output.ErrUnresolved))
		Expect(err).To(MatchError(ContainSubstring("pod producer did not ask this web for its Run credential within 300ms")))
		Expect(time.Since(began)).To(BeNumerically(">=", 300*time.Millisecond))
		Expect(time.Since(began)).To(BeNumerically("<", 5*time.Second))
		untouched()
	})

	It("fails within its grace, having patched and offered nothing, when the pod never asks", func() {
		start := jobStart()
		began := time.Now()
		err := deliver(start)
		Expect(err).To(MatchError(output.ErrUnresolved))
		Expect(err).To(MatchError(ContainSubstring("pod producer did not ask this web for its Run credential within 300ms")))
		Expect(time.Since(began)).To(BeNumerically(">=", 300*time.Millisecond))
		Expect(time.Since(began)).To(BeNumerically("<", 5*time.Second))
		Expect(patches.Load()).To(BeZero(), "the pod was held to a session lifetime though it never asked")
		Expect(currentPod().Spec.ActiveDeadlineSeconds).To(BeNil())
		// Nothing was offered: the pod asking now is told to ask again.
		Expect(post(RunCredentialPath, `{"run_id":7}`).Code).To(Equal(http.StatusNoContent))
	})

	DescribeTable("judges the execution and the pod again once the pod has asked, and patches and offers nothing if either changed while it waited",
		func(attempt func(executioncontrol.Acknowledgement) error, change func(), want error) {
			start := jobStart()
			pull.pollGrace = time.Minute
			failed := make(chan error, 1)
			go func() {
				defer GinkgoRecover()
				failed <- attempt(start)
			}()
			// The delivery has judged the target and is waiting for it to ask.
			Eventually(func() bool {
				store.mu.Lock()
				defer store.mu.Unlock()
				return store.pods["uid-"+producerPod] != nil
			}, 5*time.Second, time.Millisecond).Should(BeTrue())
			Consistently(failed, 50*time.Millisecond).ShouldNot(Receive())

			change()
			// The pod's last request reaches the web a moment later. It is
			// recorded at the rendezvous directly because a pod that is gone
			// has no token to ask with, and its earlier asking still counts.
			_, err := store.take(ctx, "uid-"+producerPod, runID, 0)
			Expect(err).To(MatchError(errNoCredentialOffer))

			Eventually(failed, 5*time.Second).Should(Receive(MatchError(want)))
			untouched()
		},
		Entry("a delivery: the execution finished", deliver, func() {
			_, err := harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementFinish, executioncontrol.ExitOutcome{ExitCode: 0})
			Expect(err).ToNot(HaveOccurred())
		}, output.ErrConflict),
		Entry("a delivery: the execution was stopped", deliver, func() {
			_, err := harness.Client.RequestStop(ctx, identity)
			Expect(err).ToNot(HaveOccurred())
			_, err = harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementStop, executioncontrol.ExitOutcome{ExitCode: 143})
			Expect(err).ToNot(HaveOccurred())
		}, output.ErrConflict),
		Entry("a delivery: the pod's container was restarted", deliver, func() {
			writePod(func(pod *corev1.Pod) {
				pod.Status.ContainerStatuses[0].RestartCount = 1
				pod.Status.ContainerStatuses[0].ContainerID = "containerd://second"
			})
		}, output.ErrUnresolved),
		Entry("a delivery: the pod's container was replaced", deliver, func() {
			writePod(func(pod *corev1.Pod) { pod.Status.ContainerStatuses[0].ContainerID = "containerd://second" })
		}, output.ErrConflict),
		Entry("a delivery: the pod began terminating", deliver, func() {
			writePod(func(pod *corev1.Pod) { pod.DeletionTimestamp = &metav1.Time{Time: time.Now()} })
		}, output.ErrUnresolved),
		Entry("a delivery: the pod was replaced", deliver, replacePod, output.ErrUnresolved),
		Entry("a preflight: the execution finished", preflight, func() {
			_, err := harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementFinish, executioncontrol.ExitOutcome{ExitCode: 0})
			Expect(err).ToNot(HaveOccurred())
		}, output.ErrConflict),
		Entry("a preflight: the execution was stopped", preflight, func() {
			_, err := harness.Client.RequestStop(ctx, identity)
			Expect(err).ToNot(HaveOccurred())
			_, err = harness.Client.RecordOutcome(ctx, identity, executioncontrol.AcknowledgementStop, executioncontrol.ExitOutcome{ExitCode: 143})
			Expect(err).ToNot(HaveOccurred())
		}, output.ErrConflict),
		Entry("a preflight: the pod's container was restarted", preflight, func() {
			writePod(func(pod *corev1.Pod) {
				pod.Status.ContainerStatuses[0].RestartCount = 1
				pod.Status.ContainerStatuses[0].ContainerID = "containerd://second"
			})
		}, output.ErrUnresolved),
		Entry("a preflight: the pod's container was replaced", preflight, func() {
			writePod(func(pod *corev1.Pod) { pod.Status.ContainerStatuses[0].ContainerID = "containerd://second" })
		}, output.ErrConflict),
		Entry("a preflight: the pod began terminating", preflight, func() {
			writePod(func(pod *corev1.Pod) { pod.DeletionTimestamp = &metav1.Time{Time: time.Now()} })
		}, output.ErrUnresolved),
		Entry("a preflight: the pod was replaced", preflight, replacePod, output.ErrUnresolved),
	)

	It("counts a pod that asked a moment before the delivery began", func() {
		start := jobStart()
		Expect(post(RunCredentialPath, `{"run_id":7}`).Code).To(Equal(http.StatusNoContent))
		pull.pollGrace = time.Nanosecond
		delivered := make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			delivered <- deliver(start)
		}()
		Eventually(func() *int64 { return currentPod().Spec.ActiveDeadlineSeconds }, 5*time.Second, 5*time.Millisecond).ShouldNot(BeNil())
		done := produce(runID, nil)
		Eventually(delivered, 5*time.Second).Should(Receive(Succeed()))
		Eventually(done, 5*time.Second).Should(Receive(HaveField("Ready", http.StatusOK)))
	})

	DescribeTable("refuses readiness, and tells the pod so, when the pod was not the start's pod after it acknowledged",
		func(change func()) {
			start := jobStart()
			done := produce(runID, func() bool {
				change()
				return true
			})

			Expect(deliver(start)).ToNot(Succeed())

			var end produced
			Eventually(done, 5*time.Second).Should(Receive(&end))
			Expect(end.Credential).To(Equal(canaryCredential))
			Expect(end.Ready).To(Equal(http.StatusConflict), "the pod was not told to wipe what it staged")
		},
		Entry("its container was replaced", func() {
			writePod(func(pod *corev1.Pod) { pod.Status.ContainerStatuses[0].ContainerID = "containerd://second" })
		}),
		Entry("its deadline was raised", func() {
			writePod(func(pod *corev1.Pod) {
				raised := int64(3600)
				pod.Spec.ActiveDeadlineSeconds = &raised
			})
		}),
		Entry("its node was replaced", func() {
			Expect(clientset.CoreV1().Nodes().Delete(ctx, "node-1", metav1.DeleteOptions{})).To(Succeed())
			_, err := clientset.CoreV1().Nodes().Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1", UID: "a-later-node"}}, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
		}),
	)

	It("answers the pod's acknowledgement 409 when the pod is replaced before the delivery checks it again", func() {
		start := jobStart()
		// The acknowledgement waits for the verdict rather than asking again:
		// the replacement's token is not this pod's.
		routes.verdictWait = 5 * time.Second
		done := produce(runID, nil)
		// The first read of the pod after the acknowledgement is the
		// delivery's check: the pod is replaced under it.
		pods := corev1.SchemeGroupVersion.WithResource("pods")
		clientset.PrependReactor("get", "pods", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			store.mu.Lock()
			pod := store.pods["uid-"+producerPod]
			acknowledged := pod != nil && pod.offer != nil && pod.offer.acknowledged && !pod.offer.settled
			store.mu.Unlock()
			if acknowledged {
				Expect(clientset.Tracker().Delete(pods, "test-ns", producerPod)).To(Succeed())
				Expect(clientset.Tracker().Add(livePod("uid-producer-replacement"))).To(Succeed())
			}
			return false, nil, nil
		})

		Expect(deliver(start)).To(MatchError(output.ErrInvalidIdentity))

		var end produced
		Eventually(done, 5*time.Second).Should(Receive(&end))
		Expect(end.Credential).To(Equal(canaryCredential))
		Expect(end.Ready).To(Equal(http.StatusConflict), "the pod was not told to wipe what it staged")
	})

	It("withdraws the offer when the pod takes it and never acknowledges", func() {
		start := jobStart()
		pull.acknowledgementWait = 200 * time.Millisecond
		var delivery string
		done := produce(runID, func() bool { return false })

		err := deliver(start)
		Expect(err).To(MatchError(output.ErrUnresolved))
		Expect(err).To(MatchError(ContainSubstring("did not acknowledge its Run credential in time")))

		var end produced
		Eventually(done, 5*time.Second).Should(Receive(&end))
		Expect(end.Credential).To(Equal(canaryCredential))
		// The pod, acknowledging late, is told the delivery gave up.
		store.mu.Lock()
		delivery = store.pods["uid-"+producerPod].offer.delivery
		store.mu.Unlock()
		Expect(post(RunCredentialReadyPath, fmt.Sprintf(`{"run_id":7,"delivery":%q}`, delivery)).Code).To(Equal(http.StatusGone))
	})

	It("fails when the pod asks for another Run than the one delivered", func() {
		start := jobStart()
		done := produce(runID+1, nil)
		Expect(deliver(start)).To(MatchError(errCredentialRunMismatch))
		var end produced
		Eventually(done, 5*time.Second).Should(Receive(&end))
		Expect(end.Poll).To(Equal(http.StatusConflict))
		Expect(end.Credential).To(BeEmpty())
	})

	It("gives up with its caller, at either wait", func() {
		start := jobStart()
		By("waiting for the pod to ask")
		pull.pollGrace = time.Minute
		waiting, giveUp := context.WithCancel(ctx)
		failed := make(chan error, 1)
		go func() {
			failed <- transport.DeliverCredential(waiting, "node-1", start, runID, lifetime, bytes.Clone(canaryCredential))
		}()
		Consistently(failed, 100*time.Millisecond).ShouldNot(Receive())
		giveUp()
		Eventually(failed, 5*time.Second).Should(Receive(MatchError(context.Canceled)))
		Expect(patches.Load()).To(BeZero())

		By("waiting for the pod to acknowledge")
		waiting, giveUp = context.WithCancel(ctx)
		done := produce(runID, func() bool {
			giveUp()
			return false
		})
		Expect(transport.DeliverCredential(waiting, "node-1", start, runID, lifetime, bytes.Clone(canaryCredential))).To(MatchError(context.Canceled))
		Eventually(done, 5*time.Second).Should(Receive())
		Expect(heldBytes()).To(BeZero())
	})

	It("fails every delivery in flight when the web shuts down", func() {
		start := jobStart()
		done := produce(runID, func() bool {
			store.Close()
			return false
		})
		Expect(deliver(start)).To(MatchError(errRunCredentialsClosed))
		Eventually(done, 5*time.Second).Should(Receive())
	})
})

// harnessOutputSource is an output source over clientset whose one node,
// node-1, is the harness's daemon.
func harnessOutputSource(harness *outputDaemonHarness, clientset *fake.Clientset) *OutputSource {
	endpoint, err := url.Parse(harness.Endpoint)
	Expect(err).ToNot(HaveOccurred())
	port, err := strconv.Atoi(endpoint.Port())
	Expect(err).ToNot(HaveOccurred())
	config := NewConfig("test-ns", "")
	config.OutputPlaneEnabled = true
	config.ArtifactDaemonPort = port
	config.ArtifactDaemonTLSEnabled = true
	config.ArtifactDaemonTLSCert = harness.PKI.clientCert
	config.ArtifactDaemonTLSKey = harness.PKI.clientKey
	config.ArtifactDaemonTLSCACert = harness.PKI.caCert
	return NewOutputSource(clientset, config, harness.Signer)
}
