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

// Package framework holds the helpers of the release tests. They run kubectl,
// Helm and SQL, wait with a limit, keep a load running and compare the cluster
// before and after a step.
package framework

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// ProviderKind runs the tests on a local kind cluster.
	ProviderKind = "kind"
	// ProviderAWS runs the tests on Amazon EKS.
	ProviderAWS = "aws"
)

// Config names the versions under test and the cluster they run on. The fields
// come from environment variables, see config/release.env.example.
type Config struct {
	Provider                string
	Repository              string
	OperatorVersion         string
	Commit                  string
	PreviousOperatorVersion string
	PreviousChartVersion    string
	DorisVersion            string
	PreviousDorisVersion    string
	ChartDorisVersion       string
	ChartsDir               string
	SourceDir               string
	EvidenceDir             string
	NodePool                string
	ClientPool              string
	PreparedPool            string
	ReadOnlyPool            string
	ElasticPool             string
	ArmPool                 string
	// SharedStorageClass provides volumes that several nodes can mount at the same time. Empty skips the tests that need one.
	SharedStorageClass string
	// Existing names the namespaces of clusters that the upgrade and the failure tests use instead of their own.
	Existing []string
	// Run keeps the client of this run apart from others at the same time.
	Run string
	// Separate also adds Run to the namespaces of the clusters, so that parts of one group can run at the same time.
	Separate bool
	Bucket   string
	Region   string
	FDBImage string
	OldFDB   string
	// CloudCluster, NodeGroup and NextKubernetes name the EKS cluster, the node group of its databases, and the
	// Kubernetes version that the failure tests upgrade both to.
	CloudCluster   string
	NodeGroup      string
	NextKubernetes string
	// SpotRole is the ARN of the role with which AWS Fault Injection Service takes back Spot machines. Empty skips the
	// tests that need it.
	SpotRole   string
	Dorisctl   string
	KeepFailed bool
}

var runName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// LoadConfig reads the environment and reports everything that is missing.
func LoadConfig() (Config, error) {
	c := Config{
		Provider:                env("PROVIDER", ProviderKind),
		Repository:              env("DORIS_REPOSITORY", "apache/doris"),
		OperatorVersion:         env("OPERATOR_VERSION", ""),
		Commit:                  env("OPERATOR_COMMIT", ""),
		PreviousOperatorVersion: env("PREVIOUS_OPERATOR_VERSION", ""),
		PreviousChartVersion:    env("PREVIOUS_CHART_VERSION", ""),
		DorisVersion:            env("DORIS_VERSION", ""),
		PreviousDorisVersion:    env("PREVIOUS_DORIS_VERSION", ""),
		ChartDorisVersion:       env("CHART_DORIS_VERSION", ""),
		ChartsDir:               env("CHARTS_DIR", ""),
		SourceDir:               env("SOURCE_DIR", "../../.."),
		EvidenceDir:             env("EVIDENCE_DIR", "../evidence"),
		NodePool:                env("NODE_POOL", ""),
		ClientPool:              env("CLIENT_POOL", ""),
		PreparedPool:            env("PREPARED_POOL", "prepared"),
		ReadOnlyPool:            env("READ_ONLY_POOL", env("PREPARED_POOL", "prepared")),
		ElasticPool:             env("ELASTIC_POOL", env("NODE_POOL", "")),
		ArmPool:                 env("ARM_POOL", "arm64"),
		SharedStorageClass:      env("SHARED_STORAGE_CLASS", ""),
		Existing:                strings.Fields(env("EXISTING_NAMESPACES", "")),
		Run:                     strings.ToLower(env("RUN", "")),
		Separate:                env("SEPARATE_NAMESPACES", "false") == "true",
		Bucket:                  env("S3_BUCKET", ""),
		Region:                  env("AWS_REGION", ""),
		FDBImage:                env("FDB_IMAGE", "foundationdb/foundationdb:7.3.69"),
		OldFDB:                  env("OLD_FDB_IMAGE", "foundationdb/foundationdb:7.1.38"),
		CloudCluster:            env("CLUSTER_NAME", ""),
		NodeGroup:               env("NODE_GROUP", "doris"),
		NextKubernetes:          env("NEXT_KUBERNETES_VERSION", ""),
		SpotRole:                env("SPOT_INTERRUPTION_ROLE", ""),
		Dorisctl:                env("DORISCTL", "dorisctl"),
		KeepFailed:              env("KEEP_FAILED", "false") == "true",
	}
	var missing []string
	for name, value := range map[string]string{
		"OPERATOR_VERSION": c.OperatorVersion,
		"DORIS_VERSION":    c.DorisVersion,
		"CHARTS_DIR":       c.ChartsDir,
	} {
		if value == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return c, fmt.Errorf("set %s, see config/release.env.example", strings.Join(missing, ", "))
	}
	if c.Provider != ProviderKind && c.Provider != ProviderAWS {
		return c, fmt.Errorf("PROVIDER is %q, want %s or %s", c.Provider, ProviderKind, ProviderAWS)
	}
	if c.Run != "" && !runName.MatchString(c.Run) {
		return c, fmt.Errorf("RUN is %q, want letters, digits and hyphens: it becomes a part of the names of namespaces", c.Run)
	}
	return c, nil
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// OperatorTag returns the image tag of an Operator version.
func OperatorTag(version string) string {
	return "operator-" + version
}

// Image returns the Doris image of a component: fe, be or ms.
func (c Config) Image(component, version string) string {
	return c.Repository + ":" + component + "-" + version
}

// Chart returns the path of a chart package.
func (c Config) Chart(name, version string) string {
	return filepath.Join(c.ChartsDir, name+"-"+version+".tgz")
}

// selector returns a nodeSelector for a pool as YAML.
func selector(pool string) string {
	if pool == "" {
		return "{}"
	}
	return fmt.Sprintf("{doris-rt/pool: %q}", pool)
}
