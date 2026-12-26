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

package resource

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// copies mounts ConfigMaps as "name:directory" in this order. Each contains the
// configuration file with its own name as log_dir, except for "extras".
func copies(component dorisv1.ComponentType, refs ...string) (*dorisv1.BaseSpec, []*corev1.ConfigMap) {
	spec := &dorisv1.BaseSpec{}
	var configMaps []*corev1.ConfigMap
	for _, ref := range refs {
		name, dir, _ := strings.Cut(ref, ":")
		data := map[string]string{GetDefaultResolveKey(component): "log_dir = " + name + "\n"}
		if name == "extras" {
			data = map[string]string{"hdfs-site.xml": "<configuration/>"}
		}
		configMaps = append(configMaps, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: data})
		spec.ConfigMapInfo.ConfigMaps = append(spec.ConfigMapInfo.ConfigMaps, dorisv1.MountConfigMapInfo{ConfigMapName: name, MountPath: dir})
	}
	return spec, configMaps
}

// The startup script of the images decides which file Doris reads. Only the
// file in /etc/doris takes part in automatic restarts.
func TestUsedConfigFile(t *testing.T) {
	homes := map[dorisv1.ComponentType]string{
		dorisv1.Component_FE:     "/opt/apache-doris/fe",
		dorisv1.Component_BE:     "/opt/apache-doris/be",
		dorisv1.Component_CN:     "/opt/apache-doris/be",
		dorisv1.Component_Broker: "/opt/apache-doris/apache_hdfs_broker",
	}
	for component, home := range homes {
		conf := home + "/conf"
		for _, tc := range []struct {
			name          string
			refs          []string
			variable      []string
			used, watched string
		}{
			{"no ConfigMap", nil, nil, "", ""},
			{"default directory", []string{"a:"}, nil, "a", "a"},
			{"default directory, written out", []string{"a:/etc/doris/"}, nil, "a", "a"},
			{"another directory", []string{"a:/opt/other"}, nil, "a", ""},
			{"conf directory", []string{"a:" + conf + "/"}, nil, "a", ""},
			{"the default directory decides", []string{"b:/opt/other", "a:"}, nil, "a", "a"},
			{"the order does not matter", []string{"a:/etc/doris", "b:/opt/other"}, nil, "a", "a"},
			{"the conf directory decides", []string{"b:/etc/doris", "a:" + conf}, nil, "a", ""},
			{"neither is read by the image", []string{"a:/opt/one", "b:/opt/two"}, nil, "a", ""},
			{"extra files only", []string{"extras:"}, nil, "", "extras"},
			{"extra files in the default directory", []string{"extras:", "a:/opt/other"}, nil, "a", ""},
			{"extra files in the conf directory", []string{"extras:" + conf, "a:"}, nil, "a", "a"},
			{"changed directory", []string{"b:", "a:/opt/other"}, []string{"/opt/other/"}, "a", ""},
			{"changed twice", []string{"b:/opt/one", "a:/opt/two"}, []string{"/opt/one", "/opt/two"}, "a", ""},
			{"empty variable", []string{"b:/opt/other", "a:"}, []string{""}, "a", "a"},
			{"the conf directory still decides", []string{"b:/opt/other", "a:" + conf}, []string{"/opt/other"}, "a", ""},
		} {
			spec, configMaps := copies(component, tc.refs...)
			for _, value := range tc.variable {
				spec.EnvVars = append(spec.EnvVars, corev1.EnvVar{Name: "CONFIGMAP_MOUNT_PATH", Value: value})
			}
			// Only the cluster definition decides, not the order of the objects.
			slices.Reverse(configMaps)
			config, source, err := ResolveMountedConfigMaps(spec, configMaps, component)
			if err != nil {
				t.Fatal(err)
			}
			used, _ := config["log_dir"].(string)
			watched := ""
			if source != nil {
				watched = source.Name
			}
			if used != tc.used || watched != tc.watched {
				t.Errorf("%s, %s: read %q and watched %q, want %q and %q", component, tc.name, used, watched, tc.used, tc.watched)
			}
		}
	}
}

func TestCheckConfigCopies(t *testing.T) {
	disk := func(name, dir string) dorisv1.PersistentVolume {
		return dorisv1.PersistentVolume{Name: name, MountPath: dir}
	}
	follows := []dorisv1.PersistentVolume{disk("data", "")}
	const logs, standard = "/opt/apache-doris/be/log", "/opt/apache-doris/be/storage"
	one := []string{"used:"}
	for _, tc := range []struct {
		name    string
		refs    []string
		conf    string
		volumes []dorisv1.PersistentVolume
		// mounted lists the claims of the live StatefulSet as "name:directory".
		mounted []string
		edit    func(*dorisv1.BaseSpec, *appsv1.StatefulSet)
		want    []string
	}{
		{name: "the volume moves", conf: "/data/b", volumes: follows, mounted: []string{"data:/data/a"},
			want: []string{`be.conf is in the ConfigMaps "first" (/opt/other), "used" (/etc/doris)`, "in /etc/doris and keeps its data in /data/b", "volumes of d-be are mounted at /data/a", `Then remove "first" from`}},
		{name: "three copies", refs: []string{"first:/opt/other", "second:/opt/more", "used:"}, conf: "/data/b", volumes: follows, mounted: []string{"data:/data/a"},
			want: []string{`"second" (/opt/more)`, `remove "first", "second" from`}},
		{name: "the volume is already right", conf: "/data/a/", volumes: follows, mounted: []string{"data:/data/a"}},
		{name: "another order of the directories", conf: "/data/b;/data/a", volumes: follows, mounted: []string{"data-a:/data/a", "data-b:/data/b"}},
		{name: "one directory more", conf: "/data/a;/data/b", volumes: follows, mounted: []string{"data:/data/a"},
			want: []string{"/data/a, /data/b", "Then list the volumes in persistentVolumes with their current names"}},
		{name: "one directory less", conf: "/data/a", volumes: follows, mounted: []string{"data-a:/data/a", "data-b:/data/b"},
			want: []string{"mounted at /data/a, /data/b", "current names and the mountPath for /data/a and remove"}},
		{name: "two volumes with the same names", conf: "/new/a;/new/b", volumes: follows, mounted: []string{"data-a:/old/a", "data-b:/old/b"},
			want: []string{`Then remove "first" from`}},
		{name: "the volume moves below itself", conf: "/data/be", volumes: follows, mounted: []string{"data:/data"}, want: []string{"/data/be"}},
		// The user decided where these volumes are. Only the data counts.
		{name: "fixed directory without the data", conf: "/data/b", volumes: []dorisv1.PersistentVolume{disk("data", "/data/a")}, mounted: []string{"data:/data/a"},
			want: []string{"Then list the volumes in persistentVolumes with their current names and the mountPath for /data/b and remove"}},
		{name: "fixed directory with the data", conf: "/data/b", volumes: []dorisv1.PersistentVolume{disk("data", "/data/b")}, mounted: []string{"data:/data/b"}},
		{name: "fixed directory above the data", conf: "/data/be", volumes: []dorisv1.PersistentVolume{disk("data", "/data/")}, mounted: []string{"data:/data"}},
		{name: "fixed directory with a similar name", conf: "/data/be", volumes: []dorisv1.PersistentVolume{disk("data", "/data/b")}, mounted: []string{"data:/data/b"}, want: []string{"/data/be"}},
		{name: "volumes for logs do not matter", conf: "/data/a", volumes: append(follows, disk("log", logs)), mounted: []string{"data:/data/a", "log:" + logs}},
		{name: "a removed volume for logs does not matter", conf: "/data/a", volumes: follows, mounted: []string{"data:/data/a", "log:" + logs}},
		// The next image change replaces the Pods of these anyway.
		{name: "no volume", conf: "/data/b"},
		{name: "a volume for logs only", conf: "/data/b", volumes: []dorisv1.PersistentVolume{disk("log", logs)}, mounted: []string{"log:" + logs}},
		{name: "no data directory", conf: "", volumes: follows, mounted: []string{"data:/data/a"}},
		{name: "computation node", conf: "/data/b\nbe_node_role = computation", volumes: follows, mounted: []string{"data:/data/a"}},
		{name: "one copy", refs: []string{"used:", "extras:/opt/other"}, conf: "/data/b", volumes: follows, mounted: []string{"data:/data/a"}},
		// The earlier Operator followed the file that Doris reads.
		{name: "the used copy is first", refs: []string{"used:", "first:/opt/other"}, conf: "/data/b", volumes: follows, mounted: []string{"data:/data/a"}},
		{name: "written by this Operator", conf: "/data/b", volumes: follows, mounted: []string{"data:/data/a"},
			edit: func(_ *dorisv1.BaseSpec, live *appsv1.StatefulSet) { RecordTemplate(live, live, live) }},
		{name: "written by this Operator before a rollback", conf: "/data/b", volumes: follows, mounted: []string{"data:/data/a"}, want: []string{"/data/a"},
			edit: func(_ *dorisv1.BaseSpec, live *appsv1.StatefulSet) {
				RecordTemplate(live, live, live)
				live.Annotations[dorisv1.ComponentResourceHash] = "earlier Operator"
			}},
		// The earlier Operator could not read the file and used the default directory.
		{name: "unread file", refs: one, conf: "/data/b", volumes: follows, mounted: []string{"data:" + standard},
			want: []string{`keeps its data in /data/b (see be.conf in ConfigMap "used")`, "a volume of d-be is mounted at the default directory " + standard, "Then set the mountPath of this volume to /data/b."}},
		{name: "unread file, two directories", refs: one, conf: "/data/a;/data/b", volumes: follows, mounted: []string{"data:" + standard},
			want: []string{"in /data/a, /data/b (see", "set the mountPath of this volume to /data."}},
		{name: "unread file, nothing in common", refs: one, conf: "/ssd/a;/hdd/b", volumes: follows, mounted: []string{"data:" + standard},
			want: []string{"set storage_root_path to directories below " + standard + " and the mountPath of this volume to " + standard}},
		{name: "unread file, one directory on the volume", refs: one, conf: standard + ";/data/b", volumes: follows, mounted: []string{"data:" + standard}, want: []string{"/data/b"}},
		{name: "unread file, volume for logs as well", refs: one, conf: "/data/b", volumes: append(follows, disk("log", logs)), mounted: []string{"log:" + logs, "data:" + standard}, want: []string{"/data/b"}},
		{name: "unread file, data moved", refs: one, conf: "/data/b", volumes: []dorisv1.PersistentVolume{disk("data", "/data/b/")}, mounted: []string{"data:" + standard}},
		{name: "unread file, data moved below the volume", refs: one, conf: "/data/a;/data/b", volumes: []dorisv1.PersistentVolume{disk("data", "/data")}, mounted: []string{"data:" + standard}},
		{name: "unread file, another directory chosen", refs: one, conf: "/data/b", volumes: []dorisv1.PersistentVolume{disk("data", "/data/c")}, mounted: []string{"data:" + standard}, want: []string{"/data/b"}},
		{name: "default directory", refs: one, conf: standard + "/", volumes: follows, mounted: []string{"data:" + standard}},
		{name: "the user chose the default directory", refs: one, conf: "/data/b", volumes: []dorisv1.PersistentVolume{disk("data", standard)}, mounted: []string{"data:" + standard}},
		{name: "unread file of a computation node", refs: one, conf: "/data/b\nbe_node_role = computation", volumes: follows, mounted: []string{"data:" + standard}},
		{name: "read by this Operator", refs: one, conf: "/data/b", volumes: follows, mounted: []string{"data:" + standard},
			edit: func(_ *dorisv1.BaseSpec, live *appsv1.StatefulSet) { RecordTemplate(live, live, live) }},
		{name: "unread first copy", conf: "/data/b", volumes: follows, mounted: []string{"data:" + standard}, want: []string{"volumes of d-be are mounted at " + standard, `Then remove "first" from`}},
		// The user confirms that this image reads the other directory.
		{name: "changed directory", conf: "/data/b", volumes: follows, mounted: []string{"data:/data/a"},
			edit: func(spec *dorisv1.BaseSpec, _ *appsv1.StatefulSet) {
				spec.EnvVars = []corev1.EnvVar{{Name: "CONFIGMAP_MOUNT_PATH", Value: "/opt/other"}}
			}},
		// The hold does not end because of a change that leaves the data where it is.
		{name: "another volume is removed", conf: "/data/b", volumes: follows, mounted: []string{"data:/data/a", "cache:/cache"}, want: []string{"/data/a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.refs == nil {
				tc.refs = []string{"first:/opt/other", "used:/etc/doris"}
			}
			spec, configMaps := copies(dorisv1.Component_BE, tc.refs...)
			spec.PersistentVolumes = tc.volumes
			for _, configMap := range configMaps {
				if configMap.Name == "used" {
					configMap.Data["be.conf"] = "storage_root_path = " + tc.conf + "\n"
				}
			}
			live := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "d-be"}}
			container := corev1.Container{Name: "be", VolumeMounts: []corev1.VolumeMount{{Name: "used", MountPath: "/etc/doris"}}}
			for _, mount := range tc.mounted {
				name, dir, _ := strings.Cut(mount, ":")
				container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: name, MountPath: dir})
				live.Spec.VolumeClaimTemplates = append(live.Spec.VolumeClaimTemplates, corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name}})
			}
			live.Spec.Template.Spec.Containers = []corev1.Container{container}
			if tc.edit != nil {
				tc.edit(spec, live)
			}
			config, _, err := ResolveMountedConfigMaps(spec, configMaps, dorisv1.Component_BE)
			if err != nil {
				t.Fatal(err)
			}
			err = CheckConfigCopies(spec, ConfigFiles(spec, configMaps, dorisv1.Component_BE), config, dorisv1.Component_BE, live)
			if (err != nil) != (tc.want != nil) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			for _, want := range append(tc.want, configCopyGuide) {
				if err != nil && !strings.Contains(err.Error(), want) {
					t.Errorf("the message lacks %q: %s", want, err)
				}
			}
			if err != nil && len(err.Error()) > 1024 {
				t.Errorf("the message has %d characters", len(err.Error()))
			}
		})
	}
}

// Moving the data without these steps loses tablets, so the link must work.
func TestConfigCopyGuide(t *testing.T) {
	file, anchor, _ := strings.Cut(strings.TrimPrefix(configCopyGuide, "https://github.com/apache/doris-operator/blob/master/"), "#")
	guide, err := os.ReadFile(filepath.Join("..", "..", "..", "..", filepath.FromSlash(file)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(guide), "# "+strings.ToUpper(anchor[:1])+strings.ReplaceAll(anchor[1:], "-", " ")+"\n") {
		t.Errorf("%s has no section %s", file, anchor)
	}
}

func TestCheckConfigCopiesOfFE(t *testing.T) {
	spec, configMaps := copies(dorisv1.Component_FE, "first:/opt/other", "used:")
	spec.PersistentVolumes = []dorisv1.PersistentVolume{{Name: "meta"}}
	live := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "d-fe"}, Spec: appsv1.StatefulSetSpec{
		VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "meta"}}}}}
	configMaps[0].Data["fe.conf"] = "meta_dir = ${meta_dir\n"
	for dir, held := range map[string]bool{fe_meta_path: false, path.Dir(fe_meta_path): true, "/data/meta": true} {
		live.Spec.Template.Spec.Containers = []corev1.Container{{Name: "fe", VolumeMounts: []corev1.VolumeMount{{Name: "meta", MountPath: dir}}}}
		config, _, err := ResolveMountedConfigMaps(spec, configMaps, dorisv1.Component_FE)
		if err != nil {
			t.Fatal(err)
		}
		if err := CheckConfigCopies(spec, ConfigFiles(spec, configMaps, dorisv1.Component_FE), config, dorisv1.Component_FE, live); (err != nil) != held {
			t.Errorf("metadata volume at %s: %v", dir, err)
		}
	}

	// The earlier Operator could not read the only file.
	spec, configMaps = copies(dorisv1.Component_FE, "used:")
	configMaps[0].Data["fe.conf"] = "meta_dir = /data/meta\nLD_LIBRARY_PATH = ${LD_LIBRARY_PATH}:/lib\n"
	live.Spec.Template.Spec.Containers = []corev1.Container{{Name: "fe", VolumeMounts: []corev1.VolumeMount{{Name: "meta", MountPath: fe_meta_path}}}}
	for dir, want := range map[string]string{"": "Then set the mountPath of this volume to /data/meta.", "/data/meta": ""} {
		spec.PersistentVolumes = []dorisv1.PersistentVolume{{Name: "meta", MountPath: dir}}
		config, _, err := ResolveMountedConfigMaps(spec, configMaps, dorisv1.Component_FE)
		if err != nil {
			t.Fatal(err)
		}
		err = CheckConfigCopies(spec, ConfigFiles(spec, configMaps, dorisv1.Component_FE), config, dorisv1.Component_FE, live)
		if (err != nil) != (want != "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("mountPath %q: got %v, want %q", dir, err, want)
		}
	}
}
