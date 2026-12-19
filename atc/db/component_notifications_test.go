package db_test

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"time"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/db"
	"github.com/concourse/concourse/atc/db/dbtest"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Component Notifications", func() {
	// listenFor subscribes to the given channel and returns a function that
	// waits for a notification. The returned function unlistens when done and
	// returns true if a notification arrived within the timeout.
	listenFor := func(channel string) func() bool {
		signal, err := dbConn.Bus().ListenSignal(channel)
		Expect(err).NotTo(HaveOccurred())

		return func() bool {
			defer dbConn.Bus().UnlistenSignal(channel, signal)
			select {
			case <-signal.C():
				return true
			case <-time.After(2 * time.Second):
				return false
			}
		}
	}

	// createResourceScope creates a resource config scope for a resource,
	// using the same pattern as the existing tests.
	createResourceScope := func(resource db.Resource) db.ResourceConfigScope {
		GinkgoHelper()
		rc, err := resourceConfigFactory.FindOrCreateResourceConfig(
			resource.Type(),
			resource.Source(),
			nil,
		)
		Expect(err).NotTo(HaveOccurred())

		scope, err := rc.FindOrCreateScope(resource.TeamID(), intptr(resource.ID()))
		Expect(err).NotTo(HaveOccurred())
		return scope
	}

	createResourceTypeScope := func(rt db.ResourceType) db.ResourceConfigScope {
		GinkgoHelper()
		rc, err := resourceConfigFactory.FindOrCreateResourceConfig(
			rt.Type(),
			rt.Source(),
			nil,
		)
		Expect(err).NotTo(HaveOccurred())

		scope, err := rc.FindOrCreateScope(rt.TeamID(), nil)
		Expect(err).NotTo(HaveOccurred())
		return scope
	}

	Describe("LidarScanner notifications", func() {
		var (
			scenario *dbtest.Scenario
			resource db.Resource
			scope    db.ResourceConfigScope
		)

		BeforeEach(func() {
			scenario = dbtest.Setup(
				builder.WithPipeline(atc.Config{
					Resources: atc.ResourceConfigs{
						{
							Name:   "some-resource",
							Type:   "some-base-resource-type",
							Source: atc.Source{"some": "source"},
						},
					},
					Jobs: atc.JobConfigs{
						{
							Name: "some-job",
							PlanSequence: []atc.Step{
								{
									Config: &atc.GetStep{
										Name: "some-resource",
									},
								},
							},
						},
					},
				}),
			)

			resource = scenario.Resource("some-resource")
			scope = createResourceScope(resource)
		})

		Describe("Resource.SetResourceConfigScope", func() {
			It("notifies the scanner when scope changes", func() {
				received := listenFor(atc.ComponentLidarScanner)

				err := resource.SetResourceConfigScope(scope)
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected scanner notification after SetResourceConfigScope")
			})

			It("does not notify the scanner when scope is unchanged", func() {
				// First call — sets the scope.
				err := resource.SetResourceConfigScope(scope)
				Expect(err).NotTo(HaveOccurred())

				// Second call — same scope, should not notify.
				received := listenFor(atc.ComponentLidarScanner)

				err = resource.SetResourceConfigScope(scope)
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeFalse(), "did not expect scanner notification when scope is unchanged")
			})
		})

		Describe("Resource.PinVersion", func() {
			It("notifies the scanner", func() {
				err := scope.SaveVersions(db.SpanContext{}, []atc.Version{{"ver": "1"}})
				Expect(err).NotTo(HaveOccurred())

				rcv, found, err := scope.FindVersion(atc.Version{"ver": "1"})
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue())

				// The version is the resource's only once the resource is on its scope.
				Expect(resource.SetResourceConfigScope(scope)).To(Succeed())

				received := listenFor(atc.ComponentLidarScanner)

				_, err = resource.PinVersion(rcv.ID())
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected scanner notification after PinVersion")
			})
		})

		Describe("Resource.UnpinVersion", func() {
			It("notifies the scanner", func() {
				err := scope.SaveVersions(db.SpanContext{}, []atc.Version{{"ver": "1"}})
				Expect(err).NotTo(HaveOccurred())

				rcv, found, err := scope.FindVersion(atc.Version{"ver": "1"})
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue())

				// The version is the resource's only once the resource is on its scope.
				Expect(resource.SetResourceConfigScope(scope)).To(Succeed())

				_, err = resource.PinVersion(rcv.ID())
				Expect(err).NotTo(HaveOccurred())

				received := listenFor(atc.ComponentLidarScanner)

				err = resource.UnpinVersion()
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected scanner notification after UnpinVersion")
			})
		})

		Describe("Resource.DisableVersion", func() {
			It("notifies the scanner", func() {
				err := scope.SaveVersions(db.SpanContext{}, []atc.Version{{"ver": "1"}})
				Expect(err).NotTo(HaveOccurred())

				rcv, found, err := scope.FindVersion(atc.Version{"ver": "1"})
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue())

				// The version is the resource's only once the resource is on its scope.
				Expect(resource.SetResourceConfigScope(scope)).To(Succeed())

				received := listenFor(atc.ComponentLidarScanner)

				err = resource.DisableVersion(rcv.ID())
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected scanner notification after DisableVersion")
			})
		})

		Describe("Resource.EnableVersion", func() {
			It("notifies the scanner", func() {
				err := scope.SaveVersions(db.SpanContext{}, []atc.Version{{"ver": "1"}})
				Expect(err).NotTo(HaveOccurred())

				rcv, found, err := scope.FindVersion(atc.Version{"ver": "1"})
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue())

				// The version is the resource's only once the resource is on its scope.
				Expect(resource.SetResourceConfigScope(scope)).To(Succeed())

				err = resource.DisableVersion(rcv.ID())
				Expect(err).NotTo(HaveOccurred())

				received := listenFor(atc.ComponentLidarScanner)

				err = resource.EnableVersion(rcv.ID())
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected scanner notification after EnableVersion")
			})
		})

		Describe("ResourceConfigScope.SaveVersions", func() {
			It("notifies the scanner when new versions are saved", func() {
				received := listenFor(atc.ComponentLidarScanner)

				err := scope.SaveVersions(db.SpanContext{}, []atc.Version{{"ver": "1"}})
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected scanner notification after SaveVersions with new version")
			})

			It("does not notify the scanner when re-saving existing versions", func() {
				// First save — inserts the version.
				err := scope.SaveVersions(db.SpanContext{}, []atc.Version{{"ver": "1"}})
				Expect(err).NotTo(HaveOccurred())

				// Second save — same version already exists.
				received := listenFor(atc.ComponentLidarScanner)

				err = scope.SaveVersions(db.SpanContext{}, []atc.Version{{"ver": "1"}})
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeFalse(), "did not expect scanner notification when re-saving existing version")
			})
		})

		Describe("ResourceConfigScope.UpdateLastCheckEndTime", func() {
			It("does not notify the scanner", func() {
				received := listenFor(atc.ComponentLidarScanner)

				_, err := scope.UpdateLastCheckEndTime(true)
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeFalse(), "did not expect scanner notification after UpdateLastCheckEndTime")
			})
		})
	})

	Describe("Build completion notifications", func() {
		var build db.Build

		BeforeEach(func() {
			var err error
			build, err = defaultTeam.CreateOneOffBuild()
			Expect(err).NotTo(HaveOccurred())

			started, err := build.Start(atc.Plan{})
			Expect(err).NotTo(HaveOccurred())
			Expect(started).To(BeTrue())
		})

		Describe("build.Finish notifies BuildReaper", func() {
			It("notifies the reaper", func() {
				received := listenFor(atc.ComponentBuildReaper)

				err := build.Finish(db.BuildStatusSucceeded)
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected reaper notification after build.Finish")
			})
		})

		Describe("build.Finish notifies CollectorBuilds", func() {
			It("notifies the build collector", func() {
				received := listenFor(atc.ComponentCollectorBuilds)

				err := build.Finish(db.BuildStatusSucceeded)
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected build collector notification after build.Finish")
			})
		})

		Describe("build.Finish notifies CollectorResourceCacheUses", func() {
			It("notifies the resource cache use collector", func() {
				received := listenFor(atc.ComponentCollectorResourceCacheUses)

				err := build.Finish(db.BuildStatusSucceeded)
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected resource cache use collector notification after build.Finish")
			})
		})

		Describe("build.Finish notifies CollectorChecks", func() {
			It("notifies the checks collector", func() {
				received := listenFor(atc.ComponentCollectorChecks)

				err := build.Finish(db.BuildStatusSucceeded)
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected checks collector notification after build.Finish")
			})
		})
	})

	Describe("Pipeline lifecycle notifications", func() {
		var pipeline db.Pipeline

		BeforeEach(func() {
			scenario := dbtest.Setup(
				builder.WithPipeline(atc.Config{
					Jobs: atc.JobConfigs{
						{
							Name: "some-job",
							PlanSequence: []atc.Step{
								{
									Config: &atc.TaskStep{
										Name:       "some-task",
										ConfigPath: "some-path",
									},
								},
							},
						},
					},
				}),
			)
			pipeline = scenario.Pipeline
		})

		Describe("pipeline.Archive notifies CollectorPipelines", func() {
			It("notifies the pipeline collector", func() {
				received := listenFor(atc.ComponentCollectorPipelines)

				err := pipeline.Archive()
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected pipeline collector notification after Archive")
			})
		})

		Describe("pipeline.Archive notifies CollectorTaskCaches", func() {
			It("notifies the task cache collector", func() {
				received := listenFor(atc.ComponentCollectorTaskCaches)

				err := pipeline.Archive()
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected task cache collector notification after Archive")
			})
		})

		Describe("pipeline.Destroy notifies CollectorPipelines", func() {
			It("notifies the pipeline collector", func() {
				received := listenFor(atc.ComponentCollectorPipelines)

				err := pipeline.Destroy()
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected pipeline collector notification after Destroy")
			})
		})

		Describe("pipeline.Pause notifies CollectorTaskCaches", func() {
			It("notifies the task cache collector", func() {
				received := listenFor(atc.ComponentCollectorTaskCaches)

				err := pipeline.Pause("test")
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected task cache collector notification after Pause")
			})
		})

		Describe("build.Finish notifies CollectorResourceCaches", func() {
			It("notifies the resource cache collector", func() {
				build, err := defaultTeam.CreateOneOffBuild()
				Expect(err).NotTo(HaveOccurred())

				started, err := build.Start(atc.Plan{})
				Expect(err).NotTo(HaveOccurred())
				Expect(started).To(BeTrue())

				received := listenFor(atc.ComponentCollectorResourceCaches)

				err = build.Finish(db.BuildStatusSucceeded)
				Expect(err).NotTo(HaveOccurred())

				Expect(received()).To(BeTrue(), "expected resource cache collector notification after build.Finish")
			})
		})
	})

	Describe("ResourceType scanner notifications", func() {
		var (
			rt    db.ResourceType
			scope db.ResourceConfigScope
		)

		BeforeEach(func() {
			scenario := dbtest.Setup(
				builder.WithPipeline(atc.Config{
					ResourceTypes: atc.ResourceTypes{
						{
							Name:   "some-type",
							Type:   "some-base-resource-type",
							Source: atc.Source{"some": "type-source"},
						},
					},
				}),
			)

			rt = scenario.ResourceType("some-type")
			scope = createResourceTypeScope(rt)
		})

		It("notifies the scanner when scope changes", func() {
			received := listenFor(atc.ComponentLidarScanner)

			err := rt.SetResourceConfigScope(scope)
			Expect(err).NotTo(HaveOccurred())

			Expect(received()).To(BeTrue(), "expected scanner notification after ResourceType.SetResourceConfigScope")
		})

		It("does not notify the scanner when scope is unchanged", func() {
			// First call — sets the scope.
			err := rt.SetResourceConfigScope(scope)
			Expect(err).NotTo(HaveOccurred())

			// Second call — same scope, should not notify.
			received := listenFor(atc.ComponentLidarScanner)

			err = rt.SetResourceConfigScope(scope)
			Expect(err).NotTo(HaveOccurred())

			Expect(received()).To(BeFalse(), "did not expect scanner notification when ResourceType scope is unchanged")
		})
	})
})

var _ = Describe("Pipeline run completion notifications", func() {
	// A run reaching a terminal status is announced on its own channel so a
	// walker can be event-driven. Poll stays the source of truth -- the bus
	// coalesces and silently drops -- but a completion that notifies nothing
	// forces every consumer to wait out a full sweep interval.
	listenForCompletion := func() func() bool {
		signal, err := dbConn.Bus().ListenSignal(atc.PipelineRunCompletedChannel)
		Expect(err).NotTo(HaveOccurred())

		return func() bool {
			defer dbConn.Bus().UnlistenSignal(atc.PipelineRunCompletedChannel, signal)
			select {
			case <-signal.C():
				return true
			case <-time.After(2 * time.Second):
				return false
			}
		}
	}

	It("notifies when a finished build terminalises the run", func() {
		fixture := createRunLifecycleFixture(basicRunConfig("entry"))
		entry := fixture.jobs["entry"]
		consumeObservedSchedule(entry)

		received := listenForCompletion()

		Expect(pendingRunBuild(entry).Finish(db.BuildStatusSucceeded)).To(Succeed())
		Expect(fixture.reloadRun().Status()).To(Equal(atc.RunStatusSucceeded))

		Expect(received()).To(BeTrue(), "expected a run completion notification once the run reached a terminal status")
	})

	It("notifies when consuming a schedule request settles the last outstanding debt", func() {
		fixture := createRunLifecycleFixture(basicRunConfig("entry"))
		entry := fixture.jobs["entry"]
		Expect(pendingRunBuild(entry).Finish(db.BuildStatusFailed)).To(Succeed())
		Expect(fixture.reloadRun().Status()).To(Equal(atc.RunStatusRunning), "schedule debt still blocks completion")

		received := listenForCompletion()

		consumeObservedSchedule(entry)
		Expect(fixture.reloadRun().Status()).To(Equal(atc.RunStatusFailed))

		Expect(received()).To(BeTrue(), "the scheduler's own completion attempt must announce the run too")
	})

	It("announces every completion site through the one notification helper", func() {
		// A new completion site that forgets to announce costs a walker a full
		// poll interval and fails no test, so the count is guarded here rather
		// than left to whoever adds the fifth site.
		//
		// The guard reads the parsed syntax tree rather than the file text,
		// because prose is not behaviour: the doc comment on the helper names
		// both channels, so a text scan stayed green when the helper itself
		// announced only one of them.
		announced, attempted := 0, 0
		// pipeline_run_*.go is the pipeline run's code, not the pipeline's: it
		// declares the helper and announces through AfterRunCompleted, so it
		// stays outside the per-file count, as it was before the scan took
		// every build_*, job_* and pipeline_* file.
		names := typeSourceFiles("build")
		names = append(names, typeSourceFiles("job")...)
		names = append(names, typeSourceFiles("pipeline", "pipeline_run_")...)
		for _, name := range names {
			file := parseCompletionSource(name)
			announces := callsToFunc(file, "announceRunCompletion")
			attempts := callsToFunc(file, "attemptRunCompletion")
			Expect(announces).To(
				Equal(attempts),
				name+" must announce every run completion it can cause",
			)
			announced += announces
			attempted += attempts
		}
		Expect(attempted).To(BeNumerically(">=", 4), "the four known completion sites must still be calling attemptRunCompletion")
		Expect(announced).To(Equal(attempted))

		lifecycle := parseCompletionSource("pipeline_run_lifecycle.go")
		Expect(channelsNotifiedBy(lifecycle, "announceRunCompletion")).To(ConsistOf(
			"atc.ComponentReclaimerPipelineRuns",
			"atc.ComponentLandingQueue",
			"atc.PipelineRunCompletedChannel",
		), "the helper must keep waking the reclaimer and announce the dedicated completion channel")
	})

	It("does not notify while the run is still running", func() {
		fixture := createRunLifecycleFixture(basicRunConfig("entry", "other"))
		entry := fixture.jobs["entry"]
		consumeObservedSchedule(entry)
		consumeObservedSchedule(fixture.jobs["other"])

		received := listenForCompletion()

		Expect(pendingRunBuild(entry).Finish(db.BuildStatusSucceeded)).To(Succeed())
		Expect(fixture.reloadRun().Status()).To(Equal(atc.RunStatusRunning))

		Expect(received()).To(BeFalse(), "a run with work still outstanding must not announce completion")
	})

	It("does not announce a completion whose transaction fails at commit", func() {
		// The announce is a wake-up for listeners that will then read the run
		// back, so it has to follow the commit: a listener woken by a
		// completion that rolled back reads a running run and either drops the
		// event or, worse, acts on the stale one it can still see. Ordering is
		// the whole content of the claim, and no spec that only watches a
		// successful commit can see it -- both orders look identical there.
		//
		// A DEFERRABLE INITIALLY DEFERRED constraint trigger is what makes the
		// difference observable: it fires at COMMIT, long after the terminal
		// publication has already flipped the row inside the transaction, so
		// an announce placed before tx.Commit() has already gone out by the
		// time the commit is refused.
		//
		// Two connections, because that announce would otherwise be issued
		// while this spec's own transaction still holds the suite's single
		// pooled connection, and database/sql would wait for it forever --
		// hanging the suite instead of failing this spec.
		dbConn.SetMaxOpenConns(2)
		DeferCleanup(func() { dbConn.SetMaxOpenConns(1) })

		fixture := createRunLifecycleFixture(basicRunConfig("entry"))
		entry := fixture.jobs["entry"]
		consumeObservedSchedule(entry)

		_, err := dbConn.Exec(`
			CREATE OR REPLACE FUNCTION refuse_terminal_run() RETURNS trigger AS $$
			BEGIN
				IF NEW.status <> 'running' THEN
					RAISE EXCEPTION 'refusing terminal run at commit';
				END IF;
				RETURN NEW;
			END $$ LANGUAGE plpgsql;
			CREATE CONSTRAINT TRIGGER refuse_terminal_run
				AFTER UPDATE ON pipeline_runs
				DEFERRABLE INITIALLY DEFERRED
				FOR EACH ROW EXECUTE FUNCTION refuse_terminal_run();
		`)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, err := dbConn.Exec(`DROP TRIGGER IF EXISTS refuse_terminal_run ON pipeline_runs; DROP FUNCTION IF EXISTS refuse_terminal_run()`)
			Expect(err).NotTo(HaveOccurred())
		})

		received := listenForCompletion()

		// The last build settles in its own transaction; the terminal
		// publication is the Run results component's, and it is that commit
		// the trigger refuses.
		Expect(pendingRunBuild(entry).Finish(db.BuildStatusSucceeded)).To(Succeed())
		_, err = dbtest.FinalizeRun(context.Background(), dbConn, fixture.factory, fixture.run.ID())
		Expect(err).To(HaveOccurred(), "the commit must have been refused")
		Expect(err.Error()).To(ContainSubstring("refusing terminal run at commit"))
		run, found, err := fixture.factory.GetRun(fixture.template, fixture.run.Number())
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(run.Status()).To(Equal(atc.RunStatusRunning), "rolled back: the run is still running")

		Expect(received()).To(BeFalse(), "a completion that never committed must not be announced")
	})
})

// parseCompletionSource parses one file of the package under test. Ginkgo runs
// with the package directory as the working directory, and the guard below
// needs the syntax tree rather than the bytes: a comment naming a helper or a
// channel is not a call to it.
func parseCompletionSource(name string) *ast.File {
	GinkgoHelper()
	file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
	Expect(err).NotTo(HaveOccurred())
	return file
}

// callsToFunc counts calls to an unqualified function in the parsed file.
func callsToFunc(file *ast.File, name string) int {
	count := 0
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == name {
			count++
		}
		return true
	})
	return count
}

// channelsNotifiedBy renders the argument of every `<x>.Notify(pkg.Channel)`
// call made inside the named function, so the guard sees what the code
// announces rather than what its comment says it announces.
func channelsNotifiedBy(file *ast.File, funcName string) []string {
	channels := []string{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != funcName || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			method, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || method.Sel.Name != "Notify" {
				return true
			}
			arg, ok := call.Args[0].(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := arg.X.(*ast.Ident)
			if !ok {
				return true
			}
			channels = append(channels, pkg.Name+"."+arg.Sel.Name)
			return true
		})
	}
	return channels
}
