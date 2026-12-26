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

package conf

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func parseTestFlags(t *testing.T, args ...string) *Flag {
	t.Helper()
	flagSet := flag.NewFlagSet(t.Name(), flag.ContinueOnError)
	parsed := newFlag(flagSet)
	if err := flagSet.Parse(args); err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestLeaderElectionIDFlag(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "default",
			want: DefaultLeaderElectionID,
		},
		{
			name: "custom",
			args: []string{"--leader-election-id=doris-operator-team-a"},
			want: "doris-operator-team-a",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flagSet := flag.NewFlagSet(tt.name, flag.ContinueOnError)
			parsed := newFlag(flagSet)
			if err := flagSet.Parse(tt.args); err != nil {
				t.Fatal(err)
			}
			if parsed.LeaderElectionID != tt.want {
				t.Fatalf("LeaderElectionID = %q, want %q", parsed.LeaderElectionID, tt.want)
			}
		})
	}
}

// To go back to 26.0.1, an administrator changes only the image of the
// Operator. The install manifests must not pass a flag that it does not know.
func TestInstallManifestFlags(t *testing.T) {
	argument := regexp.MustCompile(`(?m)^ +- "?--?([a-z-]+)`)
	for _, manifest := range []string{"operator.yaml", "operator-sign-ns.yaml", "disaggregated-operator.yaml"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "operator", manifest))
		if err != nil {
			t.Fatal(err)
		}
		flags := argument.FindAllStringSubmatch(string(data), -1)
		if len(flags) == 0 {
			t.Errorf("found no flags in %s", manifest)
		}
		for _, flag := range flags {
			if !slices.Contains([]string{"metrics-bind-address", "health-probe-bind-address", "namespace", "leader-elect", "version", "enable-unnamedwatches"}, flag[1]) {
				t.Errorf("%s passes --%s", manifest, flag[1])
			}
		}
	}
}

func TestLeaderElectionTimingFlags(t *testing.T) {
	parsed := parseTestFlags(t)
	if parsed.LeaseDuration != DefaultLeaseDuration || parsed.RenewDeadline != DefaultRenewDeadline || parsed.RetryPeriod != DefaultRetryPeriod {
		t.Fatalf("default timing = %s/%s/%s, want %s/%s/%s", parsed.LeaseDuration, parsed.RenewDeadline, parsed.RetryPeriod,
			DefaultLeaseDuration, DefaultRenewDeadline, DefaultRetryPeriod)
	}

	parsed = parseTestFlags(t, "--leader-election-lease-duration=3m", "--leader-election-renew-deadline=100s",
		"--leader-election-retry-period=10s")
	if parsed.LeaseDuration != 3*time.Minute || parsed.RenewDeadline != 100*time.Second || parsed.RetryPeriod != 10*time.Second {
		t.Fatalf("custom timing = %s/%s/%s, want 3m0s/1m40s/10s", parsed.LeaseDuration, parsed.RenewDeadline, parsed.RetryPeriod)
	}
}

// The defaults keep the relations explained on DefaultLeaseDuration.
func TestDefaultLeaderElectionTiming(t *testing.T) {
	// client-go closes a dead HTTP/2 connection after 30s without a frame plus a 15s ping timeout.
	const deadConnectionDetection = 45 * time.Second
	if DefaultRenewDeadline <= deadConnectionDetection {
		t.Errorf("DefaultRenewDeadline %s must outlast the %s client-go needs to drop a dead connection",
			DefaultRenewDeadline, deadConnectionDetection)
	}
	// A leader that fails to renew exits at most RetryPeriod + RenewDeadline after its last renewal,
	// plus the RenewDeadline/2 timeout of the release request.
	if exit := DefaultRetryPeriod + DefaultRenewDeadline + DefaultRenewDeadline/2; DefaultLeaseDuration <= exit {
		t.Errorf("DefaultLeaseDuration %s must be longer than %s, when a leader that lost the lease has exited",
			DefaultLeaseDuration, exit)
	}
	if err := parseTestFlags(t, "--leader-elect").ValidateLeaderElection(); err != nil {
		t.Errorf("defaults are invalid: %v", err)
	}
}

func TestValidateLeaderElection(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "client-go defaults", args: []string{"--leader-elect", "--leader-election-lease-duration=15s",
			"--leader-election-renew-deadline=10s", "--leader-election-retry-period=2s"}},
		{name: "disabled", args: []string{"--leader-election-retry-period=0"}},
		{name: "not positive", args: []string{"--leader-elect", "--leader-election-retry-period=0"},
			wantErr: "must be positive"},
		{name: "lease not longer than renew", args: []string{"--leader-elect", "--leader-election-lease-duration=50s"},
			wantErr: "--leader-election-lease-duration (50s) must be greater than --leader-election-renew-deadline (50s)"},
		{name: "renew too close to retry", args: []string{"--leader-elect", "--leader-election-retry-period=45s"},
			wantErr: "--leader-election-renew-deadline (50s) must be greater than 1.2 times --leader-election-retry-period (45s)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := parseTestFlags(t, tt.args...).ValidateLeaderElection()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateLeaderElection() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("ValidateLeaderElection() = %v, want an error containing %q", err, tt.wantErr)
			}
		})
	}
}
