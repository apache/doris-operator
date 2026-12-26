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
	"fmt"
	"slices"
	"strings"

	"github.com/magiconair/properties"
)

// The properties library rejects a whole file because of a single line, such as
// LD_LIBRARY_PATH=${LD_LIBRARY_PATH}:/lib, which Doris accepts. Earlier releases
// took such a file as empty and used default ports and directories. The
// functions here read the rest of it instead.

// operatorSettings are the settings that decide what the Operator writes and
// where it connects. It must not guess them if it cannot read them.
var operatorSettings = map[string]bool{
	HTTP_PORT: true, RPC_PORT: true, QUERY_PORT: true, EDIT_LOG_PORT: true, ARROW_FLIGHT_SQL_PORT: true,
	BE_PORT: true, WEBSERVER_PORT: true, HEARTBEAT_SERVICE_PORT: true, BRPC_PORT: true,
	BROKER_IPC_PORT: true, BRPC_LISTEN_PORT: true, DefaultMsTokenKey: true, ENABLE_FQDN: true, BE_NODE_ROLE: true,
	GRACE_SHUTDOWN_WAIT_SECONDS: true, GRACE_SHUTDOWN_POST_DELAY_SECONDS: true,
	ENABLE_TLS_KEY: true, TLS_CERTIFICATE_PATH_KEY: true, TLS_PRIVATE_KEY_PATH_KEY: true, TLS_CA_CERTIFICATE_PATH_KEY: true,
	"meta_dir": true, "storage_root_path": true, "file_cache_path": true, "sys_log_dir": true,
	"custom_config_dir": true, "custom_conf_path": true, "kerberos_krb5_conf_path": true,
	"cloud_unique_id": true, "cloud_cluster_check_interval_second": true,
}

// maxReferences is the depth of references that the properties library accepts.
const maxReferences = 64

// skippedSetting is a setting whose value cannot be read. The value can hold a
// secret, so only the name may be shown.
type skippedSetting struct {
	name, key, value string
}

// UnreadableSettingError names a setting that the Operator needs and cannot read.
type UnreadableSettingError struct {
	Setting string
	// Skipped names all settings of the file that cannot be read, because the
	// needed one can refer to another one.
	Skipped []string
}

func (e *UnreadableSettingError) Error() string {
	return fmt.Sprintf("the Operator needs %s and cannot read it. Check %s for %s", e.Setting, strings.Join(e.Skipped, ", "), UnreadableHint)
}

// UnreadableHint tells what makes settings unreadable.
const UnreadableHint = `"${" without "}", a circular reference, a wrong "\" escape or a missing name`

// SkippedSettings names the settings of a configuration file that the Operator
// leaves out because it cannot read them. It also reports whether earlier
// releases could not read the file and took it as empty.
func SkippedSettings(content, dorisHome string) (names []string, unread bool) {
	_, skipped, unread := readableConfig([]byte(content), dorisHome)
	return skippedNames(skipped), unread
}

func skippedNames(skipped []skippedSetting) []string {
	var names []string
	for _, setting := range skipped {
		names = append(names, setting.name)
	}
	return names
}

// readableConfig returns a configuration file without the settings that cannot
// be read. A file that the properties library accepts stays as it is. In any
// other one, ${NAME} in the value of NAME is its previous value in the file, as
// in a shell, and empty without one, because the Operator does not know the
// environment of the container.
func readableConfig(content []byte, dorisHome string) (readable []byte, skipped []skippedSetting, unread bool) {
	lines := settingLines(string(content))
	// The library leaks a goroutine if a line has no key.
	if !slices.ContainsFunc(lines, func(line settingLine) bool { return line.key == "" }) {
		strict := properties.Loader{Encoding: properties.UTF8}
		if _, err := strict.LoadBytes(append([]byte("DORIS_HOME="+dorisHome+"\n"), content...)); err == nil {
			return content, nil, false
		}
	}

	// The last definition of a setting counts, whether it can be read or not.
	loader := properties.Loader{Encoding: properties.UTF8, DisableExpansion: true}
	values, broken := map[string]string{}, map[string]string{}
	var order []string
	for _, line := range lines {
		key, value, ok := line.read(&loader)
		if self := "${" + key + "}"; ok && strings.Contains(value, self) {
			previous, defined := values[key]
			if !defined && key == "DORIS_HOME" {
				previous = dorisHome
			}
			if _, unreadable := broken[key]; unreadable || operatorSettings[strings.ToLower(key)] {
				ok = false
			} else {
				value = strings.ReplaceAll(value, self, previous)
			}
		}
		delete(values, key)
		delete(broken, key)
		if ok {
			values[key] = value
		} else {
			broken[key] = value
		}
		order = append(slices.DeleteFunc(order, func(other string) bool { return other == key }), key)
	}

	var out strings.Builder
	for _, key := range order {
		if resolves(key, values, broken, nil) {
			_, _ = escapeSetting.WriteString(&out, key)
			out.WriteByte('=')
			_, _ = escapeSetting.WriteString(&out, values[key])
			out.WriteByte('\n')
			continue
		}
		setting := skippedSetting{name: key, key: key, value: values[key] + broken[key]}
		if strings.HasPrefix(key, unnamed) {
			setting.name, setting.key = strings.TrimPrefix(key, unnamed), ""
		}
		skipped = append(skipped, setting)
	}
	return []byte(out.String()), skipped, true
}

// escapeSetting keeps keys and values as they are when the file is read again.
// The library itself does not escape every character of a key.
var escapeSetting = strings.NewReplacer(`\`, `\\`, "\n", `\n`, "\r", `\r`, "\t", `\t`, "\f", `\f`,
	" ", `\ `, ":", `\:`, "=", `\=`, "#", `\#`, "!", `\!`)

// resolves reports whether the references in a value lead to values that can be
// read. A name that the file does not define comes from the environment.
func resolves(key string, values, broken map[string]string, path []string) bool {
	if _, unreadable := broken[key]; unreadable || slices.Contains(path, key) || len(path) >= maxReferences {
		return false
	}
	rest := values[key]
	for {
		_, after, found := strings.Cut(rest, "${")
		if !found {
			return true
		}
		name, next, closed := strings.Cut(after, "}")
		if !closed || !resolves(name, values, broken, append(path, key)) {
			return false
		}
		rest = next
	}
}

// settingLine is a line of a configuration file that is neither blank nor a
// comment. A backslash at its end joins it with the next one.
type settingLine struct {
	number    int
	key, text string
}

// unnamed starts the name of a line without a usable key. No key can contain it.
const unnamed = "\n"

// read returns the key and the value without expanding references, or the text
// after the key if the library cannot read the line.
func (l settingLine) read(loader *properties.Loader) (key, value string, ok bool) {
	if l.key != "" {
		if setting, err := loader.LoadBytes([]byte(l.text)); err == nil && setting.Len() == 1 {
			key = setting.Keys()[0]
			value, _ = setting.Get(key)
			return key, value, true
		}
	}
	key, value = l.key, strings.TrimSpace(strings.TrimLeft(l.text[len(l.key):], " \f\t:="))
	if key == "" || strings.Contains(key, `\`) {
		key = fmt.Sprintf("%sline %d", unnamed, l.number)
	}
	return key, value, false
}

// settingLines splits a configuration file like the properties library.
func settingLines(content string) []settingLine {
	var lines []settingLine
	for start := 0; start < len(content); {
		text := strings.TrimLeft(content[start:], " \f\t\r\n")
		start = len(content) - len(text)
		comment := strings.HasPrefix(text, "#") || strings.HasPrefix(text, "!")
		key, end, escaped := len(text), len(text), false
		for i, r := range text {
			if !escaped && i < key && strings.ContainsRune(" \f\t\r\n:=", r) {
				key = i
			}
			if !escaped && (r == '\r' || r == '\n') {
				end = i
				break
			}
			escaped = r == '\\' && !escaped && !comment
		}
		if !comment && end > 0 {
			lines = append(lines, settingLine{number: 1 + strings.Count(content[:start], "\n"), key: text[:key], text: text[:end]})
		}
		start += end
	}
	return lines
}
