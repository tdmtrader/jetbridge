package concourse_test

import (
	"os"
	"regexp"
	"testing"

	"github.com/concourse/concourse/atc/atccmd"
	flags "github.com/jessevdk/go-flags"
)

// The chart never passes --kubernetes-step-channel-bind-port (a web built
// before the flag existed would refuse to start on it), so the port its
// Service, its container port and its NetworkPolicies name is right only
// while it is the flag's default. The two numbers live in two languages;
// this holds them equal.
func TestTheChartsStepChannelPortIsTheBinarysDefault(t *testing.T) {
	parser := flags.NewParser(&atccmd.RunCommand{}, flags.None)
	parser.NamespaceDelimiter = "-"
	option := parser.FindOptionByLongName("kubernetes-step-channel-bind-port")
	if option == nil || len(option.Default) != 1 {
		t.Fatal("the web has no --kubernetes-step-channel-bind-port with one default")
	}

	helpers, err := os.ReadFile("deploy/chart/templates/_helpers.tpl")
	if err != nil {
		t.Fatal(err)
	}
	port := regexp.MustCompile(`(?m)^\{\{- define "concourse\.stepChannelPort" -\}\}\n(\d+)\n\{\{- end \}\}$`).FindSubmatch(helpers)
	if port == nil {
		t.Fatal("deploy/chart/templates/_helpers.tpl no longer defines concourse.stepChannelPort as a bare number")
	}
	if string(port[1]) != option.Default[0] {
		t.Errorf("the chart's step channel port is %s and the binary's default is %s: step pods would be sent where the web does not listen",
			port[1], option.Default[0])
	}
}
