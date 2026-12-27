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

package sub_controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	v1 "github.com/apache/doris-operator/api/doris/v1"
	"github.com/apache/doris-operator/pkg/common/utils/resource"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const storageClass = "storage class"

// checkNames rejects added, renamed and removed volumes.
func (p *claimPlan) checkNames(templates []core.PersistentVolumeClaim) error {
	want, have := resource.ClaimNames(templates), resource.ClaimNames(p.live.Spec.VolumeClaimTemplates)
	if slices.Equal(want, have) {
		return nil
	}
	return p.report.invalid("StatefulSet %s has %s, but the cluster spec and the configuration file describe %s. "+
		"Kubernetes cannot add, rename or remove volumes of a StatefulSet. "+
		"Restore the volumes in the cluster spec or the data directories in the configuration file",
		p.live.Name, volumeList(have), volumeList(want))
}

// checkSettings accepts a volume that has the settings of the StatefulSet or of
// all its claims. A StatefulSet keeps the settings of the day when it was
// created, so after the user replaced the claims only the cluster spec is right.
// Any other difference is a mistake that only the user can correct.
func (p *claimPlan) checkSettings(ctx context.Context, templates []core.PersistentVolumeClaim) error {
	var differences []string
	volumes := map[string][]string{}
	stored := false
	templates = slices.SortedFunc(slices.Values(templates), func(a, b core.PersistentVolumeClaim) int { return strings.Compare(a.Name, b.Name) })
	for i := range templates {
		t := &templates[i]
		want, created := p.claimSettings(t), p.claimSettings(p.originals[t.Name])
		if maps.Equal(want, created) {
			continue
		}
		if p.changed == nil {
			p.changed = map[string]bool{}
		}
		p.changed[t.Name] = true
		claims, err := p.memberClaims(ctx, t.Name)
		if err != nil {
			return err
		}
		names := maps.Clone(want)
		maps.Copy(names, created)
		var wrong []string
		for _, name := range slices.Sorted(maps.Keys(names)) {
			if want[name] != created[name] {
				wrong = append(wrong, p.difference(name, want[name], created[name], claims)...)
			}
		}
		if len(wrong) == 0 {
			continue
		}
		difference := strings.Join(wrong, ", ")
		if volumes[difference] == nil {
			differences = append(differences, difference)
		}
		volumes[difference] = append(volumes[difference], t.Name)
		stored = stored || slices.ContainsFunc(claims, func(c *core.PersistentVolumeClaim) bool {
			return c.Status.Phase != core.ClaimPending || c.Spec.VolumeName != ""
		})
	}
	if len(differences) == 0 {
		return nil
	}
	for i, difference := range differences {
		verb := " has "
		if len(volumes[difference]) > 1 {
			verb = " have "
		}
		differences[i] = volumeList(volumes[difference]) + verb + difference
	}
	message := fmt.Sprintf("the cluster spec does not match the existing claims of StatefulSet %s: %s. Kubernetes cannot change these settings. Restore them in the cluster spec",
		p.live.Name, strings.Join(differences, "; "))
	if !stored {
		// The previous settings can be the wrong ones, such as a mistyped
		// storage class. No Pod has started with these claims.
		message += fmt.Sprintf(". If the new settings are the right ones, delete StatefulSet %s and its Pending claims, which have no storage yet. The Operator creates them again", p.live.Name)
	}
	return p.report.invalid("%s", message)
}

// difference describes a setting of the cluster spec that the claims do not
// have, with the value to restore: the one of all claims, or else the one of the
// StatefulSet, which is always accepted.
func (p *claimPlan) difference(name, want, created string, claims []*core.PersistentVolumeClaim) []string {
	var values []string
	for _, claim := range claims {
		values = append(values, p.claimSettings(claim)[name])
	}
	have := created
	if len(slices.Compact(slices.Clone(values))) == 1 {
		have = values[0]
	}
	if len(claims) == 0 || have == want {
		return nil
	}
	text := setting(name, have) + " instead of " + shorten(want)
	if want == "" {
		text += "none"
	}
	var others []string
	for i, claim := range claims {
		if values[i] != have {
			others = append(others, claim.Name)
		}
	}
	if len(others) != 0 {
		text += " (except PVC " + firstNames(others) + ")"
	}
	return []string{text}
}

// memberClaims returns the existing claims of a volume. A claim that is being
// deleted does not count, and the Operator waits until it is gone.
func (p *claimPlan) memberClaims(ctx context.Context, volume string) ([]*core.PersistentVolumeClaim, error) {
	var claims []*core.PersistentVolumeClaim
	for n := int32(0); n < p.replicas; n++ {
		pvc, err := p.claim(ctx, resource.BuildPVCName(p.desired.Name, strconv.Itoa(int(n)), volume))
		if err != nil {
			return nil, err
		}
		if pvc != nil && pvc.DeletionTimestamp == nil {
			claims = append(claims, pvc)
		}
	}
	return claims, nil
}

// claim returns a claim, or nil if it does not exist. Kubernetes finds the claims
// of a StatefulSet by name, so a claim of the user can lack the labels by which
// the others are listed.
func (p *claimPlan) claim(ctx context.Context, name string) (*core.PersistentVolumeClaim, error) {
	if pvc := p.existing[name]; pvc != nil {
		return pvc, nil
	}
	var pvc core.PersistentVolumeClaim
	if err := p.reader.Get(ctx, client.ObjectKey{Namespace: p.desired.Namespace, Name: name}, &pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	p.existing[name] = &pvc
	return &pvc, nil
}

// claimSettings returns the settings that a claim keeps for its lifetime. The
// size is checked separately.
func (p *claimPlan) claimSettings(claim *core.PersistentVolumeClaim) map[string]string {
	settings := map[string]string{}
	_, integrated := p.owner.(*v1.DorisCluster)
	if integrated {
		settings["provisioner"] = string(v1.PVCProvisionerStatefulSet)
	}
	for key, value := range claim.Annotations {
		switch key {
		case p.manager:
			settings["provisioner"] = value
			if integrated {
				settings["provisioner"] = string(v1.PVCProvisionerOperator)
			}
		case resource.PVCCreatedForCluster, resource.PVCExpansionOwner, v1.ComponentResourceHash:
			// The Operator adds these.
		default:
			settings["annotation "+key] = strconv.Quote(value)
		}
	}
	spec := claim.Spec.DeepCopy()
	if spec.StorageClassName != nil {
		settings[storageClass] = strconv.Quote(*spec.StorageClassName)
	}
	slices.Sort(spec.AccessModes)
	settings["access modes"] = fmt.Sprint(spec.AccessModes)
	settings["volume mode"] = string(ptr.Deref(spec.VolumeMode, core.PersistentVolumeFilesystem))
	spec.StorageClassName, spec.AccessModes, spec.VolumeMode = nil, nil, nil
	delete(spec.Resources.Requests, core.ResourceStorage)
	// The other fields are rare. Their names lead to the setting.
	var fields map[string]json.RawMessage
	if raw, err := json.Marshal(spec); err == nil && json.Unmarshal(raw, &fields) == nil {
		for name, value := range fields {
			if string(value) != "{}" {
				settings["persistentVolumeClaimSpec."+name] = string(value)
			}
		}
	}
	return settings
}

func setting(name, value string) string {
	if value == "" {
		return "no " + name
	}
	return name + " " + shorten(value)
}

// shorten keeps a long value, such as JSON in an annotation, from filling the
// message.
func shorten(value string) string {
	end := 80
	if len(value) <= end {
		return value
	}
	for !utf8.RuneStart(value[end]) {
		end--
	}
	short := value[:end] + "..."
	if value[0] == '"' {
		short += `"`
	}
	return short
}

func volumeList(names []string) string {
	switch len(names) {
	case 0:
		return "no volumes"
	case 1:
		return "volume " + names[0]
	}
	return "volumes " + strings.Join(names, ", ")
}
