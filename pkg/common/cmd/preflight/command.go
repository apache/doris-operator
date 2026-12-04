// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package preflight

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	passed  = "PASS"
	blocked = "BLOCKED"
	pending = "PENDING"
	advice  = "ADVICE"
)

type finding struct {
	Status  string `json:"status"`
	Check   string `json:"check"`
	Message string `json:"message"`
}

type report []finding

func (r *report) add(status, check, format string, args ...any) {
	*r = append(*r, finding{status, check, fmt.Sprintf(format, args...)})
}

type options struct {
	filename, namespace, kubeconfig, context, operatorNamespace, output, storageEndpoint string
	probe, interactive, requireVerified                                                  bool
	timeout                                                                              time.Duration
}

func NewCommand() *cobra.Command {
	var opts options
	cmd := &cobra.Command{
		Use:          "preflight -f <cluster.yaml>",
		Short:        "Check a Doris Kubernetes deployment before applying it",
		Args:         cobra.NoArgs,
		RunE:         func(cmd *cobra.Command, _ []string) error { return opts.run(cmd) },
		SilenceUsage: true,
	}
	flags := cmd.Flags()
	flags.StringVarP(&opts.filename, "filename", "f", "", "Doris cluster YAML or rendered Helm manifests")
	flags.StringVarP(&opts.namespace, "namespace", "n", "", "Target namespace (defaults to the manifest or kubeconfig namespace)")
	flags.StringVar(&opts.kubeconfig, "kubeconfig", "", "Path to the Kubernetes configuration")
	flags.StringVar(&opts.context, "context", "", "Kubeconfig context to use")
	flags.StringVar(&opts.operatorNamespace, "operator-namespace", "", "Operator namespace (defaults to the target namespace)")
	flags.BoolVar(&opts.probe, "probe", false, "Run temporary Pod and PVC probes in the target namespace")
	flags.BoolVarP(&opts.interactive, "interactive", "i", false, "Ask whether privileged init and node administration are available")
	flags.BoolVar(&opts.requireVerified, "require-verified", false, "Return an error if any check remains pending")
	flags.StringVarP(&opts.output, "output", "o", "text", "Output format: text or json")
	flags.DurationVar(&opts.timeout, "timeout", 2*time.Minute, "Maximum time for each live probe")
	flags.StringVar(&opts.storageEndpoint, "storage-endpoint", "", "Disaggregated object storage URL or host:port for the optional reachability probe")
	_ = cmd.MarkFlagRequired("filename")
	return cmd
}

func (opts options) run(cmd *cobra.Command) error {
	if opts.output != "text" && opts.output != "json" {
		return fmt.Errorf("unsupported output format %q", opts.output)
	}
	if opts.timeout <= 0 {
		return fmt.Errorf("timeout must be positive")
	}
	manifest, err := readManifest(opts.filename)
	if err != nil {
		return err
	}
	loader := clientcmd.NewDefaultClientConfigLoadingRules()
	loader.ExplicitPath = opts.kubeconfig
	config := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loader,
		&clientcmd.ConfigOverrides{CurrentContext: opts.context})
	namespace := manifest.object.GetNamespace()
	if opts.namespace != "" {
		if namespace != "" && namespace != opts.namespace {
			return fmt.Errorf("manifest namespace %q differs from --namespace %q", namespace, opts.namespace)
		}
		namespace = opts.namespace
	}
	if namespace == "" {
		namespace, _, err = config.Namespace()
		if err != nil {
			return err
		}
	}
	manifest.object.SetNamespace(namespace)
	preferAutomatic, nodeContact := true, "the node or container runtime administrator"
	if opts.interactive {
		reader := bufio.NewReader(cmd.InOrStdin())
		fmt.Fprintf(cmd.ErrOrStderr(), "Target %s %s/%s\n", manifest.object.GetKind(), namespace, manifest.object.GetName())
		preferAutomatic, err = ask(reader, cmd.ErrOrStderr(), "Allow a privileged init container to change node settings?")
		if err != nil {
			return err
		}
		canPrepare, err := ask(reader, cmd.ErrOrStderr(), "Can you arrange changes to the BE nodes or container runtime?")
		if err != nil {
			return err
		}
		if canPrepare {
			nodeContact = "your node or runtime administrator"
		} else {
			nodeContact = "the platform team"
		}
	}
	restConfig, err := config.ClientConfig()
	if err != nil {
		return err
	}
	restConfig.Timeout = 15 * time.Second
	api, err := client.New(restConfig, client.Options{})
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	var results report
	current, err := dryRunCluster(ctx, api, manifest.object)
	if err != nil {
		results.add(blocked, "cluster manifest", "%v", err)
	} else {
		results.add(passed, "cluster manifest", "%s %s/%s accepted by the API server", manifest.object.GetKind(), namespace, manifest.object.GetName())
	}
	configMaps := manifest.configMaps(namespace)
	components, fdb, err := buildComponents(ctx, api, manifest.object, configMaps)
	if err != nil {
		results.add(blocked, "cluster configuration", "%v", err)
		return results.write(cmd.OutOrStdout(), opts.output, opts.requireVerified)
	}
	operatorNamespace := opts.operatorNamespace
	if operatorNamespace == "" {
		operatorNamespace = namespace
	}
	oldOperator := checkOperator(ctx, api, operatorNamespace, &results)
	if current {
		results.add(pending, "existing volumes", "verify existing PVC contents as the target UID/GID before upgrading; this command probes disposable volumes only")
	}
	probes := probeRunner{api: api, kube: kube, timeout: opts.timeout}
	for _, component := range components {
		if ctx.Err() != nil {
			break
		}
		results.checkComponent(ctx, probes, component, opts.probe, preferAutomatic, oldOperator, nodeContact)
	}
	if fdb != nil && ctx.Err() == nil {
		results.checkDependencies(ctx, probes, components[0], fdb, configMaps, opts.storageEndpoint, opts.probe)
	}
	if err := ctx.Err(); err != nil {
		results.add(blocked, "preflight", "%v", err)
	}
	return results.write(cmd.OutOrStdout(), opts.output, opts.requireVerified)
}

func ask(in *bufio.Reader, out io.Writer, question string) (bool, error) {
	fmt.Fprintf(out, "%s [y/N] ", question)
	value, err := in.ReadString('\n')
	if err != nil && (err != io.EOF || value == "") {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "y", "yes":
		return true, nil
	case "", "n", "no":
		return false, nil
	default:
		return false, fmt.Errorf("expected yes or no")
	}
}

func dryRunCluster(ctx context.Context, api client.Client, object *unstructured.Unstructured) (bool, error) {
	old := &unstructured.Unstructured{}
	old.SetGroupVersionKind(object.GroupVersionKind())
	switch err := api.Get(ctx, client.ObjectKeyFromObject(object), old); {
	case apierrors.IsNotFound(err):
		return false, api.Create(ctx, object.DeepCopy(), client.DryRunAll)
	case err != nil:
		return false, err
	default:
		next := object.DeepCopy()
		next.SetResourceVersion(old.GetResourceVersion())
		return true, api.Update(ctx, next, client.DryRunAll)
	}
}

func checkOperator(ctx context.Context, api client.Client, namespace string, results *report) bool {
	var deployments appsv1.DeploymentList
	if err := api.List(ctx, &deployments, client.InNamespace(namespace)); err != nil {
		results.add(pending, "operator", "cannot list Operator deployments in %s: %v", namespace, err)
		return false
	}
	found := false
	old := false
	for _, deployment := range deployments.Items {
		for _, container := range deployment.Spec.Template.Spec.Containers {
			repository, _, _ := strings.Cut(container.Image, "@")
			repository = repository[strings.LastIndex(repository, "/")+1:]
			if !strings.Contains(repository, "doris-operator") && !strings.Contains(deployment.Name, "doris-operator") &&
				!strings.Contains(deployment.Name, "dorisoperator") {
				continue
			}
			found = true
			_, tag, _ := strings.Cut(repository, ":")
			switch strings.TrimPrefix(tag, "operator-") {
			case "26.0.0", "26.0.1":
				old = true
			}
			results.add(advice, "operator", "%s/%s uses %s; use a release that includes the root default-init override", namespace, deployment.Name, container.Image)
		}
	}
	if !found {
		results.add(pending, "operator", "no Doris Operator deployment detected in %s; specify --operator-namespace or verify the release", namespace)
	}
	return old
}

func (r report) write(out io.Writer, format string, requireVerified bool) error {
	var blocks, unknown int
	for _, entry := range r {
		switch entry.Status {
		case blocked:
			blocks++
		case pending:
			unknown++
		}
		if format == "text" {
			fmt.Fprintf(out, "[%s] %s: %s\n", entry.Status, entry.Check, entry.Message)
		}
	}
	if format == "json" {
		if err := json.NewEncoder(out).Encode(r); err != nil {
			return err
		}
	}
	if blocks > 0 {
		return fmt.Errorf("preflight found %d blocking issue(s)", blocks)
	}
	if requireVerified && unknown > 0 {
		return fmt.Errorf("preflight has %d pending check(s)", unknown)
	}
	return nil
}
