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
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/feheap"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	"github.com/spf13/cobra"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8sversion "k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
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
	Status  string           `json:"status"`
	Check   string           `json:"check"`
	Message string           `json:"message"`
	Details *templateDetails `json:"details,omitempty"`
}

type report []finding

func (r *report) add(status, check, format string, args ...any) {
	*r = append(*r, finding{Status: status, Check: check, Message: fmt.Sprintf(format, args...)})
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
	scheme, err := preflightScheme()
	if err != nil {
		return err
	}
	api, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	var results report
	operatorNamespace := opts.operatorNamespace
	if operatorNamespace == "" {
		operatorNamespace = namespace
	}
	oldOperator := checkOperator(ctx, api, operatorNamespace, &results)
	existing, err := dryRunCluster(ctx, api, manifest.object)
	if err != nil {
		status := blocked
		if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) && strings.Contains(err.Error(), "cannot ") {
			status = pending
		}
		results.add(status, "cluster manifest", "API dry-run using the CLI identity failed (%s)", apiReason(err))
		return results.write(cmd.OutOrStdout(), opts.output, opts.requireVerified)
	} else {
		results.add(passed, "cluster manifest", "%s %s/%s accepted by the API server", manifest.object.GetKind(), namespace, manifest.object.GetName())
	}
	if existing {
		results.addClusterConditions(manifest.object)
	}
	configMaps := manifest.configMaps(namespace)
	probes := probeRunner{api: api, kube: kube, timeout: opts.timeout}
	preview := &templateClient{Client: api, manifests: configMaps, probes: probes, live: opts.probe}
	components, fdb, err := buildComponents(ctx, preview, manifest.object)
	if err != nil {
		results.renderFailure("cluster configuration", err)
		return results.write(cmd.OutOrStdout(), opts.output, opts.requireVerified)
	}
	for _, component := range components {
		if ctx.Err() != nil {
			break
		}
		if component.renderErr != nil {
			results.renderFailure(component.name+" template preparation", component.renderErr)
			continue
		}
		results.addTemplate(component)
		results.checkComponent(ctx, probes, component, opts.probe, preferAutomatic, oldOperator, nodeContact)
	}
	if fdb != nil && len(components) != 0 && ctx.Err() == nil {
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

func preflightScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, dorisv1.AddToScheme, dv1.AddToScheme} {
		if err := register(scheme); err != nil {
			return nil, err
		}
	}
	return scheme, nil
}

func dryRunCluster(ctx context.Context, api client.Client, object *unstructured.Unstructured) (bool, error) {
	old := &unstructured.Unstructured{}
	old.SetGroupVersionKind(object.GroupVersionKind())
	next := object.DeepCopy()
	switch err := api.Get(ctx, client.ObjectKeyFromObject(object), old); {
	case apierrors.IsNotFound(err):
		if err := api.Create(ctx, next, client.DryRunAll); err != nil {
			return false, err
		}
		*object = *next
		return false, nil
	case err != nil:
		return false, err
	default:
		next.SetResourceVersion(old.GetResourceVersion())
		next.SetUID(old.GetUID())
		// These controller annotations choose compatibility paths on existing
		// installations even if the supplied desired YAML omits them.
		for _, key := range []string{runtimeconfig.PolicyAnnotation, feheap.PolicyAnnotation} {
			if value := old.GetAnnotations()[key]; value != "" {
				annotations := next.GetAnnotations()
				if annotations == nil {
					annotations = make(map[string]string)
				}
				annotations[key] = value
				next.SetAnnotations(annotations)
			}
		}
		if status, present := old.Object["status"]; present {
			next.Object["status"] = status
		}
		if err := api.Update(ctx, next, client.DryRunAll); err != nil {
			return true, err
		}
		*object = *next
		return true, nil
	}
}

func checkOperator(ctx context.Context, api client.Client, namespace string, results *report) bool {
	var deployments appsv1.DeploymentList
	if err := api.List(ctx, &deployments, client.InNamespace(namespace)); err != nil {
		results.add(pending, "operator", "cannot list Operator deployments in %s (%s)", namespace, apiReason(err))
		return false
	}
	type candidate struct {
		name, image string
		ready       bool
	}
	var candidates []candidate
	for _, deployment := range deployments.Items {
		for _, container := range deployment.Spec.Template.Spec.Containers {
			name, _ := splitImageTag(container.Image)
			operator := strings.HasSuffix(name, "doris-operator") || strings.Contains(deployment.Name, "doris-operator") ||
				strings.Contains(deployment.Name, "dorisoperator")
			if operator && (strings.Contains(container.Name, "operator") || container.Name == "manager" ||
				len(deployment.Spec.Template.Spec.Containers) == 1) {
				replicas := int32(1)
				if deployment.Spec.Replicas != nil {
					replicas = *deployment.Spec.Replicas
				}
				candidates = append(candidates, candidate{deployment.Name, container.Image, replicas > 0 &&
					deployment.Status.ObservedGeneration >= deployment.Generation &&
					deployment.Status.UpdatedReplicas == replicas && deployment.Status.ReadyReplicas == replicas})
			}
		}
	}
	if len(candidates) != 1 {
		results.add(pending, "operator", "found %d Operator candidates in %s; identify the controller for this workload or specify --operator-namespace", len(candidates), namespace)
		return false
	}
	c := candidates[0]
	name, tag := splitImageTag(c.image)
	if tag == "" && strings.Contains(c.image, "@") {
		results.add(pending, "operator", "%s/%s pins its image by digest without a tag, so its release is unknown; verify that it implements the requested CRD fields and template behavior, or keep the release tag in the reference (name:tag@sha256:...)", namespace, c.name)
		return false
	}
	official := strings.HasSuffix(name, "/apache/doris") || name == "apache/doris" ||
		strings.HasSuffix(name, "/apache/doris-operator") || name == "apache/doris-operator"
	if official && (strings.HasPrefix(tag, "operator-") || strings.HasSuffix(name, "doris-operator")) {
		if v, err := k8sversion.ParseSemantic(strings.TrimPrefix(tag, "operator-")); err == nil {
			if v.LessThan(k8sversion.MustParseSemantic("26.0.2")) {
				results.add(advice, "operator", "%s/%s declares release %s, which predates the new node initialization modes", namespace, c.name, v.String())
				return true
			}
			if c.ready && v.PreRelease() == "" && (strings.HasPrefix(name, "apache/") || strings.HasPrefix(name, "docker.io/apache/")) {
				results.add(passed, "operator", "%s/%s has rolled out Apache Doris Operator %s", namespace, c.name, v.String())
				return false
			}
		}
	}
	results.add(pending, "operator", "verify that the running image for %s/%s implements the requested CRD fields and template behavior", namespace, c.name)
	return false
}

// splitImageTag returns the repository and the tag of an image reference. A
// reference pinned by digest keeps its tag: "name:tag@sha256:..." names the
// release in the tag, and the runtime pulls the digest.
func splitImageTag(ref string) (repository, tag string) {
	ref, _, _ = strings.Cut(ref, "@")
	colon := strings.LastIndex(ref, ":")
	if colon <= strings.LastIndex(ref, "/") {
		return ref, ""
	}
	return ref[:colon], ref[colon+1:]
}

// The API can echo manifest values in its free-form status message. Keep
// diagnostic field names and reasons without emitting configuration values.
func apiReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case meta.IsNoMatchError(err):
		return "the API server does not serve this kind; install the matching Doris CRDs"
	}
	reason := apierrors.ReasonForError(err)
	if reason == "" || reason == "Unknown" {
		return "transport or client error"
	}
	result := string(reason)
	if status, ok := err.(apierrors.APIStatus); ok && status.Status().Details != nil {
		var causes []string
		for _, cause := range status.Status().Details.Causes {
			if cause.Field != "" {
				causes = append(causes, cause.Field)
			}
		}
		slices.Sort(causes)
		if len(causes) > 0 {
			result += ": " + strings.Join(slices.Compact(causes), ", ")
		}
	}
	return result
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
