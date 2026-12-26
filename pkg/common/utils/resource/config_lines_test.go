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
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/magiconair/properties"
)

// One line that the library rejects must not hide the ports of the file.
func TestParseDorisConfigReadsTheOtherLines(t *testing.T) {
	tooDeep := ""
	for i := range maxReferences + 1 {
		tooDeep += fmt.Sprintf("K%d=${K%d}\n", i, i+1)
	}
	for _, tt := range []struct {
		name, content string
		settings      map[string]string
		skipped       []string
	}{
		{"a variable of the container", "LD_LIBRARY_PATH=${LD_LIBRARY_PATH}:/lib\n", map[string]string{"ld_library_path": ":/lib"}, nil},
		{"an earlier value in the file", "OPTS=-a\nOPTS=${OPTS} -b\nOPTS=${OPTS} -c\n", map[string]string{"opts": "-a -b -c"}, nil},
		{"DORIS_HOME", "DORIS_HOME=${DORIS_HOME}\nLOG_DIR=${DORIS_HOME}/log\n", map[string]string{"log_dir": "/opt/apache-doris/fe/log"}, nil},
		{"no closing brace", "x=${a\n", map[string]string{"x": "${a"}, []string{"x"}},
		{"a wrong escape", "x=\\uZZZZ\n", map[string]string{"x": `\uZZZZ`}, []string{"x"}},
		{"a backslash at the end", "x=a\\", map[string]string{"x": `a\`}, []string{"x"}},
		{"no key", "# comment\r\n\r\n=password\r\n", nil, []string{"line 3"}},
		{"a wrong escape in a key", "k\\uZZZZ=password\n", nil, []string{"line 1"}},
		{"a circle", "a=${b}\nb=${a}\nc=${a}/c\n", nil, []string{"a", "b", "c"}},
		{"a reference to a skipped setting", "a=${b}/a\nb=${c\n", nil, []string{"a", "b"}},
		{"a skipped DORIS_HOME", "DORIS_HOME=${a\nLOG_DIR=${DORIS_HOME}/log\n", nil, []string{"DORIS_HOME", "LOG_DIR"}},
		{"a corrected setting", "x=${a\nx=2\nOPTS=${OPTS}\n", map[string]string{"x": "2"}, nil},
		{"a setting that is broken later", "x=2\nx=${a\n", map[string]string{"x": "${a"}, []string{"x"}},
		{"a joined line", "OPTS=${OPTS} \\\n  -b\n", map[string]string{"opts": " -b"}, nil},
		{"special characters", "OPTS=${OPTS}#!=: \\\\ \\n\nk\\=\\ 1 = # 2\n", map[string]string{"opts": "#!=: \\ \n", "k= 1": "# 2"}, nil},
		{"references that are too deep", tooDeep, map[string]string{"k2": ""}, []string{"K0", "K1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			content := tt.content
			if !strings.HasSuffix(content, "\\") {
				content += "query_port=9130\n"
			} else {
				content = "query_port=9130\n" + content
			}
			settings, err := ParseDorisConfig([]byte(content), "/opt/apache-doris/fe", false)
			if err != nil {
				t.Fatal(err)
			}
			if settings["query_port"] != "9130" {
				t.Errorf("lost the port: %v", settings)
			}
			for key, value := range tt.settings {
				if settings[key] != value {
					t.Errorf("%s = %q, want %q", key, settings[key], value)
				}
			}
			skipped, unread := SkippedSettings(content, "/opt/apache-doris/fe")
			if !slices.Equal(skipped, tt.skipped) || !unread {
				t.Errorf("skipped %q, unread %t, want %q", skipped, unread, tt.skipped)
			}
		})
	}
}

// The Operator must not guess a value that it writes into the workload, and
// must not show the text of the file, which can hold passwords.
func TestParseDorisConfigNamesTheNeededSetting(t *testing.T) {
	for _, tt := range []struct {
		content, setting string
		skipped          []string
	}{
		{"query_port=${password\n", "query_port", []string{"query_port"}},
		{"query_port=${query_port}\n", "query_port", []string{"query_port"}},
		{"query_port=\\uZZZZpassword\n", "query_port", []string{"query_port"}},
		{"ROOT=/password/${a\nstorage_root_path=${ROOT}/storage\n", "storage_root_path", []string{"ROOT", "storage_root_path"}},
	} {
		settings, err := ParseDorisConfig([]byte("OPTS=password\n"+tt.content), "/opt/apache-doris/be", false)
		var unreadable *UnreadableSettingError
		if !errors.As(err, &unreadable) || settings != nil {
			t.Fatalf("%q: %v, %v", tt.content, settings, err)
		}
		if unreadable.Setting != tt.setting || !slices.Equal(unreadable.Skipped, tt.skipped) {
			t.Errorf("%q: %+v", tt.content, unreadable)
		}
		if strings.Contains(err.Error(), "password") {
			t.Errorf("the error shows a value: %v", err)
		}
	}
}

// The settings of a file that earlier releases could read, and so its hash,
// must not change.
func TestReadableConfigKeepsReadableFiles(t *testing.T) {
	content := "# LD=${LD}\nLOG_DIR = ${DORIS_HOME}/log\nCUR_DATE=`date +%Y`\nJAVA_OPTS=\"-Xmx8g -Dx=$DORIS_HOME ${UNKNOWN}\"\nx=${a\nx=1\n"
	readable, skipped, unread := readableConfig([]byte(content), "/opt/apache-doris/fe")
	if string(readable) != content || skipped != nil || unread {
		t.Errorf("changed a readable file: %q, %v, %t", readable, skipped, unread)
	}
}

// The library decides which lines are valid, so both must split a file alike.
func TestSettingLinesMatchLibrary(t *testing.T) {
	loader := properties.Loader{Encoding: properties.UTF8, DisableExpansion: true}
	pieces := []string{"a", "b", "=", ":", " ", "\t", "\\", "\n", "\r\n", "#", "!", "${a}", "${b}", "${", "}", "\\u0041", "\\u00", "x"}
	random := rand.New(rand.NewSource(1))
	accepted := 0
	for range 20000 {
		var content strings.Builder
		for range 1 + random.Intn(14) {
			content.WriteString(pieces[random.Intn(len(pieces))])
		}
		file := content.String()
		lines := settingLines(file)
		if slices.ContainsFunc(lines, func(line settingLine) bool { return line.key == "" }) {
			continue
		}
		got, readable := map[string]string{}, true
		for _, line := range lines {
			key, value, ok := line.read(&loader)
			got[key], readable = value, readable && ok
		}
		whole, err := loader.LoadBytes([]byte(file))
		if readable != (err == nil) {
			t.Fatalf("%q: every line can be read is %t, but the library returns %v", file, readable, err)
		}
		if err == nil && !reflect.DeepEqual(got, whole.Map()) {
			t.Fatalf("%q: %q, but the library reads %q", file, got, whole.Map())
		}
		if err == nil {
			accepted++
		}
		// Whatever the file has, the parser gets a file that it accepts.
		if _, err := ParseDorisConfig([]byte(file), "/home", false); err != nil {
			t.Fatalf("%q: %v", file, err)
		}
	}
	if accepted < 5000 {
		t.Errorf("only %d files were readable", accepted)
	}
}
