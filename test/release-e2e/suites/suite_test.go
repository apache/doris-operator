//go:build release_e2e

// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//   http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

// Package suites holds the release tests. The name of each test starts with the
// number of its scenario, so that -ginkgo.focus can run it alone.
package suites

import (
	"regexp"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/apache/doris-operator/test/release-e2e/framework"
)

var f *framework.Framework

func TestRelease(t *testing.T) {
	RegisterFailHandler(Fail)
	suite, reporter := GinkgoConfiguration()
	suite.Timeout = 3 * time.Hour
	RunSpecs(t, "Doris Operator release tests", suite, reporter)
}

var _ = BeforeSuite(func(ctx SpecContext) {
	config, err := framework.LoadConfig()
	Expect(err).NotTo(HaveOccurred())
	f, err = framework.New(config)
	Expect(err).NotTo(HaveOccurred())
	f.StartClient(ctx)
	DeferCleanup(f.StopClient)
}, NodeTimeout(6*time.Minute))

var unsafe = regexp.MustCompile(`[^A-Za-z0-9]+`)

var _ = JustAfterEach(func(ctx SpecContext) {
	if report := CurrentSpecReport(); report.Failed() {
		f.CollectEvidence(ctx, report.StartTime.Format("20060102-150405-")+unsafe.ReplaceAllString(report.LeafNodeText, "-"))
	}
}, NodeTimeout(2*time.Minute))

// requireCloud skips a test on kind.
func requireCloud(reason string) {
	GinkgoHelper()
	if f.Provider == framework.ProviderKind {
		Skip("needs a cloud: " + reason)
	}
}
