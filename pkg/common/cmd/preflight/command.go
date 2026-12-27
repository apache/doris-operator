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
	"regexp"
	"slices"
	"strings"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/feheap"
	"github.com/apache/doris-operator/pkg/common/utils/runtimeconfig"
	"github.com/spf13/cobra"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	concurrency                                                                          int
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
	flags.DurationVar(&opts.timeout, "timeout", 2*time.Minute, "Maximum time for each live probe; a probe Pod that stays unschedulable for a quarter of it ends early")
	flags.StringVar(&opts.storageEndpoint, "storage-endpoint", "", "Disaggregated object storage URL or host:port for the optional reachability probe")
	flags.IntVar(&opts.concurrency, "probe-concurrency", defaultProbeConcurrency, "Maximum number of probe Pods that run at the same time")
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
	if opts.concurrency < 1 {
		return fmt.Errorf("probe-concurrency must be at least 1")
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
	// Parallel probes poll their Pods. The client-go default of 5 requests
	// per second would slow them down.
	restConfig.QPS, restConfig.Burst = 50, 100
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
	results.checkElasticity(manifest.object, kube.Discovery())
	existing, kept, err := dryRunCluster(ctx, api, manifest.object)
	if err != nil {
		results.manifestRejected(manifest.object.GetKind(), err)
		return results.write(cmd.OutOrStdout(), opts.output, opts.requireVerified)
	} else {
		results.add(passed, "cluster manifest", "%s %s/%s accepted by the API server", manifest.object.GetKind(), namespace, manifest.object.GetName())
	}
	if len(kept) != 0 {
		results.add(advice, "cluster manifest", "the preview keeps %s from the live cluster: the manifest omits it, and applying the manifest keeps it",
			strings.Join(kept, " and "))
	}
	if existing {
		results.addClusterConditions(manifest.object)
	}
	if class, _, _ := unstructured.NestedString(manifest.object.Object, "spec", "authSecretProviderClass"); class != "" {
		results.add(advice, "management credentials", "verify the Operator binding and both CSI mounts for %s %s/%s. Preflight does not read credentials or test the database login",
			manifest.object.GetKind(), namespace, manifest.object.GetName())
	}
	configMaps := manifest.configMaps(namespace)
	owner := &probeOwner{api: api, namespace: namespace}
	probes := probeRunner{api: api, kube: kube, timeout: opts.timeout,
		pods: newProbeLimits(opts.concurrency), claims: newProbeLimits(opts.concurrency), owner: owner}
	preview := &templateClient{Client: api, manifests: configMaps, probes: probes, live: opts.probe}
	components, fdb, err := buildComponents(ctx, preview, manifest.object)
	if err != nil {
		results.renderFailure("cluster configuration", err)
	} else {
		results.checkComponents(ctx, probes, components, fdb, configMaps, opts, preferAutomatic, oldOperator, nodeContact)
	}
	results.removeProbeOwner(ctx, owner)
	if err := ctx.Err(); err != nil {
		results.add(blocked, "preflight", "%v", err)
	}
	return results.write(cmd.OutOrStdout(), opts.output, opts.requireVerified)
}

// checkComponents checks the components and the disaggregated dependencies
// in parallel; the report keeps their order.
func (r *report) checkComponents(ctx context.Context, probes probeRunner, components []component, fdb *dv1.FDB,
	configMaps map[client.ObjectKey]*corev1.ConfigMap, opts options, preferAutomatic, oldOperator bool, contact string) {
	var checks []func(*report)
	for _, component := range components {
		checks = append(checks, func(r *report) {
			if ctx.Err() != nil {
				return
			}
			if component.renderErr != nil {
				r.renderFailure(component.name+" template preparation", component.renderErr)
				return
			}
			r.addTemplate(component)
			r.addClaims(component)
			r.checkComponent(ctx, probes, component, opts.probe, preferAutomatic, oldOperator, contact)
		})
	}
	if fdb != nil && len(components) != 0 {
		checks = append(checks, func(r *report) {
			if ctx.Err() == nil {
				r.checkDependencies(ctx, probes, components[0], fdb, configMaps, opts.storageEndpoint, opts.probe)
			}
		})
	}
	r.parallel(checks...)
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

// dryRunCluster dry-runs the manifest against the live cluster object. For
// an existing cluster it also returns the policy annotations that it kept
// from the live object.
func dryRunCluster(ctx context.Context, api client.Client, object *unstructured.Unstructured) (existing bool, kept []string, err error) {
	old := &unstructured.Unstructured{}
	old.SetGroupVersionKind(object.GroupVersionKind())
	next := object.DeepCopy()
	switch err := api.Get(ctx, client.ObjectKeyFromObject(object), old); {
	case apierrors.IsNotFound(err):
		if err := api.Create(ctx, next, client.DryRunAll, strictFields); err != nil {
			return false, nil, err
		}
		*object = *next
		return false, nil, nil
	case err != nil:
		return false, nil, err
	default:
		next.SetResourceVersion(old.GetResourceVersion())
		next.SetUID(old.GetUID())
		kept = keepPolicyRecords(old, next)
		if status, present := old.Object["status"]; present {
			next.Object["status"] = status
		}
		if err := api.Update(ctx, next, client.DryRunAll, strictFields); err != nil {
			return true, nil, err
		}
		*object = *next
		return true, kept, nil
	}
}

// strictFields makes the API server reject a manifest field that the
// installed CRD does not declare, as kubectl apply does by default. Without
// it the server drops the field and the preview evaluates a field that the
// cluster never stores. Helm does not upgrade CRDs, so a new Operator can run
// with the CRDs of an earlier release.
var strictFields = client.FieldValidation(metav1.FieldValidationStrict)

// unknownFieldPattern matches a field that a strict request names: the API
// server reports its path, not its value.
var unknownFieldPattern = regexp.MustCompile(`unknown field "([^"]+)"`)

func (r *report) manifestRejected(kind string, err error) {
	if apierrors.IsBadRequest(err) {
		var fields []string
		for _, match := range unknownFieldPattern.FindAllStringSubmatch(err.Error(), -1) {
			fields = append(fields, match[1])
		}
		slices.Sort(fields)
		if fields = slices.Compact(fields); len(fields) != 0 {
			r.add(blocked, "cluster manifest", "the installed %s CRD does not declare %s; correct the field names, or upgrade the Doris CRDs to the Operator's release first (Helm does not upgrade CRDs)",
				kind, strings.Join(fields, ", "))
			return
		}
	}
	status := blocked
	if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) && strings.Contains(err.Error(), "cannot ") {
		status = pending
	}
	r.add(status, "cluster manifest", "API dry-run using the CLI identity failed (%s)", apiReason(err))
}

// policyAnnotations record the compatibility choices that the Operator makes
// for a cluster, for example to keep the layout of an installation that an
// earlier Operator created. A desired manifest usually omits them.
var policyAnnotations = []string{feheap.PolicyAnnotation, runtimeconfig.PolicyAnnotation}

// keepPolicyRecords copies to the candidate the policy annotations that
// applying the manifest leaves on the live cluster, and describes them. A
// value in the manifest wins. An apply also removes an annotation that the
// applying tool set earlier and the manifest now omits, so only other
// values, such as the Operator's records, are kept.
func keepPolicyRecords(live, next *unstructured.Unstructured) []string {
	var kept []string
	for _, key := range policyAnnotations {
		value := live.GetAnnotations()[key]
		if _, set := next.GetAnnotations()[key]; set || value == "" || appliedAnnotation(live, key) {
			continue
		}
		annotations := next.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		annotations[key] = value
		next.SetAnnotations(annotations)
		if slices.Contains([]string{runtimeconfig.Auto, runtimeconfig.Legacy, runtimeconfig.Enabled, runtimeconfig.Disabled}, value) {
			kept = append(kept, key+"="+value)
		} else {
			kept = append(kept, key+" (an unsupported value)")
		}
	}
	return kept
}

// appliedAnnotation reports whether a tool that applies manifests owns the
// annotation, so that applying a manifest without it removes it: kubectl
// client-side apply records it in its last-applied configuration,
// server-side apply in an Apply entry of managedFields, and Helm 3 in an
// entry of its own.
func appliedAnnotation(live *unstructured.Unstructured, key string) bool {
	if raw := live.GetAnnotations()[corev1.LastAppliedConfigAnnotation]; raw != "" {
		var applied struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if json.Unmarshal([]byte(raw), &applied) == nil {
			if _, present := applied.Metadata.Annotations[key]; present {
				return true
			}
		}
	}
	for _, entry := range live.GetManagedFields() {
		if entry.FieldsV1 == nil || entry.Operation != metav1.ManagedFieldsOperationApply && !strings.HasPrefix(entry.Manager, "helm") {
			continue
		}
		var owned struct {
			Metadata struct {
				Annotations map[string]json.RawMessage `json:"f:annotations"`
			} `json:"f:metadata"`
		}
		if json.Unmarshal(entry.FieldsV1.Raw, &owned) == nil {
			if _, present := owned.Metadata.Annotations["f:"+key]; present {
				return true
			}
		}
	}
	return false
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
	result := string(reason)
	if reason == "" || reason == "Unknown" {
		var status apierrors.APIStatus
		if !errors.As(err, &status) || status.Status().Code < 400 {
			return "transport or client error"
		}
		// An admission webhook can deny a request without a reason.
		result = fmt.Sprintf("HTTP %d", status.Status().Code)
	}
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
	if cause := rejectionCause(err); cause != "" {
		result += ": " + cause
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
