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

var _ = Describe("Global timeout", Ordered, func() {
	parse := func(cfg string, timeout time.Duration) config.Spec {
		spec, err := config.Parse("uuid", timeout, strings.NewReader(cfg))
		Expect(err).ToNot(HaveOccurred())

		return spec
	}

	It("should default to 4h when neither the config nor the caller set it", func() {
		Expect(parse("jobs: []\n", 0).GlobalConfig.Timeout).To(Equal(4 * time.Hour))
	})

	It("should keep the timeout from the config file when the caller doesn't override it", func() {
		Expect(parse("global:\n  timeout: 10m\njobs: []\n", 0).GlobalConfig.Timeout).To(Equal(10 * time.Minute))
	})

	It("should let the caller override the timeout from the config file", func() {
		Expect(parse("global:\n  timeout: 10m\njobs: []\n", 2*time.Hour).GlobalConfig.Timeout).To(Equal(2 * time.Hour))
	})
})
