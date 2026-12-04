package accessor_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/api/accessor"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/skymarshal/skycmd"
)

type accessorTeamFixture struct {
	Name  string
	Admin bool
	Auth  atc.TeamAuth
}

var _ = Describe("Accessor", func() {
	var (
		verification accessor.Verification
		requiredRole string
		teams        []db.Team
		access       accessor.Access
		teamFixtures [3]accessorTeamFixture
		useRealTeams bool
		persistTeams func() []db.Team

		displayUserIdConfig    map[string]string
		displayUserIdGenerator atc.DisplayUserIdGenerator
	)

	BeforeEach(func() {
		verification = accessor.Verification{}
		teamFixtures = [3]accessorTeamFixture{
			{Name: "some-team-1", Auth: atc.TeamAuth{}},
			{Name: "some-team-2", Auth: atc.TeamAuth{}},
			{Name: "some-team-3", Auth: atc.TeamAuth{}},
		}
		teams = []db.Team{}
		useRealTeams = false

		persistTeams = func() []db.Team {
			GinkgoHelper()
			if teamsAlreadyPersisted := len(teams) > 0; teamsAlreadyPersisted {
				return teams
			}

			fixture := useRealTeamFixture()
			persistedTeams := make([]db.Team, 0, len(teamFixtures))
			persistedIDs := map[int]struct{}{}
			for _, expectedTeam := range teamFixtures {
				persistedTeam := fixture.persistTeam(atc.Team{
					Name: expectedTeam.Name,
					Auth: expectedTeam.Auth,
				}, expectedTeam.Admin)

				Expect(persistedTeam.ID()).To(BeNumerically(">", 0))
				Expect(persistedTeam.Name()).To(Equal(expectedTeam.Name))
				Expect(persistedTeam.Admin()).To(Equal(expectedTeam.Admin))
				Expect(persistedTeam.Auth()).To(Equal(expectedTeam.Auth))

				persistedIDs[persistedTeam.ID()] = struct{}{}
				persistedTeams = append(persistedTeams, persistedTeam)
			}
			Expect(persistedIDs).To(HaveLen(len(teamFixtures)))

			allTeams, err := fixture.TeamFactory.GetTeams()
			Expect(err).NotTo(HaveOccurred())
			Expect(allTeams).To(HaveLen(len(teamFixtures)))
			for _, persistedTeam := range allTeams {
				Expect(persistedIDs).To(HaveKey(persistedTeam.ID()))
			}

			teams = persistedTeams
			return teams
		}

		displayUserIdConfig = map[string]string{}
	})

	JustBeforeEach(func() {
		if useRealTeams {
			teams = persistTeams()
		}

		var err error
		displayUserIdGenerator, err = skycmd.NewSkyDisplayUserIdGenerator(displayUserIdConfig)
		Expect(err).NotTo(HaveOccurred())

		access = accessor.NewAccessor(verification, requiredRole, "sub", []string{"system"}, teams, displayUserIdGenerator)
	})

	Describe("HasToken", func() {
		var result bool

		JustBeforeEach(func() {
			result = access.HasToken()
		})

		Context("when verification does not have a token", func() {
			BeforeEach(func() {
				verification.HasToken = false
			})

			It("returns false", func() {
				Expect(result).To(BeFalse())
			})
		})

		Context("when verification has a token", func() {
			BeforeEach(func() {
				verification.HasToken = true
			})

			It("returns true", func() {
				Expect(result).To(BeTrue())
			})
		})
	})

	Describe("IsAuthenticated", func() {
		var result bool

		JustBeforeEach(func() {
			result = access.IsAuthenticated()
		})

		Context("when verification does not have a token", func() {
			BeforeEach(func() {
				verification.HasToken = false
			})

			It("returns false", func() {
				Expect(result).To(BeFalse())
			})
		})

		Context("when verification has a token", func() {
			BeforeEach(func() {
				verification.HasToken = true
			})

			Context("when verification token is not valid", func() {
				BeforeEach(func() {
					verification.IsTokenValid = false
				})

				It("returns false", func() {
					Expect(result).To(BeFalse())
				})
			})

			Context("when verification token is valid", func() {
				BeforeEach(func() {
					verification.IsTokenValid = true
				})

				It("returns true", func() {
					Expect(result).To(BeTrue())
				})
			})
		})
	})

	Describe("IsAuthorized", func() {
		var result bool

		BeforeEach(func() {
			useRealTeams = true
		})

		JustBeforeEach(func() {
			result = access.IsAuthorized("some-team")
		})

		Context("when the user has no token", func() {
			BeforeEach(func() {
				verification.HasToken = false
			})

			It("returns false", func() {
				Expect(result).To(BeFalse())
			})
		})

		Context("when the user has invalid token", func() {
			BeforeEach(func() {
				verification.HasToken = true
				verification.IsTokenValid = false
			})

			It("returns false", func() {
				Expect(result).To(BeFalse())
			})
		})

		Context("when the user has valid token", func() {
			BeforeEach(func() {
				verification.HasToken = true
				verification.IsTokenValid = true
				verification.RawClaims = map[string]any{
					"federated_claims": map[string]any{
						"connector_id": "some-connector",
						"user_id":      "some-user-id",
					},
				}
			})

			Context("when the user is part of any admin team", func() {
				BeforeEach(func() {
					teamFixtures[0].Name = "not-some-team"
					teamFixtures[0].Admin = true
					teamFixtures[0].Auth = atc.TeamAuth{
						"owner": map[string][]string{
							"users": {"some-connector:some-user-id"},
						},
					}
				})

				It("returns true", func() {
					Expect(result).To(BeTrue())
				})
			})
		})
	})

	DescribeTable("IsAuthorized for users",
		func(requiredRole string, actualRole string, expected bool) {

			verification.HasToken = true
			verification.IsTokenValid = true
			verification.RawClaims = map[string]any{
				"federated_claims": map[string]any{
					"connector_id": "some-connector",
					"user_id":      "some-user-id",
				},
			}

			teamFixtures[0].Name = "some-team"
			teamFixtures[0].Admin = true
			teamFixtures[0].Auth = atc.TeamAuth{
				actualRole: map[string][]string{
					"users": {"some-connector:some-user-id"},
				},
			}

			teams = persistTeams()
			access = accessor.NewAccessor(verification, requiredRole, "sub", []string{"system"}, teams, displayUserIdGenerator)
			result := access.IsAuthorized("some-team")
			Expect(expected).Should(Equal(result))
		},

		Entry("viewer attempting viewer action", "viewer", "viewer", true),
		Entry("pipeline-operator attempting viewer action", "viewer", "pipeline-operator", true),
		Entry("member attempting viewer action", "viewer", "member", true),
		Entry("owner attempting viewer action", "viewer", "owner", true),

		Entry("viewer attempting pipeline-operator action", "pipeline-operator", "viewer", false),
		Entry("pipeline-operator attempting pipeline-operator action", "pipeline-operator", "pipeline-operator", true),
		Entry("member attempting pipeline-operator action", "pipeline-operator", "member", true),
		Entry("owner attempting pipeline-operator action", "pipeline-operator", "owner", true),

		Entry("viewer attempting member action", "member", "viewer", false),
		Entry("pipeline-operator attempting member action", "member", "pipeline-operator", false),
		Entry("member attempting member action", "member", "member", true),
		Entry("owner attempting member action", "member", "owner", true),

		Entry("viewer attempting owner action", "owner", "viewer", false),
		Entry("pipeline-operator attempting owner action", "owner", "pipeline-operator", false),
		Entry("member attempting owner action", "owner", "member", false),
		Entry("owner attempting owner action", "owner", "owner", true),
	)

	DescribeTable("IsAuthorized for groups",
		func(requiredRole string, actualRole string, expected bool) {

			verification.HasToken = true
			verification.IsTokenValid = true

			verification.RawClaims = map[string]any{
				"groups": []any{"some-group"},
				"federated_claims": map[string]any{
					"connector_id": "some-connector",
				},
			}

			teamFixtures[0].Name = "some-team"
			teamFixtures[0].Admin = true
			teamFixtures[0].Auth = atc.TeamAuth{
				actualRole: map[string][]string{
					"groups": {"some-connector:some-group"},
				},
			}

			teams = persistTeams()
			access = accessor.NewAccessor(verification, requiredRole, "sub", []string{"system"}, teams, displayUserIdGenerator)
			result := access.IsAuthorized("some-team")
			Expect(expected).Should(Equal(result))
		},

		Entry("viewer attempting viewer action", "viewer", "viewer", true),
		Entry("pipeline-operator attempting viewer action", "viewer", "pipeline-operator", true),
		Entry("member attempting viewer action", "viewer", "member", true),
		Entry("owner attempting viewer action", "viewer", "owner", true),

		Entry("viewer attempting pipeline-operator action", "pipeline-operator", "viewer", false),
		Entry("pipeline-operator attempting pipeline-operator action", "pipeline-operator", "pipeline-operator", true),
		Entry("member attempting pipeline-operator action", "pipeline-operator", "member", true),
		Entry("owner attempting pipeline-operator action", "pipeline-operator", "owner", true),

		Entry("viewer attempting member action", "member", "viewer", false),
		Entry("pipeline-operator attempting member action", "member", "pipeline-operator", false),
		Entry("member attempting member action", "member", "member", true),
		Entry("owner attempting member action", "member", "owner", true),

		Entry("viewer attempting owner action", "owner", "viewer", false),
		Entry("pipeline-operator attempting owner action", "owner", "pipeline-operator", false),
		Entry("member attempting owner action", "owner", "member", false),
		Entry("owner attempting owner action", "owner", "owner", true),
	)

	DescribeTable("IsAuthorized for both users and groups",
		func(requiredRole string, actualUserRole, actualGroupRole string, expected bool) {

			verification.HasToken = true
			verification.IsTokenValid = true

			verification.RawClaims = map[string]any{
				"groups": []any{"some-group"},
				"federated_claims": map[string]any{
					"connector_id": "some-connector",
					"user_id":      "some-user-id",
				},
			}

			teamFixtures[0].Name = "some-team"
			teamFixtures[0].Admin = true

			if actualUserRole == actualGroupRole {
				teamFixtures[0].Auth = atc.TeamAuth{
					actualUserRole: map[string][]string{
						"users":  {"some-connector:some-user-id"},
						"groups": {"some-connector:some-group"},
					},
				}
			} else {
				teamFixtures[0].Auth = atc.TeamAuth{
					actualUserRole: map[string][]string{
						"users": {"some-connector:some-user-id"},
					},
					actualGroupRole: map[string][]string{
						"groups": {"some-connector:some-group"},
					},
				}
			}

			teams = persistTeams()
			access = accessor.NewAccessor(verification, requiredRole, "sub", []string{"system"}, teams, displayUserIdGenerator)
			result := access.IsAuthorized("some-team")
			Expect(expected).Should(Equal(result))
		},

		Entry("user is member and group is viewer attempting owner action", "owner", "member", "viewer", false),
		Entry("user is viewer and group is member attempting owner action", "owner", "viewer", "member", false),
		Entry("user is member and group is viewer attempting owner action", "owner", "member", "member", false),
		Entry("user is viewer and group is member attempting owner action", "owner", "viewer", "viewer", false),
		Entry("user is member and group is viewer attempting member action", "member", "member", "viewer", true),
		Entry("user is viewer and group is member attempting member action", "member", "viewer", "member", true),
		Entry("user is member and group is viewer attempting member action", "member", "member", "member", true),
		Entry("user is viewer and group is member attempting member action", "member", "viewer", "viewer", false),
		Entry("user is member and group is viewer attempting pipeline-operator action", "pipeline-operator", "member", "viewer", true),
		Entry("user is viewer and group is member attempting pipeline-operator action", "pipeline-operator", "viewer", "member", true),
		Entry("user is member and group is viewer attempting pipeline-operator action", "pipeline-operator", "member", "member", true),
		Entry("user is viewer and group is member attempting pipeline-operator action", "pipeline-operator", "viewer", "viewer", false),
		Entry("user is member and group is viewer attempting viewer action", "viewer", "member", "viewer", true),
		Entry("user is viewer and group is member attempting viewer action", "viewer", "viewer", "member", true),
		Entry("user is member and group is viewer attempting viewer action", "viewer", "member", "member", true),
		Entry("user is viewer and group is member attempting viewer action", "viewer", "viewer", "viewer", true),
	)

	Describe("TeamNames", func() {
		var result []string

		BeforeEach(func() {
			useRealTeams = true
		})

		JustBeforeEach(func() {
			result = access.TeamNames()
		})

		Context("when the user has no token", func() {
			BeforeEach(func() {
				verification.HasToken = false
			})

			It("returns nothing", func() {
				Expect(result).To(BeEmpty())
			})
		})

		Context("when the user has invalid token", func() {
			BeforeEach(func() {
				verification.HasToken = true
				verification.IsTokenValid = false
			})

			It("returns nothing", func() {
				Expect(result).To(BeEmpty())
			})
		})

		Context("when the user has valid token", func() {
			BeforeEach(func() {
				verification.HasToken = true
				verification.IsTokenValid = true
				verification.RawClaims = map[string]any{
					"federated_claims": map[string]any{
						"connector_id": "some-connector",
						"user_id":      "some-user-id",
					},
				}
			})

			Context("when the user is part of any admin team", func() {
				BeforeEach(func() {
					teamFixtures[0].Admin = true
					teamFixtures[0].Auth = atc.TeamAuth{
						"owner": map[string][]string{
							"users": {"some-connector:some-user-id"},
						},
					}
				})

				It("returns all teams", func() {
					Expect(result).To(ConsistOf(
						"some-team-1",
						"some-team-2",
						"some-team-3",
					))
				})
			})

			Context("the team has the user configured", func() {

				BeforeEach(func() {
					teamFixtures[0].Auth = atc.TeamAuth{
						"owner": map[string][]string{
							"users": {"some-connector:some-user-id"},
						},
					}
					teamFixtures[1].Auth = atc.TeamAuth{
						"member": map[string][]string{
							"users": {"some-connector:some-user-id"},
						},
					}
					teamFixtures[2].Auth = atc.TeamAuth{
						"viewer": map[string][]string{
							"users": {"some-connector:some-user-id"},
						},
					}
				})

				Context("when the action requires a 'viewer' role", func() {
					BeforeEach(func() {
						requiredRole = "viewer"
					})

					It("returns all teams", func() {
						Expect(result).To(ConsistOf(
							"some-team-1",
							"some-team-2",
							"some-team-3",
						))
					})
				})

				Context("when the action requires a 'member' role", func() {
					BeforeEach(func() {
						requiredRole = "member"
					})

					It("returns all teams", func() {
						Expect(result).To(ConsistOf(
							"some-team-1",
							"some-team-2",
						))
					})
				})

				Context("when the action requires an 'owner' role", func() {
					BeforeEach(func() {
						requiredRole = "owner"
					})

					It("returns all teams", func() {
						Expect(result).To(ConsistOf(
							"some-team-1",
						))
					})
				})
			})
		})
	})

	Describe("IsAdmin", func() {
		var result bool

		BeforeEach(func() {
			useRealTeams = true
		})

		JustBeforeEach(func() {
			result = access.IsAdmin()
		})

		Context("when the user has no token", func() {
			BeforeEach(func() {
				verification.HasToken = false
			})

			It("returns false", func() {
				Expect(result).To(BeFalse())
			})
		})

		Context("when the user has invalid token", func() {
			BeforeEach(func() {
				verification.HasToken = true
				verification.IsTokenValid = false
			})

			It("returns false", func() {
				Expect(result).To(BeFalse())
			})
		})

		Context("when the user has valid token", func() {
			BeforeEach(func() {
				verification.HasToken = true
				verification.IsTokenValid = true
				verification.RawClaims = map[string]any{
					"federated_claims": map[string]any{
						"connector_id": "some-connector",
						"user_id":      "some-user-id",
					},
				}
			})

			Context("when the user is a not on an admin team", func() {
				BeforeEach(func() {
					teamFixtures[0].Auth = atc.TeamAuth{
						"viewer": map[string][]string{
							"users": {"some-connector:some-user-id"},
						},
					}
					teamFixtures[1].Auth = atc.TeamAuth{
						"member": map[string][]string{
							"users": {"some-connector:some-user-id"},
						},
					}
					teamFixtures[2].Auth = atc.TeamAuth{
						"owner": map[string][]string{
							"users": {"some-connector:some-user-id"},
						},
					}
				})

				It("returns false", func() {
					Expect(result).To(BeFalse())
				})
			})

			Context("when the user is a 'viewer' on an admin team", func() {
				BeforeEach(func() {
					teamFixtures[0].Admin = true
					teamFixtures[0].Auth = atc.TeamAuth{
						"viewer": map[string][]string{
							"users": {"some-connector:some-user-id"},
						},
					}
				})

				It("returns false", func() {
					Expect(result).To(BeFalse())
				})
			})

			Context("when the user is a 'member' on an admin team", func() {
				BeforeEach(func() {
					teamFixtures[0].Admin = true
					teamFixtures[0].Auth = atc.TeamAuth{
						"member": map[string][]string{
							"users": {"some-connector:some-user-id"},
						},
					}
				})

				It("returns false", func() {
					Expect(result).To(BeFalse())
				})
			})

			Context("when the user is a 'owner' on an admin team", func() {
				BeforeEach(func() {
					teamFixtures[0].Admin = true
					teamFixtures[0].Auth = atc.TeamAuth{
						"owner": map[string][]string{
							"users": []string{"some-connector:some-user-id"},
						},
					}
				})

				It("returns true", func() {
					Expect(result).To(BeTrue())
				})
			})
		})
	})

	Describe("IsSystem", func() {
		var result bool

		JustBeforeEach(func() {
			result = access.IsSystem()
		})

		Context("when the user has no token", func() {
			BeforeEach(func() {
				verification.HasToken = false
			})

			It("returns false", func() {
				Expect(result).To(BeFalse())
			})
		})

		Context("when the user has invalid token", func() {
			BeforeEach(func() {
				verification.HasToken = true
				verification.IsTokenValid = false
			})

			It("returns false", func() {
				Expect(result).To(BeFalse())
			})
		})

		Context("when the token does not have the system sub", func() {
			BeforeEach(func() {
				verification.HasToken = true
				verification.IsTokenValid = true
				verification.RawClaims = map[string]any{
					"sub": "not-system",
				}
			})

			It("returns false", func() {
				Expect(result).To(BeFalse())
			})
		})

		Context("when the token does have the system sub", func() {
			BeforeEach(func() {
				verification.HasToken = true
				verification.IsTokenValid = true
				verification.RawClaims = map[string]any{
					"sub": "system",
				}
			})

			It("returns true", func() {
				Expect(result).To(BeTrue())
			})
		})
	})

	Describe("Claims", func() {
		var result accessor.Claims

		JustBeforeEach(func() {
			result = access.Claims()
		})

		Context("when the user has no token", func() {
			BeforeEach(func() {
				verification.HasToken = false
			})

			It("returns empty", func() {
				Expect(result).To(Equal(accessor.Claims{}))
			})
		})

		Context("when the user has invalid token", func() {
			BeforeEach(func() {
				verification.HasToken = true
				verification.IsTokenValid = false
			})

			It("returns empty", func() {
				Expect(result).To(Equal(accessor.Claims{}))
			})
		})

		Context("when the token has a preferred user_name", func() {
			BeforeEach(func() {
				verification.HasToken = true
				verification.IsTokenValid = true
				verification.RawClaims = map[string]any{
					"sub":                "some-sub",
					"name":               "some-name",
					"preferred_username": "some-user-name",
					"email":              "some-email",
					"federated_claims": map[string]any{
						"user_id":      "some-id",
						"connector_id": "some-connector",
					},
				}
			})

			It("returns the result", func() {
				Expect(result).To(Equal(accessor.Claims{
					Sub:               "some-sub",
					UserName:          "some-name",
					Email:             "some-email",
					UserID:            "some-id",
					PreferredUsername: "some-user-name",
					Connector:         "some-connector",
				}))
			})
		})
	})

	Describe("UserInfo", func() {
		var result atc.UserInfo

		JustBeforeEach(func() {
			result = access.UserInfo()
		})

		Context("when there is a valid token", func() {
			BeforeEach(func() {
				displayUserIdConfig = map[string]string{"oidc": "user_id"}

				verification.HasToken = true
				verification.IsTokenValid = true
				verification.RawClaims = map[string]any{
					"sub":                "some-sub",
					"name":               "some-name",
					"preferred_username": "some-user-name",
					"email":              "some-email",
					"federated_claims": map[string]any{
						"user_id":      "some-id",
						"connector_id": "oidc",
					},
				}
			})

			Context("when the token carries groups", func() {
				BeforeEach(func() {
					verification.RawClaims["groups"] = []any{"some-group", "Other-Group"}
				})

				It("reports them as they arrived", func() {
					Expect(result.Groups).To(Equal([]string{"some-group", "Other-Group"}))
				})
			})

			It("returns the result", func() {
				Expect(result).To(Equal(atc.UserInfo{
					Sub:           "some-sub",
					Name:          "some-name",
					Email:         "some-email",
					UserId:        "some-id",
					UserName:      "some-user-name",
					IsAdmin:       false,
					IsSystem:      false,
					Teams:         map[string][]string{},
					Connector:     "oidc",
					DisplayUserId: "some-id",
				}))
			})

			DescribeTable("DisplayUserId for the field configured on the connector",
				func(fieldName string, expected string) {
					generator, err := skycmd.NewSkyDisplayUserIdGenerator(map[string]string{"oidc": fieldName})
					Expect(err).NotTo(HaveOccurred())

					access = accessor.NewAccessor(verification, requiredRole, "sub", []string{"system"}, teams, generator)
					Expect(access.UserInfo().DisplayUserId).To(Equal(expected))
				},

				Entry("user_id", "user_id", "some-id"),
				Entry("name", "name", "some-name"),
				Entry("username", "username", "some-user-name"),
				Entry("email", "email", "some-email"),
			)

			Context("when the connector is not configured", func() {
				BeforeEach(func() {
					displayUserIdConfig = map[string]string{}
				})

				It("falls back to the preferred username", func() {
					Expect(result.DisplayUserId).To(Equal("some-user-name"))
				})
			})
		})
	})

	Describe("TeamRoles", func() {
		var result map[string][]string

		BeforeEach(func() {
			useRealTeams = true
		})

		JustBeforeEach(func() {
			result = access.TeamRoles()
		})

		Context("when the user has no token", func() {
			BeforeEach(func() {
				verification.HasToken = false
			})

			It("returns empty", func() {
				Expect(result).To(Equal(map[string][]string{}))
			})
		})

		Context("when the user has invalid token", func() {
			BeforeEach(func() {
				verification.HasToken = true
				verification.IsTokenValid = false
			})

			It("returns empty", func() {
				Expect(result).To(Equal(map[string][]string{}))
			})
		})

		Context("when the token has claims", func() {
			BeforeEach(func() {
				verification.HasToken = true
				verification.IsTokenValid = true
				verification.RawClaims = map[string]any{
					"sub":                "some-sub",
					"name":               "some-name",
					"preferred_username": "some-user-name",
					"email":              "some-email",
					"federated_claims": map[string]any{
						"connector_id": "some-connector",
						"user_id":      "some-user-id",
					},
					"groups": []any{"some-group"},
				}
			})

			Context("when the user is not part of any teams", func() {
				It("returns empty", func() {
					Expect(result).To(Equal(map[string][]string{}))
				})
			})

			Context("when the user is granted a role from their user id", func() {
				BeforeEach(func() {
					teamFixtures[0].Auth = atc.TeamAuth{
						"owner": map[string][]string{
							"users": {"some-connector:some-user-id"},
						},
					}
					teamFixtures[1].Auth = atc.TeamAuth{
						"member": map[string][]string{
							"users": {"some-connector:some-user-id"},
						},
					}
					teamFixtures[2].Auth = atc.TeamAuth{
						"viewer": map[string][]string{
							"users": {"some-connector:some-user-id"},
						},
					}
				})

				It("returns result with teams", func() {
					Expect(result["some-team-1"]).To(ContainElement("owner"))
					Expect(result["some-team-2"]).To(ContainElement("member"))
					Expect(result["some-team-3"]).To(ContainElement("viewer"))
				})
			})

			Context("when the user is granted a role from their user name", func() {
				BeforeEach(func() {
					teamFixtures[0].Auth = atc.TeamAuth{
						"owner": map[string][]string{
							"users": {"some-connector:some-user-name"},
						},
					}
					teamFixtures[1].Auth = atc.TeamAuth{
						"member": map[string][]string{
							"users": {"some-connector:some-user-name"},
						},
					}
					teamFixtures[2].Auth = atc.TeamAuth{
						"viewer": map[string][]string{
							"users": {"some-connector:some-user-name"},
						},
					}
				})

				It("returns result with teams", func() {
					Expect(result["some-team-1"]).To(ContainElement("owner"))
					Expect(result["some-team-2"]).To(ContainElement("member"))
					Expect(result["some-team-3"]).To(ContainElement("viewer"))
				})
			})

			Context("when the user is granted a role from a group by connector cloudfoundry", func() {
				BeforeEach(func() {
					verification.RawClaims = map[string]any{
						"sub":                "some-sub",
						"name":               "some-name",
						"preferred_username": "some-user-name",
						"email":              "some-email",
						"federated_claims": map[string]any{
							"connector_id": "cloudfoundry",
							"user_id":      "some-user-id",
						},
						"groups": []any{"some-group", "some-other-group"},
					}

					teamFixtures[0].Auth = atc.TeamAuth{
						"owner": map[string][]string{
							"users": {"cf:some-user-id"},
						},
					}
					teamFixtures[1].Auth = atc.TeamAuth{
						"member": map[string][]string{
							"groups": {"cf:some-group"},
						},
					}
					teamFixtures[2].Auth = atc.TeamAuth{
						"viewer": map[string][]string{
							"groups": {"cf:some-other-group"},
						},
					}
				})

				It("returns result with teams", func() {
					Expect(result["some-team-1"]).To(ContainElement("owner"))
					Expect(result["some-team-2"]).To(ContainElement("member"))
					Expect(result["some-team-3"]).To(ContainElement("viewer"))
				})
			})

			Context("when the user is granted a role from a group", func() {
				BeforeEach(func() {
					teamFixtures[0].Auth = atc.TeamAuth{
						"owner": map[string][]string{
							"groups": {"some-connector:some-group"},
						},
					}
					teamFixtures[1].Auth = atc.TeamAuth{
						"member": map[string][]string{
							"groups": {"some-connector:some-group"},
						},
					}
					teamFixtures[2].Auth = atc.TeamAuth{
						"viewer": map[string][]string{
							"groups": {"some-connector:some-group"},
						},
					}
				})

				It("returns result with teams", func() {
					Expect(result["some-team-1"]).To(ContainElement("owner"))
					Expect(result["some-team-2"]).To(ContainElement("member"))
					Expect(result["some-team-3"]).To(ContainElement("viewer"))
				})
			})

			Context("when the user is granted multiple roles on the same team", func() {
				BeforeEach(func() {
					teamFixtures[0].Auth = atc.TeamAuth{
						"owner": map[string][]string{
							"users": {"some-connector:some-user-id"},
						},
						"member": map[string][]string{
							"groups": {"some-connector:some-group"},
						},
					}
				})

				It("adds both roles", func() {
					Expect(result["some-team-1"]).To(ContainElement("owner"))
					Expect(result["some-team-1"]).To(ContainElement("member"))
				})
			})

			Context("when the user is granted the same role multiple times", func() {
				BeforeEach(func() {
					teamFixtures[0].Auth = atc.TeamAuth{
						"owner": map[string][]string{
							"users":  {"some-connector:some-user-id"},
							"groups": {"some-connector:some-group"},
						},
					}
				})

				It("only adds the role once", func() {
					Expect(result["some-team-1"]).To(ContainElement("owner"))
				})
			})
		})
	})
})
