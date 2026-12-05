package tests

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/yaml"
)

// The step channel is the web's own TLS listener for the routes a step Job's
// pod calls (docs/adr/0019). The chart gives it a port, a Service and a way
// through the NetworkPolicies, under the job step runtime only, and offers no
// value for any of it.

const stepChannelPort = 8444

// services decodes every Service in a render, by name.
func services(t *testing.T, rendered string) map[string]*corev1.Service {
	t.Helper()
	found := map[string]*corev1.Service{}
	for _, document := range splitDocuments(rendered) {
		var head renderedObject
		if err := yaml.Unmarshal([]byte(document), &head); err != nil || head.Kind != "Service" {
			continue
		}
		service := &corev1.Service{}
		if err := yaml.UnmarshalStrict([]byte(document), service); err != nil {
			t.Fatalf("Service %s does not decode: %v", head.Metadata.Name, err)
		}
		found[service.Name] = service
	}
	return found
}

// tcpPorts are a NetworkPolicy rule's ports, which must all be TCP numbers.
func tcpPorts(t *testing.T, ports []networkingv1.NetworkPolicyPort) []int {
	t.Helper()
	var numbers []int
	for _, port := range ports {
		if port.Port == nil || port.Port.IntValue() == 0 || port.Protocol == nil || *port.Protocol != corev1.ProtocolTCP {
			t.Fatalf("a port that is no TCP number: %+v", port)
		}
		numbers = append(numbers, port.Port.IntValue())
	}
	sort.Ints(numbers)
	return numbers
}

func sameInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The step channel has a Service of its own, in the web's namespace whatever
// namespace steps run in, selecting the web's pods. It is ClusterIP whatever
// the web's main Service is, and the main Service never carries the port: a
// LoadBalancer there must not publish the step channel.
func TestTheStepChannelHasAClusterIPServiceOfItsOwnUnderJobOnly(t *testing.T) {
	for name, sets := range map[string][]string{
		"one namespace":           nil,
		"a step namespace":        {"kubernetes.namespace=tasks"},
		"a NodePort main Service": {"service.type=NodePort"},
		"web TLS and annotations": {"web.tls.enabled=true", "web.tls.bindPort=8443", "service.annotations.cloud\\.example/lb=public", "service.labels.exposure=public"},
	} {
		t.Run(name, func(t *testing.T) {
			rendered := renderInNamespace(t, "cicd", append([]string{"kubernetes.stepRuntime=job"}, sets...)...)
			all := services(t, rendered)
			step, main := all["jb-concourse-jetbridge-web-step"], all["jb-concourse-jetbridge-web"]
			if step == nil || main == nil {
				t.Fatalf("the render lacks the step channel Service or the web's: %d Services", len(all))
			}
			if step.Namespace != "cicd" {
				t.Errorf("the step channel Service is in %q, want the web's namespace", step.Namespace)
			}
			if step.Spec.Type != corev1.ServiceTypeClusterIP {
				t.Errorf("the step channel Service is %s, want ClusterIP", step.Spec.Type)
			}
			if len(step.Annotations) != 0 || step.Labels["exposure"] != "" {
				t.Errorf("the step channel Service carries the main Service's annotations or labels: %v %v", step.Annotations, step.Labels)
			}
			// The web's ServiceMonitor selects Services by the web's
			// component label; the step channel Service has no metrics
			// port and is not one of them.
			if got, web := step.Labels["app.kubernetes.io/component"], main.Labels["app.kubernetes.io/component"]; got != "web-step" || web != "web" {
				t.Errorf("the step channel Service is labelled component %q and the web's %q, want web-step and web", got, web)
			}
			if len(step.Spec.Selector) == 0 || len(step.Spec.Selector) != len(main.Spec.Selector) {
				t.Fatalf("the step channel Service selects %v, the web's selects %v", step.Spec.Selector, main.Spec.Selector)
			}
			for key, value := range main.Spec.Selector {
				if step.Spec.Selector[key] != value {
					t.Errorf("the step channel Service selects %v, the web's selects %v", step.Spec.Selector, main.Spec.Selector)
				}
			}
			if len(step.Spec.Ports) != 1 || step.Spec.Ports[0].Port != stepChannelPort || step.Spec.Ports[0].TargetPort.String() != "step" {
				t.Errorf("the step channel Service's ports are %+v, want %d to the container's step port alone", step.Spec.Ports, stepChannelPort)
			}
			for _, port := range main.Spec.Ports {
				if port.Port == stepChannelPort || port.TargetPort.String() == "step" || port.TargetPort.IntValue() == stepChannelPort {
					t.Errorf("the web's main Service publishes the step channel: %+v", port)
				}
			}

			var containerPorts []corev1.ContainerPort
			deployment := strictWebDeployment(t, rendered)
			for _, container := range deployment.Spec.Template.Spec.Containers {
				if container.Name == "concourse-web" {
					containerPorts = container.Ports
				}
			}
			named := 0
			for _, port := range containerPorts {
				if port.Name == "step" && port.ContainerPort == stepChannelPort {
					named++
				} else if port.Name == "step" || port.ContainerPort == stepChannelPort {
					t.Errorf("the web container's port %+v is half the step channel's", port)
				}
			}
			if named != 1 {
				t.Errorf("the web container names the step port %d times: %+v", named, containerPorts)
			}
		})
	}

	// The exec step runtime has no step channel: no Service, no port.
	exec := renderInNamespace(t, "cicd", "networkPolicy.enabled=true", "networkPolicy.taskEgressTo[0].ipBlock.cidr=10.0.0.0/8")
	if _, ok := services(t, exec)["jb-concourse-jetbridge-web-step"]; ok {
		t.Error("the exec step runtime renders a step channel Service")
	}
	if strings.Contains(exec, "8444") || strings.Contains(exec, "name: step\n") {
		t.Error("the exec step runtime renders the step channel's port somewhere")
	}
}

// With the policies on, a step pod reaches the web on the step channel's
// port, in either namespace arrangement, and only step pods are admitted to
// it: the rule for the UI's and TSA's callers does not name it.
//
// While step Jobs built with a plain-HTTP step envelope URL may still run,
// both policies let a step pod through to the HTTP port as well.
func TestBothNetworkPoliciesLetStepPodsToTheStepChannel(t *testing.T) {
	for name, sets := range map[string][]string{
		"one namespace":    nil,
		"a step namespace": {"kubernetes.namespace=tasks"},
	} {
		t.Run(name, func(t *testing.T) {
			policies := networkPolicies(t, renderInNamespace(t, "cicd", append([]string{
				"kubernetes.stepRuntime=job", "networkPolicy.enabled=true",
				"networkPolicy.taskEgressTo[0].ipBlock.cidr=10.0.0.0/8",
				"networkPolicy.ingressFrom[0].namespaceSelector.matchLabels.role=ingress",
			}, sets...)...))
			web, egress := policies["jb-concourse-jetbridge-web"], policies["jb-concourse-jetbridge-task-egress"]
			if web == nil || egress == nil {
				t.Fatalf("policies rendered: %v", policies)
			}

			stepRules := 0
			for _, rule := range web.Spec.Ingress {
				fromStepPods := len(rule.From) == 1 && rule.From[0].NamespaceSelector != nil && rule.From[0].PodSelector != nil &&
					len(rule.From[0].PodSelector.MatchExpressions) == 1 && rule.From[0].PodSelector.MatchExpressions[0].Key == "concourse.ci/worker"
				ports := tcpPorts(t, rule.Ports)
				if fromStepPods {
					stepRules++
					if want := stepPodWebPorts(); !sameInts(ports, want) {
						t.Errorf("the web admits step pods on %v, want %v", ports, want)
					}
					continue
				}
				for _, port := range ports {
					if port == stepChannelPort {
						t.Errorf("the web admits others than step pods on the step channel's port: %+v", rule)
					}
				}
			}
			if stepRules != 1 {
				t.Errorf("the web policy has %d rules for step pods, want one", stepRules)
			}

			toWeb := 0
			for _, rule := range egress.Spec.Egress {
				for _, to := range rule.To {
					if to.PodSelector == nil || to.PodSelector.MatchLabels["app.kubernetes.io/component"] != "web" {
						continue
					}
					toWeb++
					if to.NamespaceSelector == nil {
						t.Error("the task egress rule to the web is confined to one namespace")
					}
					if ports, want := tcpPorts(t, rule.Ports), stepPodWebPorts(); !sameInts(ports, want) {
						t.Errorf("step pods may reach the web on %v, want %v", ports, want)
					}
				}
			}
			if toWeb != 1 {
				t.Errorf("the task egress policy has %d rules to the web, want one", toWeb)
			}
		})
	}
}

// stepPodWebPorts are the web's ports a step pod may reach under the job
// step runtime, in order.
func stepPodWebPorts() []int {
	return []int{8080, stepChannelPort}
}

// The chart lets an operator place the web's TLS and metrics listeners. Under
// the job step runtime neither may be placed on the step channel's port, and
// the refusal names the value to change. Under exec nothing listens there.
func TestAListenerPlacedOnTheStepChannelsPortFailsTheRenderUnderJob(t *testing.T) {
	for value, sets := range map[string][]string{
		"web.tls.bindPort": {"web.tls.enabled=true", "web.tls.bindPort=8444"},
		"metrics.port":     {"metrics.port=8444"},
	} {
		args := []string{"--set", "kubernetes.stepRuntime=job"}
		for _, set := range sets {
			args = append(args, "--set", set)
		}
		if out := renderError(t, args...); !strings.Contains(out, value+" is 8444, the step channel's port") {
			t.Errorf("%s on the step channel's port: %s", value, out)
		}
		// The same values are no collision without the listener.
		render(t, sets...)
	}
	// A TLS port that is set but not served is no collision either.
	render(t, "kubernetes.stepRuntime=job", "web.tls.bindPort=8444", "metrics.enabled=false", "metrics.port=8444")
}

// passesStepChannelPort matches the flag as a template renders an argument
// ("- --flag"), or the variable go-flags reads the same option from.
var passesStepChannelPort = regexp.MustCompile(`(?m)^\s*-\s+--kubernetes-step-channel-bind-port|CONCOURSE_KUBERNETES_STEP_CHANNEL_BIND_PORT`)

// The port is the default of the binary's --kubernetes-step-channel-bind-port
// and the chart never passes that flag, as an argument or as its environment
// variable: a web built before the flag existed refuses to start on an
// argument it does not know, and the chart tracks core while the running
// image lags it by one pipeline run.
func TestTheChartNeverPassesTheStepChannelsPortToTheWeb(t *testing.T) {
	templates, err := filepath.Glob(filepath.Join(repoRoot(t), "deploy", "chart", "templates", "*"))
	if err != nil || len(templates) < 10 {
		t.Fatalf("found %d templates (%v)", len(templates), err)
	}
	for _, template := range templates {
		raw, err := os.ReadFile(template)
		if err != nil {
			t.Fatal(err)
		}
		if passesStepChannelPort.Match(raw) {
			t.Errorf("%s passes the step channel's port to the web", filepath.Base(template))
		}
	}
}
