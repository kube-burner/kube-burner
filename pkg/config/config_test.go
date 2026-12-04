// Copyright 2026 The Kube-burner Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package config_test

import (
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kube-burner/kube-burner/v2/pkg/config"
)

func TestConfig(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Config Suite")
}

// These specs characterize how --set values reach job hooks through
// ParseSetValues -> applySetVars -> deepMerge -> yaml.Unmarshal:
//
//   - ParseSetValues only produces scalars (int, float, bool, string)
//     addressed by dot-notation keys; numeric path segments address list
//     elements.
//   - deepMerge merges numeric indices into existing list elements, extends
//     lists when the index is beyond their length, and materializes maps
//     with numeric keys as lists when the destination field is missing or
//     null.
//   - Consequently hooks can be created, extended, and overridden entirely
//     from --set arguments, without any placeholder in the configuration.

// A nested bash command relying on command substitution and pipes, so a hook
// must run it as ["/bin/bash", "-c", drainCommand].
const drainCommand = `oc adm drain --ignore-daemonsets --delete-empty-dirs $( oc get nodes -l node-role.kubernetes.io/worker --no-headers -o name | head -1 )`

// bashBin is the interpreter used to run nested shell commands in hooks.
const bashBin = "/bin/bash"

const configWithPlaceholderHook = `
jobs:
  - name: hook-job
    jobType: create
    jobIterations: 1
    hooks:
      - cmd: ["/bin/bash", "-c", "echo placeholder"]
        when: beforeJobExecution
    objects:
      - objectTemplate: object.yml
        replicas: 1
`

const configWithoutHooks = `
jobs:
  - name: hook-job
    jobType: create
    jobIterations: 1
    objects:
      - objectTemplate: object.yml
        replicas: 1
`

const configWithNullHooks = `
jobs:
  - name: hook-job
    jobType: create
    jobIterations: 1
    hooks:
    objects:
      - objectTemplate: object.yml
        replicas: 1
`

const configWithEmptyHooks = `
jobs:
  - name: hook-job
    jobType: create
    jobIterations: 1
    hooks: []
    objects:
      - objectTemplate: object.yml
        replicas: 1
`

const configWithShortPlaceholderHook = `
jobs:
  - name: hook-job
    jobType: create
    jobIterations: 1
    hooks:
      - cmd: ["/bin/bash", "-c"]
        when: beforeJobExecution
    objects:
      - objectTemplate: object.yml
        replicas: 1
`

var _ = Describe("Applying --set overrides", func() {
	parseWithSet := func(cfg string, setArgs ...string) (config.Spec, error) {
		setVars, err := config.ParseSetValues(setArgs)
		if err != nil {
			return config.Spec{}, err
		}
		return config.ParseWithUserdata("set-vars-test", time.Hour, strings.NewReader(cfg), nil, false, nil, setVars)
	}

	Describe("injecting a nested bash command into a job hook", func() {
		Context("when the job declares a placeholder hook", func() {
			It("overrides job fields by numeric index", func() {
				spec, err := parseWithSet(configWithPlaceholderHook, "jobs.0.jobIterations=7")
				Expect(err).ToNot(HaveOccurred())
				Expect(spec.Jobs[0].JobIterations).To(Equal(7))
			})

			It("overrides cmd elements by numeric index", func() {
				spec, err := parseWithSet(configWithPlaceholderHook, "jobs.0.hooks.0.cmd.2="+drainCommand)
				Expect(err).ToNot(HaveOccurred())
				Expect(spec.Jobs).To(HaveLen(1))
				Expect(spec.Jobs[0].Hooks).To(HaveLen(1))
				Expect(spec.Jobs[0].Hooks[0].Cmd).To(Equal([]string{bashBin, "-c", drainCommand}))
				Expect(spec.Jobs[0].Hooks[0].When).To(Equal(config.BeforeJobExecution))
			})

			It("overrides scalar hook fields alongside cmd elements", func() {
				spec, err := parseWithSet(configWithPlaceholderHook,
					"jobs.0.hooks.0.cmd.2="+drainCommand,
					"jobs.0.hooks.0.when=afterJobExecution",
					"jobs.0.hooks.0.background=true",
				)
				Expect(err).ToNot(HaveOccurred())
				hook := spec.Jobs[0].Hooks[0]
				Expect(hook.Cmd).To(Equal([]string{bashBin, "-c", drainCommand}))
				Expect(hook.When).To(Equal(config.AfterJobExecution))
				Expect(hook.Background).To(BeTrue())
			})

			It("splits each pair on the first = only", func() {
				spec, err := parseWithSet(configWithPlaceholderHook, "jobs.0.hooks.0.cmd.2=echo foo=bar --flag=baz")
				Expect(err).ToNot(HaveOccurred())
				Expect(spec.Jobs[0].Hooks[0].Cmd[2]).To(Equal("echo foo=bar --flag=baz"))
			})

			It("extends a placeholder cmd that is too short", func() {
				spec, err := parseWithSet(configWithShortPlaceholderHook, "jobs.0.hooks.0.cmd.2="+drainCommand)
				Expect(err).ToNot(HaveOccurred())
				Expect(spec.Jobs[0].Hooks[0].Cmd).To(Equal([]string{bashBin, "-c", drainCommand}))
			})

			It("extends the hooks list with another entry", func() {
				spec, err := parseWithSet(configWithPlaceholderHook,
					"jobs.0.hooks.1.cmd.0=/bin/true",
					"jobs.0.hooks.1.when=afterJobExecution",
				)
				Expect(err).ToNot(HaveOccurred())
				Expect(spec.Jobs[0].Hooks).To(HaveLen(2))
				Expect(spec.Jobs[0].Hooks[0].Cmd).To(Equal([]string{bashBin, "-c", "echo placeholder"}))
				Expect(spec.Jobs[0].Hooks[1].Cmd).To(Equal([]string{"/bin/true"}))
				Expect(spec.Jobs[0].Hooks[1].When).To(Equal(config.AfterJobExecution))
			})
		})

		Context("when the job has no hooks", func() {
			It("creates the hook from numeric indices without a placeholder", func() {
				spec, err := parseWithSet(configWithoutHooks,
					"jobs.0.hooks.0.cmd.0=/bin/bash",
					"jobs.0.hooks.0.cmd.1=-c",
					"jobs.0.hooks.0.cmd.2="+drainCommand,
					"jobs.0.hooks.0.when=beforeJobExecution",
				)
				Expect(err).ToNot(HaveOccurred())
				Expect(spec.Jobs[0].Hooks).To(HaveLen(1))
				Expect(spec.Jobs[0].Hooks[0].Cmd).To(Equal([]string{bashBin, "-c", drainCommand}))
				Expect(spec.Jobs[0].Hooks[0].When).To(Equal(config.BeforeJobExecution))
			})

			It("creates non-contiguous indices in ascending order", func() {
				spec, err := parseWithSet(configWithoutHooks,
					"jobs.0.hooks.0.cmd.0=/bin/bash",
					"jobs.0.hooks.0.cmd.1=-c",
					"jobs.0.hooks.0.cmd.2="+drainCommand,
					"jobs.0.hooks.0.when=beforeJobExecution",
					"jobs.0.hooks.2.cmd.0=/bin/true",
					"jobs.0.hooks.2.when=afterJobExecution",
				)
				Expect(err).ToNot(HaveOccurred())
				Expect(spec.Jobs[0].Hooks).To(HaveLen(2))
				Expect(spec.Jobs[0].Hooks[0].Cmd).To(Equal([]string{bashBin, "-c", drainCommand}))
				Expect(spec.Jobs[0].Hooks[1].Cmd).To(Equal([]string{"/bin/true"}))
			})
		})

		Context("when hooks is declared but null", func() {
			It("creates the hook list over the null field", func() {
				spec, err := parseWithSet(configWithNullHooks,
					"jobs.0.hooks.0.cmd.0=/bin/bash",
					"jobs.0.hooks.0.cmd.1=-c",
					"jobs.0.hooks.0.cmd.2="+drainCommand,
					"jobs.0.hooks.0.when=beforeJobExecution",
				)
				Expect(err).ToNot(HaveOccurred())
				Expect(spec.Jobs[0].Hooks[0].Cmd).To(Equal([]string{bashBin, "-c", drainCommand}))
			})
		})

		Context("when hooks is declared as an empty list", func() {
			It("appends the hook to the empty list", func() {
				spec, err := parseWithSet(configWithEmptyHooks,
					"jobs.0.hooks.0.cmd.0=/bin/bash",
					"jobs.0.hooks.0.cmd.1=-c",
					"jobs.0.hooks.0.cmd.2="+drainCommand,
					"jobs.0.hooks.0.when=beforeJobExecution",
				)
				Expect(err).ToNot(HaveOccurred())
				Expect(spec.Jobs[0].Hooks).To(HaveLen(1))
				Expect(spec.Jobs[0].Hooks[0].Cmd).To(Equal([]string{bashBin, "-c", drainCommand}))
			})
		})

		Context("when indices skip list elements", func() {
			It("appends out-of-range indices in ascending order", func() {
				spec, err := parseWithSet(configWithPlaceholderHook, "jobs.0.hooks.0.cmd.5=tail")
				Expect(err).ToNot(HaveOccurred())
				Expect(spec.Jobs[0].Hooks[0].Cmd).To(Equal([]string{bashBin, "-c", "echo placeholder", "tail"}))
			})
		})

		Context("when cmd is supplied as a single scalar", func() {
			It("fails to unmarshal the string into the cmd list", func() {
				_, err := parseWithSet(configWithPlaceholderHook, "jobs.0.hooks.0.cmd=/bin/bash -c "+drainCommand)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("cannot unmarshal !!str"))
			})
		})

		Context("when the cmd element looks like a number or bool", func() {
			It("type-converts the value but decodes it back as its literal string", func() {
				spec, err := parseWithSet(configWithPlaceholderHook,
					"jobs.0.hooks.0.cmd.2=42",
					"jobs.0.hooks.0.background=true",
				)
				Expect(err).ToNot(HaveOccurred())
				Expect(spec.Jobs[0].Hooks[0].Cmd[2]).To(Equal("42"))
				Expect(spec.Jobs[0].Hooks[0].Background).To(BeTrue())
			})
		})

		Context("when a numeric key addresses a map-typed field", func() {
			// Deliberate trade-off: numeric keys are unambiguous list indices
			// for missing fields, so map-typed fields must be set with
			// non-numeric keys (e.g. namespaceLabels.foo=bar)
			It("materializes a list and fails to decode into the map", func() {
				_, err := parseWithSet(configWithoutHooks, "jobs.0.namespaceLabels.0=foo")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("cannot unmarshal !!seq"))
			})
		})
	})

	Describe("ParseSetValues", func() {
		It("rejects pairs without =", func() {
			_, err := config.ParseSetValues([]string{"jobs.0.name"})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid --set value"))
		})
	})
})
