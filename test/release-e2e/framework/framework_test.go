//go:build release_e2e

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

package framework

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestSummarizeFindsTheLongestOutage(t *testing.T) {
	g := NewWithT(t)
	log := strings.Join([]string{
		"1000\t100\twrite\t0\t1700000000001",
		"2000\t100\twrite\t1\tERROR 1105: backend 10012345 is down",
		"3000\t100\twrite\t1\tERROR 1105: backend 10099999 is down",
		"4000\t500\twrite\t0\t1700000000002",
		"5000\t100\twrite\t0\t1700000000003",
		"6000\t100\twrite\t1\ttimeout",
		"1500\t100\tread\t0\t10 45 99",
		"not a request",
	}, "\n")
	stats := summarize(parseRequests(log), time.UnixMilli(0))
	g.Expect(stats["write"].Requests).To(Equal(6))
	g.Expect(stats["write"].Failures).To(Equal(3))
	g.Expect(stats["write"].Outage).To(Equal(3400*time.Millisecond), "from the end of one success to the end of the next")
	g.Expect(stats["write"].OutageStart).To(Equal(time.UnixMilli(1100)), "the end of the last success before it")
	g.Expect(stats["write"].Slowest).To(Equal(500 * time.Millisecond))
	g.Expect(stats["write"].Errors).To(Equal(map[string]int{"ERROR N: backend N is down": 2, "timeout": 1}))
	g.Expect(stats["read"].Failures).To(BeZero())
	g.Expect(stats["read"].Outage).To(BeZero())
	g.Expect(summarize(parseRequests(log), time.UnixMilli(4500))["write"].Requests).To(Equal(2))
	g.Expect(acknowledged(parseRequests(log))).To(HaveLen(3))
}

func TestSummarizeCountsAnOutageThatHasNotEnded(t *testing.T) {
	g := NewWithT(t)
	log := "1000\t100\tread\t0\tok\n2000\t100\tread\t1\tgone\n9000\t1000\tread\t1\tgone"
	g.Expect(summarize(parseRequests(log), time.UnixMilli(0))["read"].Outage).To(Equal(8900 * time.Millisecond))
}

func TestSummarizeCountsAnOutageAtTheBeginning(t *testing.T) {
	g := NewWithT(t)
	log := "1000\t100\tread\t0\tok\n2000\t100\tread\t1\tgone\n3000\t100\tread\t1\tgone\n7000\t200\tread\t0\tok"
	g.Expect(summarize(parseRequests(log), time.UnixMilli(1500))["read"].Outage).To(Equal(5200 * time.Millisecond))
}

func TestSummarizeNamesARequestWithoutAnAnswer(t *testing.T) {
	g := NewWithT(t)
	log := "1000\t100\tread\t0\tok\n2000\t30002\tread\t124\t\n33000\t21300\tread\t0\tok"
	stat := summarize(parseRequests(log), time.UnixMilli(0))["read"]
	g.Expect(stat.Errors).To(Equal(map[string]int{"no answer within 30 seconds": 1}))
	g.Expect(stat.Outage).To(Equal(53200 * time.Millisecond))
	g.Expect(stat.String()).To(ContainSubstring("longest outage 53.2s from " + time.UnixMilli(1100).Format(time.TimeOnly)))
}

func TestUnansweredFindsBlockedOperations(t *testing.T) {
	g := NewWithT(t)
	log := "1000\t100\tread\t0\tok\n1000\t100\twrite\t0\t1700000000001\n2000\t100\tread\t0\tok\n3000\t100\twrite\t1\tgone"
	operations := []string{"read", "write"}
	g.Expect(unanswered(summarize(parseRequests(log), time.UnixMilli(0)), operations)).To(BeEmpty())
	g.Expect(unanswered(summarize(parseRequests(log), time.UnixMilli(1500)), operations)).To(Equal([]string{"write"}), "it only failed")
	g.Expect(unanswered(summarize(parseRequests(log), time.UnixMilli(5000)), operations)).To(Equal(operations), "no request ended")
}

func TestDisturbedFindsFailuresAndLongWaits(t *testing.T) {
	g := NewWithT(t)
	of := func(log string) []string {
		return disturbed(summarize(parseRequests(log), time.UnixMilli(0)), []string{"read"}, time.UnixMilli(22000))
	}
	g.Expect(of("21000\t100\tread\t0\tok")).To(BeEmpty())
	g.Expect(of("20000\t100\tread\t0\tok\n21000\t100\tread\t1\tgone")).To(HaveExactElements(HavePrefix("read: 2 requests, 1 failed")))
	g.Expect(of("1000\t100\tread\t0\tok")).To(HaveExactElements(HaveSuffix("the last one 21s ago")), "the next request hangs")
	g.Expect(of("1000\t20000\tread\t0\tok")).To(HaveExactElements(HavePrefix("read: 1 requests, 0 failed")), "it waited for an old address")
	g.Expect(of("")).To(Equal([]string{"read"}))
}

func TestCompareSnapshots(t *testing.T) {
	g := NewWithT(t)
	before := Snapshot{
		Pods:          map[string]types.UID{"n/a": "1", "n/b": "2", "n/c": "3", "n/d": "4"},
		Restarts:      map[string]int32{"n/a": 0, "n/b": 0, "n/c": 1, "n/d": 0},
		Volumes:       map[string]types.UID{"n/v1": "1", "n/v2": "2"},
		LoadBalancers: map[string]string{"n/s": "old.example"},
	}
	after := Snapshot{
		Pods:          map[string]types.UID{"n/a": "1", "n/b": "9", "n/c": "3", "n/e": "5"},
		Restarts:      map[string]int32{"n/a": 0, "n/b": 0, "n/c": 2, "n/e": 0},
		Volumes:       map[string]types.UID{"n/v1": "1", "n/v2": "8", "n/v3": "3"},
		LoadBalancers: map[string]string{"n/s": "new.example"},
	}
	g.Expect(before.Compare(after)).To(Equal(Changes{
		Added: []string{"n/e"}, Removed: []string{"n/d"}, Replaced: []string{"n/b"}, Restarted: []string{"n/c"},
		Volumes: []string{"n/v2"}, LoadBalancers: []string{"n/s"},
	}))
	g.Expect(before.Compare(before)).To(Equal(Changes{}))
}

func TestParseRows(t *testing.T) {
	g := NewWithT(t)
	g.Expect(parseRows("Host\tAlive\nsmoke-be-0.smoke-be-internal\ttrue\n")).To(Equal([]map[string]string{{"Host": "smoke-be-0.smoke-be-internal", "Alive": "true"}}))
	g.Expect(parseRows("")).To(BeEmpty())
	g.Expect(podOfHost("smoke-be-0.smoke-be-internal.ns.svc.cluster.local")).To(Equal("smoke-be-0"))
}

func TestRenderReportsMissingValues(t *testing.T) {
	g := NewWithT(t)
	f := &Framework{Config: Config{Repository: "example/doris", DorisVersion: "4.1.6", NodePool: "doris"}}
	_, err := f.Render("dcr-small.yaml", map[string]string{"NAME": "a"})
	g.Expect(err).To(MatchError(ContainSubstring("BACKENDS")))
	text, err := f.Render("dcr-small.yaml", map[string]string{"NAME": "a", "NAMESPACE": "b", "BACKENDS": "2"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(text).To(ContainSubstring("image: example/doris:fe-4.1.6"))
	g.Expect(text).To(ContainSubstring(`nodeSelector: {doris-rt/pool: "doris"}`))
}

func TestLoadConfigNamesWhatIsMissing(t *testing.T) {
	g := NewWithT(t)
	for _, name := range []string{"OPERATOR_VERSION", "DORIS_VERSION", "CHARTS_DIR"} {
		t.Setenv(name, "")
		g.Expect(os.Unsetenv(name)).To(Succeed())
	}
	_, err := LoadConfig()
	g.Expect(err).To(MatchError(And(ContainSubstring("OPERATOR_VERSION"), ContainSubstring("DORIS_VERSION"), ContainSubstring("CHARTS_DIR"))))
}

func TestLoadConfigRefusesANameThatNamespacesCannotHave(t *testing.T) {
	g := NewWithT(t)
	for _, name := range []string{"OPERATOR_VERSION", "DORIS_VERSION", "CHARTS_DIR"} {
		t.Setenv(name, "x")
	}
	for name, valid := range map[string]bool{"": true, "spot-hold": true, "C6-CSI": true, "spot_hold": false, "ng1-": false} {
		t.Setenv("RUN", name)
		_, err := LoadConfig()
		if valid {
			g.Expect(err).NotTo(HaveOccurred(), name)
		} else {
			g.Expect(err).To(MatchError(ContainSubstring("RUN is ")), name)
		}
	}
}

func TestSendAgainWhenTheTokenHasEnded(t *testing.T) {
	var got []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, r.Header.Get("Authorization")+" "+string(body))
		if r.Header.Get("Authorization") == "Bearer token-1" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer server.Close()
	// Like "aws eks get-token": every call prints another token, and none says when it ends.
	script := `n=$(($(cat "$0" 2>/dev/null || echo 0) + 1)); echo $n > "$0"
echo '{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential","status":{"token":"token-'$n'"}}'`
	transport, err := transportFor(&rest.Config{Host: server.URL, ExecProvider: &clientcmdapi.ExecConfig{
		APIVersion: "client.authentication.k8s.io/v1", InteractiveMode: clientcmdapi.NeverExecInteractiveMode,
		Command: "sh", Args: []string{"-c", script, filepath.Join(t.TempDir(), "count")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	response, err := (&http.Client{Transport: transport}).Post(server.URL, "text/plain", strings.NewReader("change"))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if want := []string{"Bearer token-1 change", "Bearer token-2 change"}; response.StatusCode != http.StatusOK || !slices.Equal(got, want) {
		t.Errorf("status %d, requests %q, want %q", response.StatusCode, got, want)
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (r roundTripper) RoundTrip(request *http.Request) (*http.Response, error) { return r(request) }

func TestRequestIsSentAgainOnlyIfItDidNotReachTheServer(t *testing.T) {
	connectPause = time.Millisecond
	for message, want := range map[string]int{
		"net/http: TLS handshake timeout":     3,
		"dial tcp 192.0.2.1:443: i/o timeout": 3,
		"http2: client connection lost":       1, // The server may have done it.
		"stream error: stream ID 5; NO_ERROR": 1,
	} {
		var bodies []string
		transport := patient{roundTripper(func(r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			if bodies = append(bodies, string(body)); len(bodies) < 3 {
				return nil, errors.New(message)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})}
		response, err := (&http.Client{Transport: transport}).Post("https://cluster.invalid", "text/plain", strings.NewReader("change"))
		if (err == nil) != (want == 3) || len(bodies) != want || bodies[want-1] != "change" {
			t.Errorf("%s: error %v, sent %q, want it %d times", message, err, bodies, want)
		}
		if err == nil {
			_ = response.Body.Close()
		}
	}
}

func TestKubectlRunsAgainOnlyIfItDidNotReachTheServer(t *testing.T) {
	connectPause = time.Millisecond
	for message, want := range map[string]string{
		"Unable to connect to the server: net/http: TLS handshake timeout": "3",
		"Error from server (NotFound): pods \"load\" not found":            "1",
	} {
		dir := t.TempDir()
		t.Setenv("PATH", dir+":/usr/bin:/bin")
		t.Setenv("MESSAGE", message)
		script := `#!/bin/sh
n=$(($(cat "$0.count" 2>/dev/null || echo 0) + 1)); echo $n > "$0.count"
[ $n -lt 3 ] || { echo done; exit 0; }
echo "$MESSAGE" >&2; exit 1`
		if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		out, err := (&Framework{}).Kubectl(context.Background(), "get", "pods")
		count, _ := os.ReadFile(filepath.Join(dir, "kubectl.count"))
		if got := strings.TrimSpace(string(count)); got != want || (err == nil) != (want == "3") {
			t.Errorf("%s: ran %s times, want %s, output %q, error %v", message, got, want, out, err)
		}
	}
}
