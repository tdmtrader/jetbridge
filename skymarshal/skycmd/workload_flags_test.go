package skycmd_test

import (
	"os"
	"path/filepath"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/skymarshal/skycmd"
	flags "github.com/jessevdk/go-flags"
	"github.com/vito/twentythousandtonnesofcrudeoil"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Workload identity flags", func() {
	Describe("the web's flags", func() {
		parse := func(args ...string) (*skycmd.WorkloadFlags, error) {
			var config skycmd.WorkloadFlags
			parser := flags.NewParser(nil, flags.None)
			parser.NamespaceDelimiter = "-"
			group, err := parser.AddGroup("workload", "", &config)
			Expect(err).NotTo(HaveOccurred())
			group.Namespace = "workload"
			_, err = parser.ParseArgs(args)
			return &config, err
		}

		It("reads each issuer as NAME=URL", func() {
			config, err := parse(
				"--workload-issuer", "prod=https://container.googleapis.com/v1/projects/p/locations/l/clusters/c",
				"--workload-issuer", "staging=https://issuer.example.com",
				"--workload-audience", "jetbridge",
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(config.Issuers).To(Equal(map[string]string{
				"prod":    "https://container.googleapis.com/v1/projects/p/locations/l/clusters/c",
				"staging": "https://issuer.example.com",
			}))
			Expect(config.IssuerNames()).To(Equal([]string{"prod", "staging"}))
			Expect(config.Validate()).To(Succeed())
		})

		It("reads the issuers from the environment, comma-separated", func() {
			var config skycmd.WorkloadFlags
			parser := flags.NewParser(nil, flags.None)
			parser.NamespaceDelimiter = "-"
			group, err := parser.AddGroup("workload", "", &config)
			Expect(err).NotTo(HaveOccurred())
			group.Namespace = "workload"
			twentythousandtonnesofcrudeoil.TheEnvironmentIsPerfectlySafe(parser, "CONCOURSE_")

			GinkgoT().Setenv("CONCOURSE_WORKLOAD_ISSUER", "prod=https://a.example.com/v1/x,staging=https://b.example.com")
			GinkgoT().Setenv("CONCOURSE_WORKLOAD_AUDIENCE", "jetbridge")

			_, err = parser.ParseArgs(nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(config.Issuers).To(Equal(map[string]string{
				"prod":    "https://a.example.com/v1/x",
				"staging": "https://b.example.com",
			}))
			Expect(config.Audience).To(Equal("jetbridge"))
		})

		It("is valid when unset", func() {
			Expect((&skycmd.WorkloadFlags{}).Validate()).To(Succeed())
		})

		DescribeTable("refuses",
			func(config skycmd.WorkloadFlags, message string) {
				Expect(config.Validate()).To(MatchError(ContainSubstring(message)))
			},
			Entry("an issuer with no audience",
				skycmd.WorkloadFlags{Issuers: map[string]string{"prod": "https://issuer.example.com"}},
				"requires --workload-audience"),
			Entry("an audience with no issuer",
				skycmd.WorkloadFlags{Audience: "jetbridge"},
				"no --workload-issuer"),
			Entry("an issuer that is not https",
				skycmd.WorkloadFlags{Audience: "a", Issuers: map[string]string{"prod": "http://issuer.example.com"}},
				"not an https URL"),
			Entry("a name with a colon, which would blur where the subject starts",
				skycmd.WorkloadFlags{Audience: "a", Issuers: map[string]string{"prod:eu": "https://issuer.example.com"}},
				"must be lowercase"),
			Entry("a name with capitals, which team auth would lowercase",
				skycmd.WorkloadFlags{Audience: "a", Issuers: map[string]string{"Prod": "https://issuer.example.com"}},
				"must be lowercase"),
			Entry("two names for one issuer",
				skycmd.WorkloadFlags{Audience: "a", Issuers: map[string]string{"a": "https://issuer.example.com", "b": "https://issuer.example.com"}},
				"name the same issuer"),
		)

		It("is never offered to Dex as a way to log in", func() {
			config := skycmd.WorkloadFlags{Audience: "a", Issuers: map[string]string{"prod": "https://issuer.example.com"}}
			_, err := config.Serialize("https://ci.example.com/sky/issuer/callback")
			Expect(err).To(HaveOccurred())

			var registered bool
			for _, connector := range skycmd.GetConnectors() {
				if connector.ID() == skycmd.WorkloadConnectorID {
					registered = true
					_, err := connector.Serialize("https://ci.example.com/sky/issuer/callback")
					Expect(err).To(HaveOccurred())
				}
			}
			Expect(registered).To(BeTrue())
		})
	})

	Describe("a team's flags", func() {
		It("grants a workload a role from --workload-user", func() {
			var team skycmd.AuthTeamFlags
			parser := flags.NewParser(nil, flags.None)
			parser.NamespaceDelimiter = "-"
			group, err := parser.AddGroup("Authentication", "", &team)
			Expect(err).NotTo(HaveOccurred())
			skycmd.WireTeamConnectors(group)

			_, err = parser.ParseArgs([]string{"--workload-user", "prod:system:serviceaccount:deploy:releaser"})
			Expect(err).NotTo(HaveOccurred())

			auth, err := team.Format()
			Expect(err).NotTo(HaveOccurred())
			Expect(auth).To(Equal(atc.TeamAuth{"owner": {
				"users":  {"workload:prod:system:serviceaccount:deploy:releaser"},
				"groups": {},
			}}))
		})

		It("keeps a workload's subject as written, while a login connector's is lowercased", func() {
			var team skycmd.AuthTeamFlags
			parser := flags.NewParser(nil, flags.None)
			parser.NamespaceDelimiter = "-"
			group, err := parser.AddGroup("Authentication", "", &team)
			Expect(err).NotTo(HaveOccurred())
			skycmd.WireTeamConnectors(group)

			_, err = parser.ParseArgs([]string{"--workload-user", "prod:ReleaseBot", "--oidc-user", "Some.User"})
			Expect(err).NotTo(HaveOccurred())

			auth, err := team.Format()
			Expect(err).NotTo(HaveOccurred())
			Expect(auth["owner"]["users"]).To(ConsistOf("workload:prod:ReleaseBot", "oidc:some.user"))
		})

		It("keeps a workload's subject as written in a team file", func() {
			path := filepath.Join(GinkgoT().TempDir(), "team.yml")
			Expect(os.WriteFile(path, []byte("roles:\n- name: member\n  workload:\n    users: [\"prod:ReleaseBot\"]\n  oidc:\n    users: [\"Some.User\"]\n"), 0o600)).To(Succeed())

			var team skycmd.AuthTeamFlags
			Expect(team.Config.UnmarshalFlag(path)).To(Succeed())

			auth, err := team.Format()
			Expect(err).NotTo(HaveOccurred())
			Expect(auth["member"]["users"]).To(ConsistOf("workload:prod:ReleaseBot", "oidc:some.user"))
		})
	})
})
