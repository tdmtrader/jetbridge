package skycmd

import (
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/hashicorp/go-multierror"
)

// WorkloadConnectorID is the connector id a workload's subject carries in
// team auth. It must match accessor.WorkloadConnectorID.
const WorkloadConnectorID = "workload"

// Workload identity registers as a connector for its flags alone: the web's
// --workload-* flags and a team's --workload-user. It is not a way to log in.
// Serialize always refuses, so Dex is never given it and the login page never
// lists it; the API verifies a workload's token itself.
var workloadFlags = &WorkloadFlags{}

func init() {
	RegisterConnector(&Connector{
		id:         WorkloadConnectorID,
		config:     workloadFlags,
		teamConfig: &WorkloadTeamFlags{},
		// A token's `sub` is case-sensitive, and the API grants a workload
		// only its exact subject.
		exactSubjects: true,
	})
}

// WorkloadIdentity is the web's workload identity configuration, as parsed
// from its flags.
func WorkloadIdentity() *WorkloadFlags {
	return workloadFlags
}

type WorkloadFlags struct {
	Issuers  map[string]string `long:"issuer" key-value-delimiter:"=" value-name:"NAME=URL" description:"A token issuer whose tokens the API accepts directly as a workload's identity, e.g. a cluster's ServiceAccount issuer. NAME prefixes the subject: a team grants 'NAME:<sub>' with --workload-user, and a build the workload triggers records it. Repeatable."`
	Audience string            `long:"audience" description:"The audience a workload's token must be issued for. Use one no other service accepts. Required with --workload-issuer."`
}

func (flag *WorkloadFlags) Name() string {
	return "Workload identity"
}

func (flag *WorkloadFlags) Serialize(string) ([]byte, error) {
	return nil, errors.New("workload identity is not a login connector")
}

// IssuerNames are the configured issuer names, sorted.
func (flag *WorkloadFlags) IssuerNames() []string {
	names := make([]string, 0, len(flag.Issuers))
	for name := range flag.Issuers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (flag *WorkloadFlags) Validate() error {
	var errs *multierror.Error

	if len(flag.Issuers) == 0 {
		if flag.Audience != "" {
			errs = multierror.Append(errs, errors.New("--workload-audience is set but no --workload-issuer"))
		}
		return errs.ErrorOrNil()
	}

	if flag.Audience == "" {
		errs = multierror.Append(errs, errors.New("--workload-issuer requires --workload-audience"))
	}

	urls := map[string]string{}
	for _, name := range flag.IssuerNames() {
		issuer := flag.Issuers[name]

		if name == "" || strings.ContainsAny(name, ": \t") || name != strings.ToLower(name) {
			errs = multierror.Append(errs, fmt.Errorf("--workload-issuer name %q must be lowercase with no ':' or whitespace", name))
		}

		u, err := url.Parse(issuer)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			errs = multierror.Append(errs, fmt.Errorf("--workload-issuer %s: %q is not an https URL", name, issuer))
		}

		if other, taken := urls[issuer]; taken {
			errs = multierror.Append(errs, fmt.Errorf("--workload-issuer %s and %s name the same issuer", other, name))
		}
		urls[issuer] = name
	}

	return errs.ErrorOrNil()
}

type WorkloadTeamFlags struct {
	Users []string `long:"user" description:"A workload allowed on the team, as '<issuer name>:<sub>', e.g. 'prod:system:serviceaccount:<namespace>:<name>'. Matched exactly, case included." value-name:"ISSUER:SUBJECT"`
}

func (flag *WorkloadTeamFlags) GetUsers() []string {
	return flag.Users
}

func (flag *WorkloadTeamFlags) GetGroups() []string {
	return nil
}
