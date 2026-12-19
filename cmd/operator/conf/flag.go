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
	"fmt"
	"time"

	v12 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/leaderelection"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

const DefaultLeaderElectionID = "e1370669.selectdb.com"

// Default leader lease timing. The operator releases the lease when it stops, see main.go.
//   - RenewDeadline is longer than the about 45s client-go needs to drop a dead HTTP/2
//     connection (30s read idle plus a 15s ping timeout), so a leader stuck on such a
//     connection renews over a new one instead of exiting.
//   - LeaseDuration is longer than RetryPeriod + RenewDeadline + RenewDeadline/2. After a
//     failed renewal, client-go still tries to release the lease before the controllers
//     stop, and that request can wait RenewDeadline/2. The old leader has exited before
//     another Pod can take the lease.
//   - RetryPeriod lets the next Pod take a released lease within seconds.
const (
	DefaultLeaseDuration = 90 * time.Second
	DefaultRenewDeadline = 50 * time.Second
	DefaultRetryPeriod   = 5 * time.Second
)

// definate the start options.
type Flag struct {
	MetricsAddr          string
	ProbeAddr            string
	Namespace            string
	EnableLeaderElection bool
	LeaderElectionID     string
	LeaseDuration        time.Duration
	RenewDeadline        time.Duration
	RetryPeriod          time.Duration
	PrintVar             bool
	EnableWebhook        bool
	Opts                 zap.Options
}

func ParseFlags() *Flag {
	f := newFlag(flag.CommandLine)
	flag.Parse()
	return f
}

func newFlag(flagSet *flag.FlagSet) *Flag {
	f := Flag{}
	flagSet.StringVar(&f.MetricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flagSet.StringVar(&f.ProbeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flagSet.StringVar(&f.Namespace, "namespace", v12.NamespaceAll, "The namespace to watch for changes.")
	flagSet.BoolVar(&f.EnableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flagSet.StringVar(&f.LeaderElectionID, "leader-election-id", DefaultLeaderElectionID,
		"The name of the leader election lease. Operators with non-overlapping watch namespaces may use different values.")
	flagSet.DurationVar(&f.LeaseDuration, "leader-election-lease-duration", DefaultLeaseDuration,
		"How long another operator Pod waits after the last renewal before it takes the leader lease.")
	flagSet.DurationVar(&f.RenewDeadline, "leader-election-renew-deadline", DefaultRenewDeadline,
		"How long the leader keeps retrying to renew the lease before it gives up and exits.")
	flagSet.DurationVar(&f.RetryPeriod, "leader-election-retry-period", DefaultRetryPeriod,
		"How often the leader renews the lease and other operator Pods try to take it.")
	flagSet.BoolVar(&f.PrintVar, "version", false, "Prints current version.")

	// check switch unnamedwatches on or off, if 'true' passed from console or config in env, will start unnamedwatches operator.
	flagSet.BoolVar(&f.EnableWebhook, "enable-unnamedwatches", true, "start the unnamedwatches.")
	f.Opts = zap.Options{
		Development: true,
	}
	f.Opts.BindFlags(flagSet)
	return &f
}

// ValidateLeaderElection rejects lease timing that client-go's leader elector refuses,
// so the operator fails at startup with the flag names instead of when the manager starts.
func (f *Flag) ValidateLeaderElection() error {
	if !f.EnableLeaderElection {
		return nil
	}
	if f.LeaseDuration <= 0 || f.RenewDeadline <= 0 || f.RetryPeriod <= 0 {
		return fmt.Errorf("--leader-election-lease-duration (%s), --leader-election-renew-deadline (%s) and --leader-election-retry-period (%s) must be positive",
			f.LeaseDuration, f.RenewDeadline, f.RetryPeriod)
	}
	if f.LeaseDuration <= f.RenewDeadline {
		return fmt.Errorf("--leader-election-lease-duration (%s) must be greater than --leader-election-renew-deadline (%s)",
			f.LeaseDuration, f.RenewDeadline)
	}
	if minimum := time.Duration(leaderelection.JitterFactor * float64(f.RetryPeriod)); f.RenewDeadline <= minimum {
		return fmt.Errorf("--leader-election-renew-deadline (%s) must be greater than %v times --leader-election-retry-period (%s)",
			f.RenewDeadline, leaderelection.JitterFactor, f.RetryPeriod)
	}
	return nil
}
