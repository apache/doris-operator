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

/*
Copyright 2023.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"fmt"
	scaling "github.com/apache/doris-operator/api/autoscaling/v1alpha1"
	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/cmd/operator/conf"
	"github.com/apache/doris-operator/pkg/common/utils/certificate"
	"github.com/apache/doris-operator/pkg/controller"
	"github.com/apache/doris-operator/pkg/controller/unnamedwatches"
	"io"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/metadata"
	"k8s.io/utils/pointer"
	"os"
	"path/filepath"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	controllerconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	//+kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

var (
	VERSION    string
	GOVERSION  string
	COMMIT     string
	BUILD_DATE string
)

// Print version information to a given out writer.
func Print(out io.Writer) {
	fmt.Fprint(out, "version="+VERSION+"\ncommit="+COMMIT+"\nbuild_date="+BUILD_DATE+"\n")
}

// Register both schemas even when the disaggregated controller is disabled.
func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(dorisv1.AddToScheme(scheme))
	utilruntime.Must(dv1.AddToScheme(scheme))
	utilruntime.Must(scaling.AddToScheme(scheme))
	//deprecated:
	//utilruntime.Must(dmsv1.AddToScheme(scheme))
	//add foundationdb scheme
	//utilruntime.Must(v1beta2.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
}

func main() {
	//parse then parameters from console.
	f := conf.ParseFlags()
	//parse env
	envs := conf.ParseEnvs()
	//print version infos.
	printVersionInfos(f.PrintVar)

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&f.Opts)))
	if err := f.ValidateLeaderElection(); err != nil {
		setupLog.Error(err, "invalid leader election flags")
		os.Exit(1)
	}
	if f.EnableLeaderElection {
		setupLog.Info("leader election enabled", "id", f.LeaderElectionID, "leaseDuration", f.LeaseDuration.String(),
			"renewDeadline", f.RenewDeadline.String(), "retryPeriod", f.RetryPeriod.String())
	}
	webhookServer := webhook.NewServer(webhook.Options{
		Port:    9443,
		CertDir: envs.WebhookCertDir,
	})
	defaultNamespaces := map[string]cache.Config{}
	if f.Namespace != "" {
		defaultNamespaces[f.Namespace] = cache.Config{}
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: f.MetricsAddr,
		},
		HealthProbeBindAddress: f.ProbeAddr,
		Cache: cache.Options{
			DefaultNamespaces: defaultNamespaces,
		},
		WebhookServer:    webhookServer,
		LeaderElection:   f.EnableLeaderElection,
		LeaderElectionID: f.LeaderElectionID,
		LeaseDuration:    &f.LeaseDuration,
		RenewDeadline:    &f.RenewDeadline,
		RetryPeriod:      &f.RetryPeriod,
		// Release the lease when the operator stops, so the next Pod of a rollout takes it
		// within RetryPeriod instead of waiting for LeaseDuration. controller-runtime releases
		// it only after the controllers have stopped, and main exits as soon as mgr.Start
		// returns. The default lease timing also covers the release that client-go attempts
		// after a failed renewal, see conf.DefaultLeaseDuration.
		LeaderElectionReleaseOnCancel: true,
		//if one reconcile failed, others will not be affected.
		Controller: controllerconfig.Controller{
			RecoverPanic: pointer.Bool(true),
		},
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	server, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to create Kubernetes discovery client")
		os.Exit(1)
	}
	if err := checkKubernetesVersion(server); err != nil {
		setupLog.Error(err, "cannot start Doris Operator")
		os.Exit(1)
	}

	ctx := ctrl.SetupSignalHandler()
	api, err := metadata.NewForConfigAndClient(mgr.GetConfig(), mgr.GetHTTPClient())
	if err != nil {
		setupLog.Error(err, "unable to create Kubernetes metadata client")
		os.Exit(1)
	}
	clusters := clusterControllers(envs.StartDisaggregatedOperator)
	for _, c := range clusters {
		if err := waitForClusterAPI(ctx, api, c.resource, f.Namespace, 15*time.Second); err != nil {
			setupLog.Error(err, "cannot start Doris Operator")
			os.Exit(1)
		}
	}

	options := conf.NewControllerOptions(envs)
	for _, c := range clusters {
		c.Init(mgr, options)
	}
	(&controller.PVCFinalizerReconciler{}).Init(mgr, options)
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	// Older custom manifests opt into self-managed certificates. A mounted
	// TLS pair is loaded and reloaded by controller-runtime without watching
	// or writing either admission configuration through the Kubernetes API.
	if options.EnableWebHook && envs.WebhookCertDir == "" {
		(&unnamedwatches.WResource{}).Init(mgr, options)
		//wait for the secret have
		interval := time.Second * 1
		timeout := time.Second * 30
		err = wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(ctx context.Context) (bool, error) {
			srv := webhookServer.(*webhook.DefaultServer)
			//when default server start in mgr.start, the option will add default values. so, certDir if not set, default values will be "<temp-dir>/k8s-webhook-server/serving-certs."
			certDir := srv.Options.CertDir
			keyPath := filepath.Join(certDir, certificate.TLsCertName)
			_, err := os.Stat(keyPath)
			if os.IsNotExist(err) {
				setupLog.Info("webhook certificate have not present waiting kubelet update", "file", keyPath)
				return false, nil
			} else if err != nil {
				setupLog.Info("check webhook certificate ", "path", keyPath, "err=", err.Error())
				return false, err
			}

			setupLog.Info("webhook certificate file exit.")
			return true, nil
		})

		if err != nil {
			setupLog.Error(err, "check webhook certificate failed")
			os.Exit(1)
		}
	}

	if options.EnableWebHook {
		if err := mgr.AddReadyzCheck("webhook", webhookServer.StartedChecker()); err != nil {
			setupLog.Error(err, "unable to register webhook readiness check")
			os.Exit(1)
		}
	}

	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// print version information of now operator.
func printVersionInfos(print bool) {
	if print {
		Print(os.Stdout)
		os.Exit(0)
	}
}
