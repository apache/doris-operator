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

package migrateapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/tools/clientcmd"
)

// A plan stores identifiers and preconditions only. Secret values and the
// DorisCluster spec (which can contain a password) stay on the API server.
type plan struct {
	InFlight                          *patchIntent
	Context, Server                   string
	ID                                string
	Namespace, Name                   string
	OperatorNamespace, Operator       string
	OperatorUID, SourceUID, TargetUID types.UID
	SourceVersion                     string
	Children                          []child
}

// Persist intent before submitting a patch. An interrupted run can tell
// whether the API server committed the one outstanding ownership change.
type patchIntent struct {
	UID   types.UID
	ToNew bool
}

type session struct {
	api  dynamic.Interface
	meta metadata.Interface
	plan *plan
	path string
}

func NewCommand() *cobra.Command {
	var path, kubeconfig, kubeContext string
	root := &cobra.Command{Use: "migrate-api", Short: "Hand off a DorisCluster to the Apache API group while the Operator is stopped", SilenceUsage: true}
	flags := root.PersistentFlags()
	flags.StringVar(&path, "plan", "", "Path to the local migration plan (required)")
	flags.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig")
	flags.StringVar(&kubeContext, "context", "", "Kubeconfig context")
	_ = root.MarkPersistentFlagRequired("plan")
	for action, help := range map[string]string{
		"plan":     "Check the stopped Operator and record one cluster's dependent objects",
		"apply":    "Create the Apache CR and transfer ownership using the saved plan",
		"verify":   "Check the recorded identities and current owner references without writing",
		"rollback": "Return ownership to the original CR without deleting either object",
	} {
		p := new(plan)
		cmd := &cobra.Command{Use: action, Short: help, Args: cobra.NoArgs}
		cmd.RunE = func(cmd *cobra.Command, _ []string) error {
			rules := clientcmd.NewDefaultClientConfigLoadingRules()
			rules.ExplicitPath = kubeconfig
			loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: kubeContext})
			raw, err := loader.RawConfig()
			if err != nil {
				return err
			}
			cfg, err := loader.ClientConfig()
			if err != nil {
				return err
			}
			current := kubeContext
			if current == "" {
				current = raw.CurrentContext
			}
			cfg.Timeout = 30 * time.Second
			api, err := dynamic.NewForConfig(cfg)
			if err != nil {
				return err
			}
			meta, err := metadata.NewForConfig(cfg)
			if err != nil {
				return err
			}
			if action == "plan" {
				p.Context, p.Server = current, cfg.Host
			} else {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				if err = json.Unmarshal(data, p); err != nil {
					return err
				}
				if p.Context != current || p.Server != cfg.Host {
					return fmt.Errorf("kube context or API server differs from plan")
				}
			}
			s := session{api, meta, p, path}
			if err := s.run(cmd.Context(), action); err != nil {
				return err
			}
			cmd.Printf("%s %s/%s, source UID %s, %d dependent objects\n", action, p.Namespace, p.Name, p.SourceUID, len(p.Children))
			return nil
		}
		if action == "plan" {
			cmd.Flags().StringVarP(&p.Namespace, "namespace", "n", "", "DorisCluster namespace")
			cmd.Flags().StringVar(&p.Name, "name", "", "DorisCluster name")
			cmd.Flags().StringVar(&p.OperatorNamespace, "operator-namespace", "doris", "Operator Deployment namespace")
			cmd.Flags().StringVar(&p.Operator, "operator", "doris-operator", "Operator Deployment name")
			_ = cmd.MarkFlagRequired("name")
			_ = cmd.MarkFlagRequired("namespace")
		}
		root.AddCommand(cmd)
	}
	return root
}

func (s *session) save(initial bool) error {
	f, err := os.CreateTemp(filepath.Dir(s.path), ".doris-plan-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	err = enc.Encode(s.plan)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if initial {
		return os.Link(f.Name(), s.path)
	}
	return os.Rename(f.Name(), s.path)
}

func (s *session) run(ctx context.Context, action string) error {
	p := s.plan
	if p.Namespace == "" || p.Name == "" || p.Operator == "" || p.OperatorNamespace == "" {
		return fmt.Errorf("missing cluster or Operator identity")
	}
	if action != "verify" {
		if err := s.checkStopped(ctx, action == "plan"); err != nil {
			return err
		}
	}
	return s.handoff(ctx, action)
}
