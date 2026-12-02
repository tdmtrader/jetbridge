package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"code.cloudfoundry.org/clock/fakeclock"
	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagertest"
	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/engine"
	"github.com/concourse/concourse/atc/event"
	"github.com/concourse/concourse/atc/exec"
	"github.com/concourse/concourse/atc/imageresolver/imageresolvertesting"
	"github.com/concourse/concourse/atc/runtime"
	"github.com/concourse/concourse/atc/runtime/runtimetest"
	"github.com/concourse/concourse/vars"
)

// A build persists the events handed to it but keeps no record of the call, so
// what the delegate emitted, and in what order, is only observable from
// outside. saveErr injects the one save failure a healthy build cannot produce.
type eventRecordingBuild struct {
	db.Build

	saveErr error
	events  []atc.Event
}

func (b *eventRecordingBuild) SaveEvent(ev atc.Event) error {
	b.events = append(b.events, ev)
	if b.saveErr != nil {
		return b.saveErr
	}
	return b.Build.SaveEvent(ev)
}

// latestVersionErrorScope preserves a healthy persisted scope while injecting
// the one LatestVersion failure that PostgreSQL cannot produce selectively.
type latestVersionErrorScope struct {
	db.ResourceConfigScope
	err error
}

func (scope latestVersionErrorScope) LatestVersion() (db.ResourceConfigVersion, bool, error) {
	return nil, false, scope.err
}

// fixedScopeResourceConfig routes the healthy resource config to the
// selectively failing scope without replacing any other config behavior.
type fixedScopeResourceConfig struct {
	db.ResourceConfig
	scope db.ResourceConfigScope
}

func (config fixedScopeResourceConfig) FindOrCreateScope(int, *int) (db.ResourceConfigScope, error) {
	return config.scope, nil
}

// fixedResourceConfigFactory routes only this lookup through the decorated
// healthy config; all other factory behavior remains real PostgreSQL behavior.
type fixedResourceConfigFactory struct {
	db.ResourceConfigFactory
	resourceConfig db.ResourceConfig
}

func (factory fixedResourceConfigFactory) FindOrCreateResourceConfig(
	string,
	atc.Source,
	db.ResourceCache,
) (db.ResourceConfig, error) {
	return factory.resourceConfig, nil
}

var _ = Describe("BuildStepDelegate", func() {
	var (
		logger    *lagertest.TestLogger
		fakeClock *fakeclock.FakeClock
		planID    atc.PlanID
		runState  exec.RunState

		credVars vars.StaticVariables

		now = time.Date(1991, 6, 3, 5, 30, 0, 0, time.UTC)

		fixture   *engineDBFixture
		realBuild db.Build
		build     *eventRecordingBuild

		delegate exec.BuildStepDelegate
	)

	BeforeEach(func() {
		logger = lagertest.NewTestLogger("test")

		fakeClock = fakeclock.NewFakeClock(now)
		credVars = vars.StaticVariables{
			"source-param": "super-secret-source",
			"git-key":      "{\n123\n456\n789\n}\n",
		}
		planID = "some-plan-id"

		runState = exec.NewRunState(noopStepper, credVars)

		fixture = useEngineDB()
		_, _, _, realBuild = createEngineJobBuild(
			fixture,
			"some-team",
			atc.PipelineRef{Name: "some-pipeline"},
			atc.Config{Jobs: atc.JobConfigs{{Name: "some-job"}}},
			"some-user",
		)
		build = &eventRecordingBuild{Build: realBuild}
	})

	Describe("persisted PostgreSQL state", func() {
		BeforeEach(func() {
			delegate = engine.NewBuildStepDelegate(realBuild, planID, runState, fakeClock, false)
		})

		It("persists the initializing event", func() {
			delegate.Initializing(logger)

			persisted := consumeEngineBuildEvent(realBuild, 0)
			Expect(persisted.EventType()).To(Equal(atc.EventType("initialize")))
		})

		It("persists the finished event", func() {
			delegate.Finished(logger, true)

			persisted := consumeEngineBuildEvent(realBuild, 0)
			Expect(persisted.EventType()).To(Equal(atc.EventType("finish")))
			Expect(persisted).To(BeAssignableToTypeOf(event.Finish{}))
			Expect(persisted.(event.Finish).Succeeded).To(BeTrue())
		})
	})

	// Every value below comes from the same real build row; the only seams are
	// the recorded SaveEvent calls the build itself does not expose and, where a
	// spec needs one, an injected save failure.
	Describe("runtime behavior over the real build", func() {
		BeforeEach(func() {
			delegate = engine.NewBuildStepDelegate(build, planID, runState, fakeClock, false)
		})

		Describe("FetchImage", func() {
			var delegate exec.BuildStepDelegate

			var expectedCheckPlan, expectedGetPlan *atc.Plan
			var volume *runtimetest.Volume
			var persistedResourceCache db.ResourceCache
			var buildUnderTest db.Build

			var privileged bool

			var imageSpec runtime.ImageSpec
			var fetchErr error
			var resourceCache db.ResourceCache

			var runPlans []atc.Plan
			var stepper exec.Stepper
			var parentRunState exec.RunState

			BeforeEach(func() {
				var err error
				persistedResourceCache, err = fixture.ResourceCacheFactory.FindOrCreateResourceCache(
					db.ForBuild(realBuild.ID()),
					"docker",
					atc.Version{"some": "version"},
					atc.Source{"some": "super-secret-source"},
					atc.Params{"some": "super-secret-params"},
					nil,
				)
				Expect(err).NotTo(HaveOccurred())
				buildUnderTest = realBuild

				runPlans = nil

				expectedCheckPlan = &atc.Plan{
					ID: planID + "/image-check",
					Check: &atc.CheckPlan{
						Name:   "image",
						Type:   "docker",
						Source: atc.Source{"some": "((source-var))"},
						Tags:   atc.Tags{"some", "tags"},
					},
				}

				expectedGetPlan = &atc.Plan{
					ID: planID + "/image-get",
					Get: &atc.GetPlan{
						Name:    "image",
						Type:    "docker",
						Source:  atc.Source{"some": "((source-var))"},
						Version: &atc.Version{"some": "version"},
						Params:  atc.Params{"some": "((params-var))"},
						Tags:    atc.Tags{"some", "tags"},
					},
				}

				stepper = func(p atc.Plan) exec.Step {
					runPlans = append(runPlans, p)

					volume = runtimetest.NewVolume("image-handle")

					step := new(scriptedStep)
					step.RunStub = func(_ context.Context, state exec.RunState) (bool, error) {
						state.ArtifactRepository().RegisterArtifact("image", volume, false)
						state.StoreResult(expectedGetPlan.ID, exec.GetResult{
							Name:          "image",
							ResourceCache: persistedResourceCache,
						})
						return true, nil
					}
					return step
				}

				parentRunState = exec.NewRunState(stepper, nil)

				privileged = false

			})

			JustBeforeEach(func() {
				delegate = engine.NewBuildStepDelegate(buildUnderTest, planID, parentRunState, fakeClock, false)
				imageSpec, resourceCache, fetchErr = delegate.FetchImage(context.TODO(), *expectedGetPlan, expectedCheckPlan, privileged)
			})

			It("succeeds", func() {
				Expect(fetchErr).ToNot(HaveOccurred())
			})

			It("returns an image spec containing the artifact", func() {
				Expect(imageSpec).To(Equal(runtime.ImageSpec{
					ImageArtifact:    volume,
					ResourceType:     "image",
					FetchedImageType: "docker",
					Privileged:       false,
				}))
			})

			It("returns back the resource cache stored in the result", func() {
				Expect(resourceCache.ID()).To(Equal(persistedResourceCache.ID()))
			})

			It("runs both check and get plans using the child state", func() {
				Expect(runPlans).To(Equal([]atc.Plan{
					*expectedCheckPlan,
					*expectedGetPlan,
				}))
			})

			It("records the resource cache as an image resource for the build", func() {
				var count int
				Expect(fixture.Conn.QueryRow(`
				SELECT COUNT(*)
				FROM build_image_resource_caches
				WHERE build_id = $1 AND resource_cache_id = $2
			`, realBuild.ID(), persistedResourceCache.ID()).Scan(&count)).To(Succeed())
				Expect(count).To(Equal(1))
			})

			Context("when privileged", func() {
				BeforeEach(func() {
					privileged = true
				})

				It("returns a privileged image spec", func() {
					Expect(imageSpec).To(Equal(runtime.ImageSpec{
						ImageArtifact:    volume,
						ResourceType:     "image",
						FetchedImageType: "docker",
						Privileged:       true,
					}))
				})
			})

			Context("when there is no check plan", func() {
				BeforeEach(func() {
					expectedCheckPlan = nil
				})

				It("does not run a CheckPlan", func() {
					Expect(runPlans).To(Equal([]atc.Plan{
						*expectedGetPlan,
					}))
				})
			})

			Context("when no resource factories are set", func() {
				It("runs both check and get plans (no metadata-only shortcut)", func() {
					runPlans = nil
					nativeDelegate := engine.NewBuildStepDelegate(build, planID, parentRunState, fakeClock, false)
					_, resCache, err := nativeDelegate.FetchImage(context.TODO(), *expectedGetPlan, expectedCheckPlan, false)
					Expect(err).ToNot(HaveOccurred())

					By("running both check and get plans")
					Expect(runPlans).To(Equal([]atc.Plan{*expectedCheckPlan, *expectedGetPlan}))

					By("returning a resource cache from the get step")
					Expect(resCache).ToNot(BeNil())
				})
			})

			Context("when the custom type is not registry-image (e.g. git-backed)", func() {
				BeforeEach(func() {
					expectedGetPlan = &atc.Plan{
						ID: planID + "/image-get",
						Get: &atc.GetPlan{
							Name:   "git-with-ado",
							Type:   "git",
							Source: atc.Source{"uri": "https://dev.azure.com/org/repo"},
						},
					}
					expectedCheckPlan = &atc.Plan{
						ID: planID + "/image-check",
						Check: &atc.CheckPlan{
							Name:   "git-with-ado",
							Type:   "git",
							Source: atc.Source{"uri": "https://dev.azure.com/org/repo"},
						},
					}
				})

				It("sets ImageSpec.ResourceType to the custom type name from the get plan", func() {
					Expect(fetchErr).ToNot(HaveOccurred())

					By("ResourceType is set to the custom type name so imageresolver.Image can map it")
					Expect(imageSpec.ResourceType).To(Equal("git-with-ado"))
				})

				It("names the type whose get produced the artifact, so an unmapped name is refused rather than pulled", func() {
					Expect(fetchErr).ToNot(HaveOccurred())
					Expect(imageSpec.FetchedImageType).To(Equal("git"))
				})

				It("still includes the artifact", func() {
					Expect(fetchErr).ToNot(HaveOccurred())
					Expect(imageSpec.ImageArtifact).ToNot(BeNil())
				})

				It("has an empty ImageURL since git types don't produce Docker URLs", func() {
					Expect(fetchErr).ToNot(HaveOccurred())
					Expect(imageSpec.ImageURL).To(BeEmpty())
				})
			})

			Context("when the custom type is registry-image", func() {
				BeforeEach(func() {
					var err error
					persistedResourceCache, err = fixture.ResourceCacheFactory.FindOrCreateResourceCache(
						db.ForBuild(realBuild.ID()),
						"registry-image",
						atc.Version{"digest": "sha256:abc123"},
						atc.Source{"repository": "my-org/custom-image"},
						nil,
						nil,
					)
					Expect(err).NotTo(HaveOccurred())

					expectedGetPlan = &atc.Plan{
						ID: planID + "/image-get",
						Get: &atc.GetPlan{
							Name:   "my-custom-registry-type",
							Type:   "registry-image",
							Source: atc.Source{"repository": "my-org/custom-image"},
						},
					}
					expectedCheckPlan = &atc.Plan{
						ID: planID + "/image-check",
						Check: &atc.CheckPlan{
							Name:   "my-custom-registry-type",
							Type:   "registry-image",
							Source: atc.Source{"repository": "my-org/custom-image"},
						},
					}

					stepper = func(p atc.Plan) exec.Step {
						runPlans = append(runPlans, p)

						vol := runtimetest.NewVolume("registry-image-handle")
						step := new(scriptedStep)
						step.RunStub = func(_ context.Context, state exec.RunState) (bool, error) {
							state.ArtifactRepository().RegisterArtifact("image", vol, false)
							state.StoreResult(expectedGetPlan.ID, exec.GetResult{
								Name:          "image",
								ResourceCache: persistedResourceCache,
							})
							return true, nil
						}
						return step
					}

					parentRunState = exec.NewRunState(stepper, nil)
				})

				It("uses ImageURL from the registry source (no ResourceType needed)", func() {
					Expect(fetchErr).ToNot(HaveOccurred())
					Expect(imageSpec.ImageURL).To(Equal("docker:///my-org/custom-image@sha256:abc123"))
				})

				It("does not set ResourceType since ImageURL is sufficient", func() {
					Expect(fetchErr).ToNot(HaveOccurred())
					Expect(imageSpec.ResourceType).To(BeEmpty())
					Expect(imageSpec.FetchedImageType).To(BeEmpty())
				})
			})

		})

		Describe("Metadata-only FetchImage persisted PostgreSQL state", func() {
			var (
				nativeDelegate    exec.BuildStepDelegate
				resourceConfig    db.ResourceConfig
				scope             db.ResourceConfigScope
				fallbackCache     db.ResourceCache
				registryGetPlan   *atc.Plan
				registryCheckPlan *atc.Plan
				runPlans          []atc.Plan
			)

			BeforeEach(func() {
				registryCheckPlan = &atc.Plan{
					ID: planID + "/image-check",
					Check: &atc.CheckPlan{
						Name:   "image",
						Type:   "registry-image",
						Source: atc.Source{"repository": "my-registry/my-image", "tag": "latest"},
					},
				}
				registryGetPlan = &atc.Plan{
					ID: planID + "/image-get",
					Get: &atc.GetPlan{
						Name:   "image",
						Type:   "registry-image",
						Source: atc.Source{"repository": "my-registry/my-image", "tag": "latest"},
						Params: atc.Params{},
					},
				}

				var err error
				resourceConfig, err = fixture.ResourceConfigFactory.FindOrCreateResourceConfig(
					"registry-image", registryGetPlan.Get.Source, nil,
				)
				Expect(err).NotTo(HaveOccurred())
				scope, err = resourceConfig.FindOrCreateScope(realBuild.TeamID(), nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(scope.SaveVersions(
					db.SpanContext{}, []atc.Version{{"digest": "sha256:abc123"}},
				)).To(Succeed())
				fallbackCache, err = fixture.ResourceCacheFactory.FindOrCreateResourceCache(
					db.ForBuild(realBuild.ID()), "registry-image",
					atc.Version{"digest": "sha256:fallback"},
					atc.Source{"repository": "fallback/image"}, nil, nil,
				)
				Expect(err).NotTo(HaveOccurred())

				runPlans = nil

				stepper := func(p atc.Plan) exec.Step {
					runPlans = append(runPlans, p)

					vol := runtimetest.NewVolume("fallback-image-handle")

					step := new(scriptedStep)
					step.RunStub = func(_ context.Context, state exec.RunState) (bool, error) {
						state.ArtifactRepository().RegisterArtifact("image", vol, false)
						state.StoreResult(registryGetPlan.ID, exec.GetResult{
							Name:          "image",
							ResourceCache: fallbackCache,
						})
						return true, nil
					}
					return step
				}

				parentRunState := exec.NewRunState(stepper, nil)
				nativeDelegate = engine.NewBuildStepDelegate(
					realBuild, planID, parentRunState, fakeClock, false,
					engine.WithResourceFactories(fixture.ResourceConfigFactory, fixture.ResourceCacheFactory, nil),
				)
			})

			It("resolves the image from DB without running any plans", func() {
				spec, cache, err := nativeDelegate.FetchImage(context.TODO(), *registryGetPlan, registryCheckPlan, false)
				Expect(err).ToNot(HaveOccurred())

				By("not executing any plans")
				Expect(runPlans).To(BeEmpty())

				By("returning an ImageSpec with the correct ImageURL")
				Expect(spec.ImageURL).To(Equal("docker:///my-registry/my-image@sha256:abc123"))
				Expect(spec.ImageArtifact).To(BeNil())
				Expect(spec.Privileged).To(BeFalse())

				By("returning the metadata resource cache")
				Expect(cache.ID()).To(BeNumerically(">", 0))
				Expect(cache.Version()).To(Equal(atc.Version{"digest": "sha256:abc123"}))
			})

			It("saves the image resource version for build tracking", func() {
				_, cache, err := nativeDelegate.FetchImage(context.TODO(), *registryGetPlan, registryCheckPlan, false)
				Expect(err).ToNot(HaveOccurred())
				var count int
				Expect(fixture.Conn.QueryRow(`
				SELECT COUNT(*) FROM build_image_resource_caches
				WHERE build_id = $1 AND resource_cache_id = $2
			`, realBuild.ID(), cache.ID()).Scan(&count)).To(Succeed())
				Expect(count).To(Equal(1))
			})

			It("creates the resource cache with the correct arguments", func() {
				_, cache, err := nativeDelegate.FetchImage(context.TODO(), *registryGetPlan, registryCheckPlan, false)
				Expect(err).ToNot(HaveOccurred())
				Expect(cache.ResourceConfig().ID()).To(Equal(resourceConfig.ID()))
				Expect(cache.Version()).To(Equal(atc.Version{"digest": "sha256:abc123"}))
				Expect(cache.BaseResourceType().Name).To(Equal("registry-image"))
			})

			It("passes privileged through to the ImageSpec", func() {
				spec, _, err := nativeDelegate.FetchImage(context.TODO(), *registryGetPlan, registryCheckPlan, true)
				Expect(err).ToNot(HaveOccurred())
				Expect(spec.Privileged).To(BeTrue())
			})

			Context("when loading the latest resource config version fails", func() {
				BeforeEach(func() {
					fakeResolver := new(imageresolvertesting.FakeResolver)
					wrappedScope := latestVersionErrorScope{
						ResourceConfigScope: scope,
						err:                 errors.New("latest version failed"),
					}
					wrappedConfig := fixedScopeResourceConfig{
						ResourceConfig: resourceConfig,
						scope:          wrappedScope,
					}
					wrappedFactory := fixedResourceConfigFactory{
						ResourceConfigFactory: fixture.ResourceConfigFactory,
						resourceConfig:        wrappedConfig,
					}

					nativeDelegate = engine.NewBuildStepDelegate(
						realBuild, planID, exec.NewRunState(func(p atc.Plan) exec.Step {
							runPlans = append(runPlans, p)
							return new(scriptedStep)
						}, nil), fakeClock, false,
						engine.WithResourceFactories(wrappedFactory, fixture.ResourceCacheFactory, fakeResolver),
					)
				})

				It("returns the database error without running fallback plans", func() {
					_, _, err := nativeDelegate.FetchImage(context.TODO(), *registryGetPlan, registryCheckPlan, false)
					Expect(err).To(MatchError("get latest version: latest version failed"))
					Expect(runPlans).To(BeEmpty())
				})
			})

			Context("when another team's build fetches the same image", func() {
				var (
					otherBuild    db.Build
					otherResolver *imageresolvertesting.FakeResolver
					otherDelegate exec.BuildStepDelegate
				)

				BeforeEach(func() {
					_, _, _, otherBuild = createEngineJobBuild(
						fixture,
						"other-team",
						atc.PipelineRef{Name: "some-pipeline"},
						atc.Config{Jobs: atc.JobConfigs{{Name: "some-job"}}},
						"some-user",
					)
					otherResolver = new(imageresolvertesting.FakeResolver)
					otherResolver.ResolveReturns("sha256:theirs", nil)
					otherDelegate = engine.NewBuildStepDelegate(
						otherBuild, planID, exec.NewRunState(func(p atc.Plan) exec.Step {
							runPlans = append(runPlans, p)
							return new(scriptedStep)
						}, nil), fakeClock, false,
						engine.WithResourceFactories(fixture.ResourceConfigFactory, fixture.ResourceCacheFactory, otherResolver),
					)
				})

				It("reads and writes its own team's history of the image, not this team's", func() {
					spec, _, err := otherDelegate.FetchImage(context.TODO(), *registryGetPlan, registryCheckPlan, false)
					Expect(err).ToNot(HaveOccurred())
					Expect(otherResolver.ResolveCallCount()).To(Equal(1))
					Expect(spec.ImageURL).To(Equal("docker:///my-registry/my-image@sha256:theirs"))

					theirs, err := resourceConfig.FindOrCreateScope(otherBuild.TeamID(), nil)
					Expect(err).NotTo(HaveOccurred())
					Expect(theirs.ID()).NotTo(Equal(scope.ID()))
					latest, found, err := theirs.LatestVersion()
					Expect(err).NotTo(HaveOccurred())
					Expect(found).To(BeTrue())
					Expect(atc.Version(latest.Version())).To(Equal(atc.Version{"digest": "sha256:theirs"}))

					mine, found, err := scope.LatestVersion()
					Expect(err).NotTo(HaveOccurred())
					Expect(found).To(BeTrue())
					Expect(atc.Version(mine.Version())).To(Equal(atc.Version{"digest": "sha256:abc123"}))
				})
			})

			Context("when no cached version exists in DB but resolver is available", func() {
				var fakeResolver *imageresolvertesting.FakeResolver

				BeforeEach(func() {
					registryGetPlan.Get.Source = atc.Source{"repository": "my-registry/no-cache", "tag": "latest"}
					registryCheckPlan.Check.Source = registryGetPlan.Get.Source
					fakeResolver = new(imageresolvertesting.FakeResolver)
					fakeResolver.ResolveReturns("sha256:resolved999", nil)

					nativeDelegate = engine.NewBuildStepDelegate(
						realBuild, planID, exec.NewRunState(func(p atc.Plan) exec.Step {
							runPlans = append(runPlans, p)
							return new(scriptedStep)
						}, nil), fakeClock, false,
						engine.WithResourceFactories(fixture.ResourceConfigFactory, fixture.ResourceCacheFactory, fakeResolver),
					)
				})

				It("resolves on-demand via the resolver without running plans", func() {
					spec, cache, err := nativeDelegate.FetchImage(context.TODO(), *registryGetPlan, registryCheckPlan, false)
					Expect(err).ToNot(HaveOccurred())

					By("not executing any plans")
					Expect(runPlans).To(BeEmpty())

					By("calling the resolver with correct args")
					Expect(fakeResolver.ResolveCallCount()).To(Equal(1))
					_, repo, tag, opts := fakeResolver.ResolveArgsForCall(0)
					auth := opts.Auth
					Expect(repo).To(Equal("my-registry/no-cache"))
					Expect(tag).To(Equal("latest"))
					Expect(auth).To(BeNil())

					By("saving the resolved version to DB")
					config, err := fixture.ResourceConfigFactory.FindOrCreateResourceConfig(
						"registry-image", registryGetPlan.Get.Source, nil,
					)
					Expect(err).NotTo(HaveOccurred())
					resolvedScope, err := config.FindOrCreateScope(realBuild.TeamID(), nil)
					Expect(err).NotTo(HaveOccurred())
					latest, found, err := resolvedScope.LatestVersion()
					Expect(err).NotTo(HaveOccurred())
					Expect(found).To(BeTrue())
					Expect(atc.Version(latest.Version())).To(Equal(atc.Version{"digest": "sha256:resolved999"}))

					By("returning an ImageSpec with the resolved image URL")
					Expect(spec.ImageURL).To(Equal("docker:///my-registry/no-cache@sha256:resolved999"))
					Expect(spec.ImageArtifact).To(BeNil())

					By("returning the metadata resource cache")
					Expect(cache.ID()).To(BeNumerically(">", 0))
					Expect(cache.Version()).To(Equal(atc.Version{"digest": "sha256:resolved999"}))
				})
			})

			Context("when on-demand resolve with basic auth credentials", func() {
				var fakeResolver *imageresolvertesting.FakeResolver

				BeforeEach(func() {
					fakeResolver = new(imageresolvertesting.FakeResolver)
					fakeResolver.ResolveReturns("sha256:authed123", nil)

					registryGetPlan.Get.Source = atc.Source{
						"repository": "private-registry.com/my-image",
						"tag":        "v2",
						"username":   "myuser",
						"password":   "mypass",
					}
					registryCheckPlan.Check.Source = registryGetPlan.Get.Source

					nativeDelegate = engine.NewBuildStepDelegate(
						realBuild, planID, exec.NewRunState(func(p atc.Plan) exec.Step { return new(scriptedStep) }, nil), fakeClock, false,
						engine.WithResourceFactories(fixture.ResourceConfigFactory, fixture.ResourceCacheFactory, fakeResolver),
					)
				})

				It("passes basic auth credentials to the resolver", func() {
					spec, _, err := nativeDelegate.FetchImage(context.TODO(), *registryGetPlan, registryCheckPlan, false)
					Expect(err).ToNot(HaveOccurred())

					Expect(fakeResolver.ResolveCallCount()).To(Equal(1))
					_, repo, tag, opts := fakeResolver.ResolveArgsForCall(0)
					auth := opts.Auth
					Expect(repo).To(Equal("private-registry.com/my-image"))
					Expect(tag).To(Equal("v2"))
					Expect(auth).ToNot(BeNil())
					Expect(auth.Username).To(Equal("myuser"))
					Expect(auth.Password).To(Equal("mypass"))

					Expect(spec.ImageURL).To(Equal("docker:///private-registry.com/my-image@sha256:authed123"))
				})
			})

			Context("when on-demand resolve of an insecure registry", func() {
				var fakeResolver *imageresolvertesting.FakeResolver

				BeforeEach(func() {
					fakeResolver = new(imageresolvertesting.FakeResolver)
					fakeResolver.ResolveReturns("sha256:insecure123", nil)

					registryGetPlan.Get.Source = atc.Source{
						"repository": "registry.example:5000/my-image",
						"insecure":   true,
					}
					registryCheckPlan.Check.Source = registryGetPlan.Get.Source

					nativeDelegate = engine.NewBuildStepDelegate(
						realBuild, planID, exec.NewRunState(func(p atc.Plan) exec.Step { return new(scriptedStep) }, nil), fakeClock, false,
						engine.WithResourceFactories(fixture.ResourceConfigFactory, fixture.ResourceCacheFactory, fakeResolver),
					)
				})

				It("tells the resolver the registry is insecure", func() {
					spec, _, err := nativeDelegate.FetchImage(context.TODO(), *registryGetPlan, registryCheckPlan, false)
					Expect(err).ToNot(HaveOccurred())

					Expect(fakeResolver.ResolveCallCount()).To(Equal(1))
					_, _, _, opts := fakeResolver.ResolveArgsForCall(0)
					Expect(opts.Insecure).To(BeTrue())
					Expect(spec.ImageURL).To(Equal("docker:///registry.example:5000/my-image@sha256:insecure123"))
				})
			})

			Context("when on-demand resolve fails", func() {
				var fakeResolver *imageresolvertesting.FakeResolver

				BeforeEach(func() {
					registryGetPlan.Get.Source = atc.Source{"repository": "my-registry/failing", "tag": "latest"}
					registryCheckPlan.Check.Source = registryGetPlan.Get.Source
					fakeResolver = new(imageresolvertesting.FakeResolver)
					fakeResolver.ResolveReturns("", fmt.Errorf("registry unreachable"))

					nativeDelegate = engine.NewBuildStepDelegate(
						realBuild, planID, exec.NewRunState(func(p atc.Plan) exec.Step { return new(scriptedStep) }, nil), fakeClock, false,
						engine.WithResourceFactories(fixture.ResourceConfigFactory, fixture.ResourceCacheFactory, fakeResolver),
					)
				})

				It("returns an error instead of falling back to pods", func() {
					_, _, err := nativeDelegate.FetchImage(context.TODO(), *registryGetPlan, registryCheckPlan, false)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("on-demand image resolve"))
					Expect(err.Error()).To(ContainSubstring("registry unreachable"))
				})
			})

			Context("when no cached version exists and no resolver is available", func() {
				BeforeEach(func() {
					registryGetPlan.Get.Source = atc.Source{"repository": "my-registry/fallback", "tag": "latest"}
					registryCheckPlan.Check.Source = registryGetPlan.Get.Source
				})

				It("falls back to running check+get plans", func() {
					spec, cache, err := nativeDelegate.FetchImage(context.TODO(), *registryGetPlan, registryCheckPlan, false)
					Expect(err).ToNot(HaveOccurred())

					By("running check and get plans as fallback")
					Expect(runPlans).To(HaveLen(2))

					By("returning an ImageSpec with an artifact from the fallback get")
					Expect(spec.ImageArtifact).ToNot(BeNil())

					By("returning the resource cache from the fallback get")
					Expect(cache.ID()).To(Equal(fallbackCache.ID()))
				})
			})

			Context("when the source sets a field the native resolve does not understand", func() {
				var fakeResolver *imageresolvertesting.FakeResolver

				// A registry-image get skips the download (atc.FetchImagePlan),
				// and a skip-download get registers no artifact (a nil one).
				skipDownloadDelegate := func(credVars vars.Variables) exec.BuildStepDelegate {
					return engine.NewBuildStepDelegate(
						realBuild, planID, exec.NewRunState(func(p atc.Plan) exec.Step {
							runPlans = append(runPlans, p)
							step := new(scriptedStep)
							step.RunStub = func(_ context.Context, state exec.RunState) (bool, error) {
								state.ArtifactRepository().RegisterArtifact("image", nil, false)
								state.StoreResult(registryGetPlan.ID, exec.GetResult{
									Name:          "image",
									ResourceCache: fallbackCache,
								})
								return true, nil
							}
							return step
						}, credVars), fakeClock, false,
						engine.WithResourceFactories(fixture.ResourceConfigFactory, fixture.ResourceCacheFactory, fakeResolver),
					)
				}

				BeforeEach(func() {
					registryGetPlan.Get.Source = atc.Source{"repository": "my-registry/my-image", "ca_certs": []any{"-----BEGIN CERTIFICATE-----"}}
					registryCheckPlan.Check.Source = registryGetPlan.Get.Source
					fakeResolver = new(imageresolvertesting.FakeResolver)
					fakeResolver.ResolveReturns("sha256:never", nil)
					nativeDelegate = skipDownloadDelegate(nil)
				})

				It("runs the image's check and get plans instead of resolving natively", func() {
					spec, cache, err := nativeDelegate.FetchImage(context.TODO(), *registryGetPlan, registryCheckPlan, false)
					Expect(err).ToNot(HaveOccurred())

					Expect(fakeResolver.ResolveCallCount()).To(BeZero())
					Expect(runPlans).To(HaveLen(2))
					Expect(cache.ID()).To(Equal(fallbackCache.ID()))
					Expect(spec.ImageArtifact).To(BeNil())
					Expect(spec.ImageURL).To(Equal("docker:///my-registry/my-image@sha256:fallback"))
				})

				Context("when the repository is a ((var))", func() {
					BeforeEach(func() {
						registryGetPlan.Get.Source = atc.Source{"repository": "((registry))/my-image", "ca_certs": []any{"-----BEGIN CERTIFICATE-----"}}
						registryCheckPlan.Check.Source = registryGetPlan.Get.Source
						nativeDelegate = skipDownloadDelegate(vars.StaticVariables{"registry": "registry.example"})
					})

					It("builds the image URL from the evaluated source", func() {
						spec, _, err := nativeDelegate.FetchImage(context.TODO(), *registryGetPlan, registryCheckPlan, false)
						Expect(err).ToNot(HaveOccurred())

						Expect(fakeResolver.ResolveCallCount()).To(BeZero())
						Expect(spec.ImageURL).To(Equal("docker:///registry.example/my-image@sha256:fallback"))
					})
				})
			})

			Context("when the resource type is not registry-image", func() {
				BeforeEach(func() {
					registryGetPlan.Get.Type = "custom-type"
				})

				It("falls back to running check+get plans", func() {
					_, cache, err := nativeDelegate.FetchImage(context.TODO(), *registryGetPlan, registryCheckPlan, false)
					Expect(err).ToNot(HaveOccurred())

					By("running plans because non-registry-image type falls back")
					Expect(runPlans).To(HaveLen(2))
					Expect(cache.ID()).To(Equal(fallbackCache.ID()))
				})
			})
		})

		Describe("ConstructAcrossSubsteps", func() {
			planIDPtr := func(p atc.PlanID) *atc.PlanID {
				return &p
			}

			It("constructs the across substeps and emits them as a build event", func() {
				template := []byte(`{
				"id": "on-success-id",
				"on_success": {
					"step": {
						"id": "put-id",
						"put": {
							"name": "((.:v1))",
							"type": "some-type",
							"params": {
								"p1": "((.:v2))",
								"p2": "howdy ((.:v3))",
								"untouched": "((v1))"
							}
						}
					},
					"on_success": {
						"id": "get-id",
						"get": {
							"name": "((.:v1))",
							"type": "some-type",
							"version_from": "put-id"
						}
					}
				}
			}`)
				substeps, err := delegate.ConstructAcrossSubsteps(template, []atc.AcrossVar{
					{Var: "v1"},
					{Var: "v2"},
					{Var: "v3"},
				}, [][]any{
					{"a1", "b1", "c1"},
					{"a1", "b1", "c2"},
				})
				Expect(err).ToNot(HaveOccurred())

				expectedSubstepPlans := []atc.VarScopedPlan{
					{
						Values: []any{"a1", "b1", "c1"},
						Step: atc.Plan{
							ID: "some-plan-id/0/0",
							OnSuccess: &atc.OnSuccessPlan{
								Step: atc.Plan{
									ID: "some-plan-id/0/1",
									Put: &atc.PutPlan{
										Name: "a1",
										Type: "some-type",
										Params: atc.Params{
											"p1":        "b1",
											"p2":        "howdy c1",
											"untouched": "((v1))",
										},
									},
								},
								Next: atc.Plan{
									ID: "some-plan-id/0/2",
									Get: &atc.GetPlan{
										Name:        "a1",
										Type:        "some-type",
										VersionFrom: planIDPtr("some-plan-id/0/1"),
									},
								},
							},
						},
					},
					{
						Values: []any{"a1", "b1", "c2"},
						Step: atc.Plan{
							ID: "some-plan-id/1/0",
							OnSuccess: &atc.OnSuccessPlan{
								Step: atc.Plan{
									ID: "some-plan-id/1/1",
									Put: &atc.PutPlan{
										Name: "a1",
										Type: "some-type",
										Params: atc.Params{
											"p1":        "b1",
											"p2":        "howdy c2",
											"untouched": "((v1))",
										},
									},
								},
								Next: atc.Plan{
									ID: "some-plan-id/1/2",
									Get: &atc.GetPlan{
										Name:        "a1",
										Type:        "some-type",
										VersionFrom: planIDPtr("some-plan-id/1/1"),
									},
								},
							},
						},
					},
				}

				By("interpolating the var values into the substep plans")
				Expect(substeps).To(Equal(expectedSubstepPlans))

				By("emitting the public plans as a build event")
				Expect(len(build.events)).To(Equal(1))
				Expect(build.events[0]).To(Equal(event.AcrossSubsteps{
					Time: now.Unix(),
					Substeps: []*json.RawMessage{
						expectedSubstepPlans[0].Public(),
						expectedSubstepPlans[1].Public(),
					},
					Origin: event.Origin{
						ID: "some-plan-id",
					},
				}))
			})

			It("doesn't transform Get.VersionFrom if the referenced PlanID isn't a part of the substep", func() {
				template := []byte(`{
				"id": "get-id",
				"get": {
					"name": "((.:v1))",
					"type": "some-type",
					"version_from": "external-id"
				}
			}`)
				substeps, err := delegate.ConstructAcrossSubsteps(template, []atc.AcrossVar{
					{Var: "v1"},
				}, [][]any{
					{"a1"},
				})
				Expect(err).ToNot(HaveOccurred())

				expectedSubstepPlans := []atc.VarScopedPlan{
					{
						Values: []any{"a1"},
						Step: atc.Plan{
							ID: "some-plan-id/0/0",
							Get: &atc.GetPlan{
								Name:        "a1",
								Type:        "some-type",
								VersionFrom: planIDPtr("external-id"),
							},
						},
					},
				}

				By("interpolating the var values into the substep plans")
				Expect(substeps).To(Equal(expectedSubstepPlans))

				By("emitting the public plans as a build event")
				Expect(len(build.events)).To(Equal(1))
				Expect(build.events[0]).To(Equal(event.AcrossSubsteps{
					Time: now.Unix(),
					Substeps: []*json.RawMessage{
						expectedSubstepPlans[0].Public(),
					},
					Origin: event.Origin{
						ID: "some-plan-id",
					},
				}))
			})

			It("maps a run_pipeline input's From to its own iteration's call, and leaves an outside call alone", func() {
				template := []byte(`{
				"id": "do-id",
				"do": [
					{
						"id": "compose-id",
						"run_pipeline": {"name": "landing-compose", "wait": true}
					},
					{
						"id": "land-id",
						"run_pipeline": {
							"name": "landing-land",
							"wait": true,
							"inputs": {
								"composition": {"from": "compose-id", "result": "composition"},
								"base": {"from": "external-id", "result": "base"}
							}
						}
					}
				]
			}`)
				substeps, err := delegate.ConstructAcrossSubsteps(template, []atc.AcrossVar{
					{Var: "v1"},
				}, [][]any{
					{"a1"},
					{"a2"},
				})
				Expect(err).ToNot(HaveOccurred())
				Expect(substeps).To(HaveLen(2))

				for i, substep := range substeps {
					land := (*substep.Step.Do)[1]
					Expect(land.RunPipeline.Inputs).To(Equal(map[string]atc.RunPipelineInputPlan{
						"composition": {From: atc.PlanID(fmt.Sprintf("some-plan-id/%d/1", i)), Result: "composition"},
						"base":        {From: "external-id", Result: "base"},
					}))
				}
			})

			It("handles all PlanID fields in the atc.Plan", func() {
				// handledFields are the fields of type PlanID that are properly
				// handled in ConstructAcrossSubsteps (i.e. that get mapped to the
				// appropriate plan ID within the substep). If a new PlanID field
				// is added to atc.Plan or one of its subtypes, it must be properly
				// handled and added to this list.
				handledFields := []string{"ID", "Get.VersionFrom", "RunPipeline.Inputs.value.From"}

				var dereference func(reflect.Type) reflect.Type
				dereference = func(rt reflect.Type) reflect.Type {
					switch rt.Kind() {
					case reflect.Pointer, reflect.Array, reflect.Slice:
						return dereference(rt.Elem())
					default:
						return rt
					}
				}

				planIDType := reflect.TypeOf(atc.PlanID(""))

				seen := map[reflect.Type]bool{}
				var walk func([]string, reflect.Type)
				walk = func(paths []string, rt reflect.Type) {
					rt = dereference(rt)

					fieldPath := strings.Join(paths, ".")
					if rt == planIDType && !slices.Contains(handledFields, fieldPath) {
						Fail(fmt.Sprintf("ConstructAcrossSubsteps does not handle PlanID field %q", fieldPath))
					}

					// Avoid recursing infinitely since atc.Plan is a recursive type
					if seen[rt] {
						return
					}
					seen[rt] = true

					if rt.Kind() == reflect.Map {
						walk(append(paths, "key"), rt.Key())
						walk(append(paths, "value"), rt.Elem())
					}

					if rt.Kind() == reflect.Struct {
						for i := 0; i < rt.NumField(); i++ {
							field := rt.Field(i)
							walk(append(paths, field.Name), field.Type)
						}
					}
				}

				walk(nil, reflect.TypeOf(atc.Plan{}))
			})
		})

		Describe("Stdout", func() {
			var writer io.Writer

			BeforeEach(func() {
				writer = delegate.Stdout()
			})

			Describe("writing to the writer", func() {
				var writtenBytes int
				var writeErr error

				Context("when saving the event succeeds", func() {
					BeforeEach(func() {
						writtenBytes, writeErr = writer.Write([]byte("hello\nworld"))
						writer.(io.Closer).Close()
					})

					It("returns the length of the string, and no error", func() {
						Expect(writtenBytes).To(Equal(len("hello\nworld")))
						Expect(writeErr).ToNot(HaveOccurred())
					})

					It("saves a log event", func() {
						Expect(len(build.events)).To(Equal(2))
						Expect(build.events[0]).To(Equal(event.Log{
							Time:    now.Unix(),
							Payload: "hello\n",
							Origin: event.Origin{
								Source: event.OriginSourceStdout,
								ID:     "some-plan-id",
							},
						}))
						Expect(build.events[1]).To(Equal(event.Log{
							Time:    now.Unix(),
							Payload: "world",
							Origin: event.Origin{
								Source: event.OriginSourceStdout,
								ID:     "some-plan-id",
							},
						}))
					})
				})

				Context("when saving the event fails", func() {
					disaster := errors.New("nope")

					BeforeEach(func() {
						build.saveErr = disaster
						writtenBytes, writeErr = writer.Write([]byte("hello\nworld"))
						writer.(io.Closer).Close()
					})

					It("returns 0 length, and the error", func() {
						Expect(writtenBytes).To(Equal(0))
						Expect(writeErr).To(Equal(disaster))
					})
				})

				Context("caches any text after \\n or \\r", func() {
					Context("when the data only contains \\n", func() {
						BeforeEach(func() {
							writtenBytes, writeErr = writer.Write([]byte("hello\nworld"))
						})

						It("returns the length of the string, and no error", func() {
							Expect(writtenBytes).To(Equal(len("hello\nworld")))
							Expect(writeErr).ToNot(HaveOccurred())
						})

						It("saves two log events", func() {
							Expect(len(build.events)).To(Equal(1))
							Expect(build.events[0]).To(Equal(event.Log{
								Time:    now.Unix(),
								Payload: "hello\n",
								Origin: event.Origin{
									Source: event.OriginSourceStdout,
									ID:     "some-plan-id",
								},
							}))

							writer.(io.Closer).Close()
							Expect(len(build.events)).To(Equal(2), "second event is cached and only written after writer.Close() is called")
							Expect(build.events[1]).To(Equal(event.Log{
								Time:    now.Unix(),
								Payload: "world",
								Origin: event.Origin{
									Source: event.OriginSourceStdout,
									ID:     "some-plan-id",
								},
							}))
						})
					})

					Context("when the data only contains \\r", func() {
						BeforeEach(func() {
							writtenBytes, writeErr = writer.Write([]byte("hello\rworld"))
						})

						It("returns the length of the string, and no error", func() {
							Expect(writtenBytes).To(Equal(len("hello\rworld")))
							Expect(writeErr).ToNot(HaveOccurred())
						})

						It("saves two log events, breaking on \\r", func() {
							Expect(len(build.events)).To(Equal(1))
							Expect(build.events[0]).To(Equal(event.Log{
								Time:    now.Unix(),
								Payload: "hello\r",
								Origin: event.Origin{
									Source: event.OriginSourceStdout,
									ID:     "some-plan-id",
								},
							}))

							writer.(io.Closer).Close()
							Expect(len(build.events)).To(Equal(2), "second event is cached and only written after writer.Close() is called")
							Expect(build.events[1]).To(Equal(event.Log{
								Time:    now.Unix(),
								Payload: "world",
								Origin: event.Origin{
									Source: event.OriginSourceStdout,
									ID:     "some-plan-id",
								},
							}))
						})
					})

					Context("when the data contains \\n and \\r", func() {
						BeforeEach(func() {
							writtenBytes, writeErr = writer.Write([]byte("hello\nbeautiful\rworld\n"))
							writer.(io.Closer).Close()
						})

						It("returns the length of the string, and no error", func() {
							Expect(writtenBytes).To(Equal(len("hello\nbeautiful\rworld\n")))
							Expect(writeErr).ToNot(HaveOccurred())
						})

						It("writer prefers breaking on the last \\n over \\r", func() {
							Expect(len(build.events)).To(Equal(1))
							Expect(build.events[0]).To(Equal(event.Log{
								Time:    now.Unix(),
								Payload: "hello\nbeautiful\rworld\n",
								Origin: event.Origin{
									Source: event.OriginSourceStdout,
									ID:     "some-plan-id",
								},
							}))
						})
					})

					Context("when the data does not contain \\n or \\r", func() {
						BeforeEach(func() {
							writtenBytes, writeErr = writer.Write([]byte("hello world"))
						})

						It("returns the length of the string, no error, and does not log the event", func() {
							Expect(writtenBytes).To(Equal(len("hello world")))
							Expect(writeErr).ToNot(HaveOccurred())
							Expect(len(build.events)).To(Equal(0), "first payload should be entirely cached")
						})

						It("flushes the payload after 1 second", func() {
							Expect(len(build.events)).To(Equal(0), "first payload should be entirely cached")

							fakeClock.Increment(time.Second)
							writtenBytes, writeErr = writer.Write([]byte("!!!"))
							Expect(writtenBytes).To(Equal(len("!!!")))
							Expect(writeErr).ToNot(HaveOccurred())

							Expect(len(build.events)).To(Equal(1), "entire payload should be flushed")
							Expect(build.events[0]).To(Equal(event.Log{
								Time:    fakeClock.Now().Unix(),
								Payload: "hello world!!!",
								Origin: event.Origin{
									Source: event.OriginSourceStdout,
									ID:     "some-plan-id",
								},
							}))

							writer.(io.Closer).Close()
							Expect(len(build.events)).To(Equal(1), "no more events should be written")
						})
					})
				})
			})
		})

		Describe("Stderr", func() {
			var writer io.Writer

			BeforeEach(func() {
				writer = delegate.Stderr()
			})

			Describe("writing to the writer", func() {
				var writtenBytes int
				var writeErr error

				JustBeforeEach(func() {
					writtenBytes, writeErr = writer.Write([]byte("hello\n"))
					writer.(io.Closer).Close()
				})

				Context("when saving the event succeeds", func() {
					It("returns the length of the string, and no error", func() {
						Expect(writtenBytes).To(Equal(len("hello\n")))
						Expect(writeErr).ToNot(HaveOccurred())
					})

					It("saves a log event", func() {
						Expect(len(build.events)).To(Equal(1))
						Expect(build.events[0]).To(Equal(event.Log{
							Time:    now.Unix(),
							Payload: "hello\n",
							Origin: event.Origin{
								Source: event.OriginSourceStderr,
								ID:     "some-plan-id",
							},
						}))
					})
				})

				Context("when saving the event fails", func() {
					disaster := errors.New("nope")

					BeforeEach(func() {
						build.saveErr = disaster
					})

					It("returns 0 length, and the error", func() {
						Expect(writtenBytes).To(Equal(0))
						Expect(writeErr).To(Equal(disaster))
					})
				})
			})
		})

		Describe("Errored", func() {
			JustBeforeEach(func() {
				delegate.Errored(logger, "fake error message")
			})

			Context("when saving the event succeeds", func() {
				It("saves it with the current time", func() {
					Expect(len(build.events)).To(Equal(1))
					Expect(build.events[0]).To(Equal(event.Error{
						Time:    now.Unix(),
						Message: "fake error message",
						Origin: event.Origin{
							ID: "some-plan-id",
						},
					}))
				})
			})

			Context("when saving the event fails", func() {
				disaster := errors.New("nope")

				BeforeEach(func() {
					build.saveErr = disaster
				})

				It("logs an error", func() {
					logs := logger.Logs()
					Expect(len(logs)).To(Equal(1))
					Expect(logs[0].Message).To(Equal("test.failed-to-save-error-event"))
					Expect(logs[0].Data).To(Equal(lager.Data{"error": "nope"}))
				})
			})
		})

		Describe("Secrets redaction", func() {
			var (
				runState     exec.RunState
				writer       io.Writer
				writtenBytes int
				writeErr     error
			)

			BeforeEach(func() {
				runState = exec.NewRunState(noopStepper, credVars)
				delegate = engine.NewBuildStepDelegate(build, "some-plan-id", runState, fakeClock, false)

				runState.Get(vars.Reference{Path: "source-param"})
				runState.Get(vars.Reference{Path: "git-key"})
			})

			Context("Stdout", func() {
				Context("single-line secret", func() {
					JustBeforeEach(func() {
						writer = delegate.Stdout()
						writtenBytes, writeErr = writer.Write([]byte("ok super-secret-source ok"))
						writer.(io.Closer).Close()
					})

					It("should be redacted", func() {
						Expect(writeErr).To(BeNil())
						Expect(writtenBytes).To(Equal(len("ok super-secret-source ok")))
						Expect(len(build.events)).To(Equal(1))
						Expect(build.events[0]).To(Equal(event.Log{
							Time:    now.Unix(),
							Payload: "ok ((redacted)) ok",
							Origin: event.Origin{
								Source: event.OriginSourceStdout,
								ID:     "some-plan-id",
							},
						}))
					})
				})

				Context("multi-line secret", func() {
					var logLines string

					JustBeforeEach(func() {
						logLines = "ok123ok\nok456ok\nok789ok\n"
						writer = delegate.Stdout()
						writtenBytes, writeErr = writer.Write([]byte(logLines))
						writer.(io.Closer).Close()
					})

					It("should be redacted", func() {
						Expect(writeErr).To(BeNil())
						Expect(writtenBytes).To(Equal(len(logLines)))
						Expect(len(build.events)).To(Equal(1))
						Expect(build.events[0]).To(Equal(event.Log{
							Time:    now.Unix(),
							Payload: "ok((redacted))ok\nok((redacted))ok\nok((redacted))ok\n",
							Origin: event.Origin{
								Source: event.OriginSourceStdout,
								ID:     "some-plan-id",
							},
						}))
					})
				})

				Context("multi-line secret with random log chunk", func() {
					JustBeforeEach(func() {
						writer = delegate.Stdout()
						writtenBytes, writeErr = writer.Write([]byte("ok123ok\nok4"))
						writtenBytes, writeErr = writer.Write([]byte("56ok\nok789ok\n"))
						writer.(io.Closer).Close()
					})

					It("should be redacted", func() {
						Expect(len(build.events)).To(Equal(2))
						Expect(build.events[0]).To(Equal(event.Log{
							Time:    now.Unix(),
							Payload: "ok((redacted))ok\n",
							Origin: event.Origin{
								Source: event.OriginSourceStdout,
								ID:     "some-plan-id",
							},
						}))
						Expect(build.events[1]).To(Equal(event.Log{
							Time:    now.Unix(),
							Payload: "ok((redacted))ok\nok((redacted))ok\n",
							Origin: event.Origin{
								Source: event.OriginSourceStdout,
								ID:     "some-plan-id",
							},
						}))
					})
				})

				Context("is disabled", func() {
					BeforeEach(func() {
						delegate = engine.NewBuildStepDelegate(build, "some-plan-id", runState, fakeClock, true)
					})

					It("does not redact secrets", func() {
						writer = delegate.Stdout()
						writtenBytes, writeErr = writer.Write([]byte("ok super-secret-source ok"))
						writer.(io.Closer).Close()
						Expect(writeErr).To(BeNil())
						Expect(writtenBytes).To(Equal(len("ok super-secret-source ok")))
						Expect(len(build.events)).To(Equal(1))
						Expect(build.events[0]).To(Equal(event.Log{
							Time:    now.Unix(),
							Payload: "ok super-secret-source ok",
							Origin: event.Origin{
								Source: event.OriginSourceStdout,
								ID:     "some-plan-id",
							},
						}))
					})
				})
			})

			Context("Stderr", func() {
				Context("single-line secret", func() {
					JustBeforeEach(func() {
						writer = delegate.Stderr()
						writtenBytes, writeErr = writer.Write([]byte("ok super-secret-source ok"))
						writer.(io.Closer).Close()
					})

					It("should be redacted", func() {
						Expect(writeErr).To(BeNil())
						Expect(writtenBytes).To(Equal(len("ok super-secret-source ok")))
						Expect(len(build.events)).To(Equal(1))
						Expect(build.events[0]).To(Equal(event.Log{
							Time:    now.Unix(),
							Payload: "ok ((redacted)) ok",
							Origin: event.Origin{
								Source: event.OriginSourceStderr,
								ID:     "some-plan-id",
							},
						}))
					})
				})

				Context("multi-line secret", func() {
					var logLines string

					JustBeforeEach(func() {
						logLines = "{\nok123ok\nok456ok\nok789ok\n}\n"
						writer = delegate.Stderr()
						writtenBytes, writeErr = writer.Write([]byte(logLines))
						writer.(io.Closer).Close()
					})

					It("should be redacted", func() {
						Expect(writeErr).To(BeNil())
						Expect(writtenBytes).To(Equal(len(logLines)))
						Expect(len(build.events)).To(Equal(1))
						Expect(build.events[0]).To(Equal(event.Log{
							Time:    now.Unix(),
							Payload: "{\nok((redacted))ok\nok((redacted))ok\nok((redacted))ok\n}\n",
							Origin: event.Origin{
								Source: event.OriginSourceStderr,
								ID:     "some-plan-id",
							},
						}))
					})
				})

				Context("multi-line secret with random log chunk", func() {
					JustBeforeEach(func() {
						writer = delegate.Stderr()
						writtenBytes, writeErr = writer.Write([]byte("ok123ok\nok4"))
						writtenBytes, writeErr = writer.Write([]byte("56ok\nok789ok\n"))
						writer.(io.Closer).Close()
					})

					It("should be redacted", func() {
						Expect(len(build.events)).To(Equal(2))
						Expect(build.events[0]).To(Equal(event.Log{
							Time:    now.Unix(),
							Payload: "ok((redacted))ok\n",
							Origin: event.Origin{
								Source: event.OriginSourceStderr,
								ID:     "some-plan-id",
							},
						}))
						Expect(build.events[1]).To(Equal(event.Log{
							Time:    now.Unix(),
							Payload: "ok((redacted))ok\nok((redacted))ok\n",
							Origin: event.Origin{
								Source: event.OriginSourceStderr,
								ID:     "some-plan-id",
							},
						}))
					})
				})

				Context("is disabled", func() {
					BeforeEach(func() {
						delegate = engine.NewBuildStepDelegate(build, "some-plan-id", runState, fakeClock, true)
					})

					It("does not redact secrets", func() {
						writer = delegate.Stderr()
						writtenBytes, writeErr = writer.Write([]byte("ok super-secret-source ok"))
						writer.(io.Closer).Close()
						Expect(writeErr).To(BeNil())
						Expect(writtenBytes).To(Equal(len("ok super-secret-source ok")))
						Expect(len(build.events)).To(Equal(1))
						Expect(build.events[0]).To(Equal(event.Log{
							Time:    now.Unix(),
							Payload: "ok super-secret-source ok",
							Origin: event.Origin{
								Source: event.OriginSourceStderr,
								ID:     "some-plan-id",
							},
						}))
					})
				})
			})

			// An error message is build output too: a step's failure can
			// echo a value it interpolated.
			Context("Errored", func() {
				It("redacts a tracked secret from the message", func() {
					delegate.Errored(logger, "fetching super-secret-source: 403")
					Expect(build.events).To(Equal([]atc.Event{event.Error{
						Time:    now.Unix(),
						Message: "fetching ((redacted)): 403",
						Origin: event.Origin{
							ID: "some-plan-id",
						},
					}}))
				})

				Context("is disabled", func() {
					BeforeEach(func() {
						delegate = engine.NewBuildStepDelegate(build, "some-plan-id", runState, fakeClock, true)
					})

					It("does not redact secrets", func() {
						delegate.Errored(logger, "fetching super-secret-source: 403")
						Expect(build.events).To(Equal([]atc.Event{event.Error{
							Time:    now.Unix(),
							Message: "fetching super-secret-source: 403",
							Origin: event.Origin{
								ID: "some-plan-id",
							},
						}}))
					})
				})
			})
		})

		Describe("ContainerOwner", func() {
			It("should delegate to build", func() {
				Expect(delegate.ContainerOwner("some-plan")).To(Equal(
					db.NewBuildStepContainerOwner(realBuild.ID(), "some-plan", realBuild.TeamID()),
				))
			})
		})

	})
})
