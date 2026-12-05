package atc_test

import (
	"encoding/json"

	"github.com/concourse/concourse/atc"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("JobConfig", func() {
	Describe("RepeatsOnNodeLoss", func() {
		It("is true when the job does not say", func() {
			Expect(atc.JobConfig{}.RepeatsOnNodeLoss()).To(BeTrue())
		})

		It("is what the job says", func() {
			no, yes := false, true
			Expect(atc.JobConfig{RepeatOnNodeLoss: &no}.RepeatsOnNodeLoss()).To(BeFalse())
			Expect(atc.JobConfig{RepeatOnNodeLoss: &yes}.RepeatsOnNodeLoss()).To(BeTrue())
		})

		It("is read from repeat_on_node_loss in a pipeline", func() {
			var config atc.Config
			Expect(atc.UnmarshalConfig([]byte(`
jobs:
- name: off
  repeat_on_node_loss: false
  plan: []
- name: on
  repeat_on_node_loss: true
  plan: []
- name: unsaid
  plan: []
`), &config)).To(Succeed())

			Expect(config.Jobs[0].RepeatsOnNodeLoss()).To(BeFalse())
			Expect(config.Jobs[1].RepeatsOnNodeLoss()).To(BeTrue())
			Expect(config.Jobs[2].RepeatsOnNodeLoss()).To(BeTrue())
			Expect(config.Jobs[2].RepeatOnNodeLoss).To(BeNil())
		})

		It("is refused when it is not a boolean", func() {
			var config atc.Config
			Expect(atc.UnmarshalConfig([]byte(`
jobs:
- name: off
  repeat_on_node_loss: sometimes
  plan: []
`), &config)).ToNot(Succeed())
		})
	})

	Describe("Plan.WithoutRepeatOnNodeLoss", func() {
		It("marks every task, get and put of the plan, wherever it sits", func() {
			task := atc.Plan{Task: &atc.TaskPlan{Name: "unit"}}
			get := atc.Plan{Get: &atc.GetPlan{Name: "repo"}}
			put := atc.Plan{Put: &atc.PutPlan{Name: "image"}}
			hook := atc.Plan{Task: &atc.TaskPlan{Name: "notify"}}
			child := atc.Plan{RunPipeline: &atc.RunPipelinePlan{Name: "unit-tests", Wait: true}}
			attempts := atc.RetryPlan{
				{Task: &atc.TaskPlan{Name: "flaky"}},
				{Task: &atc.TaskPlan{Name: "flaky"}},
			}
			plan := atc.Plan{
				OnFailure: &atc.OnFailurePlan{
					Step: atc.Plan{Do: &atc.DoPlan{
						get,
						{InParallel: &atc.InParallelPlan{Steps: []atc.Plan{task, put}}},
						{Timeout: &atc.TimeoutPlan{Step: atc.Plan{Retry: &attempts}}},
						child,
					}},
					Next: hook,
				},
			}

			Expect(plan.WithoutRepeatOnNodeLoss()).To(Succeed())

			steps := *plan.OnFailure.Step.Do
			Expect(steps[0].Get.NoRepeatOnNodeLoss).To(BeTrue())
			Expect(steps[1].InParallel.Steps[0].Task.NoRepeatOnNodeLoss).To(BeTrue())
			Expect(steps[1].InParallel.Steps[1].Put.NoRepeatOnNodeLoss).To(BeTrue())
			for _, attempt := range *steps[2].Timeout.Step.Retry {
				Expect(attempt.Task.NoRepeatOnNodeLoss).To(BeTrue())
			}
			Expect(steps[3].RunPipeline.NoRepeatOnNodeLoss).To(BeTrue(), "a waited run_pipeline admits no run in place of an interrupted child")
			Expect(plan.OnFailure.Next.Task.NoRepeatOnNodeLoss).To(BeTrue())
		})
	})

	Describe("Plan.WithoutRepeatOnNodeLoss over an across", func() {
		It("marks the steps of the across's template, and leaves its vars to be interpolated", func() {
			template, err := json.Marshal(atc.Plan{
				ID:   "sub",
				Task: &atc.TaskPlan{Name: "unit-((.:version))", Vars: atc.Params{"v": "((.:version))"}},
			})
			Expect(err).NotTo(HaveOccurred())
			plan := atc.Plan{Across: &atc.AcrossPlan{
				Vars:            []atc.AcrossVar{{Var: "version", Values: []any{"1", "2"}}},
				SubStepTemplate: string(template),
			}}

			Expect(plan.WithoutRepeatOnNodeLoss()).To(Succeed())

			var substep atc.Plan
			Expect(json.Unmarshal([]byte(plan.Across.SubStepTemplate), &substep)).To(Succeed())
			Expect(substep.ID).To(Equal(atc.PlanID("sub")))
			Expect(substep.Task.NoRepeatOnNodeLoss).To(BeTrue())
			Expect(substep.Task.Name).To(Equal("unit-((.:version))"))
			Expect(substep.Task.Vars).To(Equal(atc.Params{"v": "((.:version))"}))
		})
	})

	Describe("MaxInFlight", func() {
		It("returns the raw MaxInFlight if set", func() {
			jobConfig := atc.JobConfig{
				RawMaxInFlight: 42,
			}

			Expect(jobConfig.MaxInFlight()).To(Equal(42))
		})

		It("returns 1 if Serial is true or SerialGroups has items in it", func() {
			jobConfig := atc.JobConfig{
				Serial:       true,
				SerialGroups: []string{},
			}

			Expect(jobConfig.MaxInFlight()).To(Equal(1))

			jobConfig.SerialGroups = []string{
				"one",
			}
			Expect(jobConfig.MaxInFlight()).To(Equal(1))

			jobConfig.Serial = false
			Expect(jobConfig.MaxInFlight()).To(Equal(1))
		})

		It("returns 1 if Serial is true or SerialGroups has items in it, even if raw MaxInFlight is set", func() {
			jobConfig := atc.JobConfig{
				Serial:         true,
				SerialGroups:   []string{},
				RawMaxInFlight: 3,
			}

			Expect(jobConfig.MaxInFlight()).To(Equal(1))

			jobConfig.SerialGroups = []string{
				"one",
			}
			Expect(jobConfig.MaxInFlight()).To(Equal(1))

			jobConfig.Serial = false
			Expect(jobConfig.MaxInFlight()).To(Equal(1))
		})

		It("returns 0 if MaxInFlight is not set, Serial is false, and SerialGroups is empty", func() {
			jobConfig := atc.JobConfig{
				Serial:       false,
				SerialGroups: []string{},
			}

			Expect(jobConfig.MaxInFlight()).To(Equal(0))
		})
	})

	Describe("Inputs", func() {
		var (
			jobConfig atc.JobConfig

			inputs []atc.JobInputParams
		)

		BeforeEach(func() {
			jobConfig = atc.JobConfig{}
		})

		JustBeforeEach(func() {
			inputs = jobConfig.Inputs()
		})

		Context("with a build plan", func() {
			Context("with an empty plan", func() {
				BeforeEach(func() {
					jobConfig.PlanSequence = []atc.Step{}
				})

				It("returns an empty set of inputs", func() {
					Expect(inputs).To(BeEmpty())
				})
			})

			Context("with two serial gets", func() {
				BeforeEach(func() {
					jobConfig.PlanSequence = []atc.Step{
						{
							Config: &atc.GetStep{
								Name:    "some-get-plan",
								Passed:  []string{"a", "b"},
								Trigger: true,
							},
						},
						{
							Config: &atc.GetStep{
								Name: "some-other-get-plan",
							},
						},
					}
				})

				It("uses both for inputs", func() {
					Expect(inputs).To(Equal([]atc.JobInputParams{
						{
							JobInput: atc.JobInput{
								Name:     "some-get-plan",
								Resource: "some-get-plan",
								Passed:   []string{"a", "b"},
								Trigger:  true,
							},
						},
						{
							JobInput: atc.JobInput{
								Name:     "some-other-get-plan",
								Resource: "some-other-get-plan",
								Trigger:  false,
							},
						},
					}))

				})
			})

			Context("when a plan has a version on a get", func() {
				BeforeEach(func() {
					jobConfig.PlanSequence = []atc.Step{
						{
							Config: &atc.GetStep{
								Name: "a",
								Version: &atc.VersionConfig{
									Every: true,
								},
							},
						},
					}
				})

				It("returns an input config with the version", func() {
					Expect(inputs).To(Equal(
						[]atc.JobInputParams{
							{
								JobInput: atc.JobInput{
									Name:     "a",
									Resource: "a",
									Version: &atc.VersionConfig{
										Every: true,
									},
								},
							},
						},
					))
				})
			})

			Context("when a job has an ensure hook", func() {
				BeforeEach(func() {
					jobConfig.PlanSequence = []atc.Step{
						{
							Config: &atc.GetStep{
								Name: "a",
							},
						},
					}

					jobConfig.Ensure = &atc.Step{
						Config: &atc.GetStep{
							Name: "b",
						},
					}
				})

				It("returns an input config for all get plans", func() {
					Expect(inputs).To(ConsistOf(
						atc.JobInputParams{
							JobInput: atc.JobInput{
								Name:     "a",
								Resource: "a",
							},
						},
						atc.JobInputParams{
							JobInput: atc.JobInput{
								Name:     "b",
								Resource: "b",
							},
						},
					))
				})
			})

			Context("when a job has a success hook", func() {
				BeforeEach(func() {
					jobConfig.PlanSequence = []atc.Step{
						{
							Config: &atc.GetStep{
								Name: "a",
							},
						},
					}

					jobConfig.OnSuccess = &atc.Step{
						Config: &atc.GetStep{
							Name: "b",
						},
					}
				})

				It("returns an input config for all get plans", func() {
					Expect(inputs).To(ConsistOf(
						atc.JobInputParams{
							JobInput: atc.JobInput{
								Name:     "a",
								Resource: "a",
							},
						},
						atc.JobInputParams{
							JobInput: atc.JobInput{
								Name:     "b",
								Resource: "b",
							},
						},
					))

				})
			})

			Context("when a job has a failure hook", func() {
				BeforeEach(func() {
					jobConfig.PlanSequence = []atc.Step{
						{
							Config: &atc.GetStep{
								Name: "a",
							},
						},
					}

					jobConfig.OnFailure = &atc.Step{
						Config: &atc.GetStep{
							Name: "b",
						},
					}
				})

				It("returns an input config for all get plans", func() {
					Expect(inputs).To(ConsistOf(
						atc.JobInputParams{
							JobInput: atc.JobInput{
								Name:     "a",
								Resource: "a",
							},
						},
						atc.JobInputParams{
							JobInput: atc.JobInput{
								Name:     "b",
								Resource: "b",
							},
						},
					))

				})
			})

			Context("when a job has an abort hook", func() {
				BeforeEach(func() {
					jobConfig.PlanSequence = []atc.Step{
						{
							Config: &atc.GetStep{
								Name: "a",
							},
						},
					}

					jobConfig.OnAbort = &atc.Step{
						Config: &atc.GetStep{
							Name: "b",
						},
					}
				})

				It("returns an input config for all get plans", func() {
					Expect(inputs).To(ConsistOf(
						atc.JobInputParams{
							JobInput: atc.JobInput{
								Name:     "a",
								Resource: "a",
							},
						},
						atc.JobInputParams{
							JobInput: atc.JobInput{
								Name:     "b",
								Resource: "b",
							},
						},
					))

				})
			})

			Context("when a job has an error hook", func() {
				BeforeEach(func() {
					jobConfig.PlanSequence = []atc.Step{
						{
							Config: &atc.GetStep{
								Name: "a",
							},
						},
					}

					jobConfig.OnError = &atc.Step{
						Config: &atc.GetStep{
							Name: "b",
						},
					}
				})

				It("returns an input config for all get plans", func() {
					Expect(inputs).To(ConsistOf(
						atc.JobInputParams{
							JobInput: atc.JobInput{
								Name:     "a",
								Resource: "a",
							},
						},
						atc.JobInputParams{
							JobInput: atc.JobInput{
								Name:     "b",
								Resource: "b",
							},
						},
					))

				})
			})

			Context("when a resource is specified", func() {
				BeforeEach(func() {
					jobConfig.PlanSequence = []atc.Step{
						{
							Config: &atc.GetStep{
								Name:     "some-get-plan",
								Resource: "some-get-resource",
							},
						},
					}
				})

				It("uses it as resource in the input config", func() {
					Expect(inputs).To(Equal([]atc.JobInputParams{
						{
							JobInput: atc.JobInput{
								Name:     "some-get-plan",
								Resource: "some-get-resource",
								Trigger:  false,
							},
						},
					}))

				})
			})

			Context("when a simple in_parallel plan is the first step", func() {
				BeforeEach(func() {
					jobConfig.PlanSequence = []atc.Step{
						{
							Config: &atc.InParallelStep{
								Config: atc.InParallelConfig{
									Steps: []atc.Step{
										{
											Config: &atc.GetStep{
												Name: "a",
											},
										},
										{
											Config: &atc.PutStep{
												Name: "y",
											},
										},
										{
											Config: &atc.GetStep{
												Name:     "b",
												Resource: "some-resource", Passed: []string{"x"},
											},
										},
										{
											Config: &atc.GetStep{
												Name: "c", Trigger: true,
											},
										},
									},
								},
							},
						},
					}
				})

				It("returns an input config for all get plans", func() {
					Expect(inputs).To(Equal([]atc.JobInputParams{
						{
							JobInput: atc.JobInput{
								Name:     "a",
								Resource: "a",
								Trigger:  false,
							},
						},
						{
							JobInput: atc.JobInput{
								Name:     "b",
								Resource: "some-resource",
								Passed:   []string{"x"},
								Trigger:  false,
							},
						},
						{
							JobInput: atc.JobInput{
								Name:     "c",
								Resource: "c",
								Trigger:  true,
							},
						},
					}))

				})
			})

			Context("when there are no gets in the plan", func() {
				BeforeEach(func() {
					jobConfig.PlanSequence = []atc.Step{
						{
							Config: &atc.PutStep{
								Name: "some-put-plan",
							},
						},
					}
				})

				It("returns an empty set of inputs", func() {
					Expect(inputs).To(BeEmpty())
				})
			})
		})
	})

	Describe("Outputs", func() {
		var (
			jobConfig atc.JobConfig

			outputs []atc.JobOutput
		)

		BeforeEach(func() {
			jobConfig = atc.JobConfig{}
		})

		JustBeforeEach(func() {
			outputs = jobConfig.Outputs()
		})

		Context("with a build plan", func() {
			Context("with an empty plan", func() {
				BeforeEach(func() {
					jobConfig.PlanSequence = []atc.Step{}
				})

				It("returns an empty set of outputs", func() {
					Expect(outputs).To(BeEmpty())
				})
			})

			Context("when a simple plan is configured", func() {
				BeforeEach(func() {
					jobConfig.PlanSequence = []atc.Step{
						{
							Config: &atc.PutStep{
								Name:     "some-name",
								Resource: "some-resource",
							},
						},
					}
				})

				It("returns an output for all of the put plans present", func() {
					Expect(outputs).To(Equal([]atc.JobOutput{
						{
							Name:     "some-name",
							Resource: "some-resource",
						},
					}))

				})
			})
		})

		Context("when a job has an ensure hook", func() {
			BeforeEach(func() {
				jobConfig.PlanSequence = []atc.Step{
					{
						Config: &atc.PutStep{
							Name: "a",
						},
					},
				}

				jobConfig.Ensure = &atc.Step{
					Config: &atc.PutStep{
						Name: "b",
					},
				}
			})

			It("returns an input config for all get plans", func() {
				Expect(outputs).To(ConsistOf(
					atc.JobOutput{
						Name:     "a",
						Resource: "a",
					},
					atc.JobOutput{
						Name:     "b",
						Resource: "b",
					},
				))
			})
		})

		Context("when a job has a success hook", func() {
			BeforeEach(func() {
				jobConfig.PlanSequence = []atc.Step{
					{
						Config: &atc.PutStep{
							Name: "a",
						},
					},
				}

				jobConfig.OnSuccess = &atc.Step{
					Config: &atc.PutStep{
						Name: "b",
					},
				}
			})

			It("returns an input config for all get plans", func() {
				Expect(outputs).To(ConsistOf(
					atc.JobOutput{
						Name:     "a",
						Resource: "a",
					},
					atc.JobOutput{
						Name:     "b",
						Resource: "b",
					},
				))

			})
		})

		Context("when a job has a failure hook", func() {
			BeforeEach(func() {
				jobConfig.PlanSequence = []atc.Step{
					{
						Config: &atc.PutStep{
							Name: "a",
						},
					},
				}

				jobConfig.OnFailure = &atc.Step{
					Config: &atc.PutStep{
						Name: "b",
					},
				}
			})

			It("returns an input config for all get plans", func() {
				Expect(outputs).To(ConsistOf(
					atc.JobOutput{
						Name:     "a",
						Resource: "a",
					},
					atc.JobOutput{
						Name:     "b",
						Resource: "b",
					},
				))

			})
		})

		Context("when a job has an abort hook", func() {
			BeforeEach(func() {
				jobConfig.PlanSequence = []atc.Step{
					{
						Config: &atc.PutStep{
							Name: "a",
						},
					},
				}

				jobConfig.OnAbort = &atc.Step{
					Config: &atc.PutStep{
						Name: "b",
					},
				}
			})

			It("returns an input config for all get plans", func() {
				Expect(outputs).To(ConsistOf(
					atc.JobOutput{
						Name:     "a",
						Resource: "a",
					},
					atc.JobOutput{
						Name:     "b",
						Resource: "b",
					},
				))

			})
		})

		Context("when a job has an error hook", func() {
			BeforeEach(func() {
				jobConfig.PlanSequence = []atc.Step{
					{
						Config: &atc.PutStep{
							Name: "a",
						},
					},
				}

				jobConfig.OnError = &atc.Step{
					Config: &atc.PutStep{
						Name: "b",
					},
				}
			})

			It("returns an input config for all get plans", func() {
				Expect(outputs).To(ConsistOf(
					atc.JobOutput{
						Name:     "a",
						Resource: "a",
					},
					atc.JobOutput{
						Name:     "b",
						Resource: "b",
					},
				))

			})
		})

		Context("when the plan contains no puts steps", func() {
			BeforeEach(func() {
				jobConfig.PlanSequence = []atc.Step{
					{
						Config: &atc.GetStep{
							Name: "some-put-plan",
						},
					},
				}
			})

			It("returns an empty set of outputs", func() {
				Expect(outputs).To(BeEmpty())
			})
		})
	})
})
