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
	"bufio"
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/apache/doris-operator/test/release-e2e/manifests"
)

// loadLabel marks the Pods of a load, so that other checks skip them.
const loadLabel = "release-e2e/load"

// Load is a Pod that reads and writes until the test stops it.
type Load struct {
	f          *Framework
	namespace  string
	name       string
	endpoint   Endpoint
	session    string
	table      string
	started    time.Time
	operations []string // the short ones: read and write
}

// LoadOptions says what a load does.
type LoadOptions struct {
	// Host to connect to. It defaults to the host of the endpoint; set it to
	// send the load through a load balancer.
	Host string
	// Session runs before each statement.
	Session string
	// Table that the load writes to. It defaults to rt.written.
	Table string
	// ReadOnly leaves out the writes.
	ReadOnly bool
	// LongQuery also keeps one query running that takes this long.
	LongQuery time.Duration
}

// StartLoad starts a load and waits until it got its first answers.
func (f *Framework) StartLoad(ctx context.Context, namespace, name string, e Endpoint, o LoadOptions) *Load {
	GinkgoHelper()
	load := &Load{f: f, namespace: namespace, name: name, endpoint: e, session: o.Session, table: o.Table, started: time.Now()}
	if load.table == "" {
		load.table = "rt.written"
	}
	host := o.Host
	if host == "" {
		host = e.Host
	}
	operations := []string{"read rt.fixed"}
	load.operations = []string{"read"}
	if !o.ReadOnly {
		operations = append(operations, "write "+load.table)
		load.operations = append(load.operations, "write")
	}
	if o.LongQuery > 0 {
		operations = append(operations, fmt.Sprintf("long %d", int(o.LongQuery.Seconds())))
	}
	script, err := manifests.Files.ReadFile("load.sh")
	Expect(err).NotTo(HaveOccurred())
	f.ApplyManifest(ctx, "load.yaml", map[string]string{
		"NAMESPACE": namespace, "NAME": name, "HOST": host, "SESSION": o.Session, "OPERATIONS": strings.Join(operations, ";"),
		"SCRIPT": strings.ReplaceAll(strings.TrimSpace(string(script)), "\n", "\n    "),
	})
	Eventually(ctx, func() (int, error) {
		stats, err := load.Stats(ctx, load.started)
		return stats["read"].Requests - stats["read"].Failures, err
	}).WithTimeout(3*time.Minute).WithPolling(poll).Should(BeNumerically(">", 0), "answers for the load %s", name)
	return load
}

type request struct {
	start     time.Time
	end       time.Time
	operation string
	ok        bool
	output    string
}

// Stat sums up one operation of a load.
type Stat struct {
	Requests int
	Failures int
	// Outage is the longest time from one success to the next with failures in between.
	Outage time.Duration
	// OutageStart is when that time began. It helps to find out what happened then.
	OutageStart time.Time
	// Slowest is the longest time that a successful request took. A client notices it like an outage.
	Slowest time.Duration
	// LastSuccess is when the last successful request ended.
	LastSuccess time.Time
	// Errors counts the failures by message.
	Errors map[string]int
}

func (s Stat) String() string {
	outage := s.Outage.Round(100 * time.Millisecond).String()
	if s.Outage > 0 {
		outage += " from " + s.OutageStart.Format(time.TimeOnly)
	}
	text := fmt.Sprintf("%d requests, %d failed, longest outage %s, slowest success %s", s.Requests, s.Failures,
		outage, s.Slowest.Round(100*time.Millisecond))
	messages := make([]string, 0, len(s.Errors))
	for message := range s.Errors {
		messages = append(messages, message)
	}
	sort.Strings(messages)
	for _, message := range messages {
		text += fmt.Sprintf("\n  %d times %s", s.Errors[message], message)
	}
	return text
}

func parseRequests(log string) []request {
	var requests []request
	lines := bufio.NewScanner(strings.NewReader(log))
	for lines.Scan() {
		fields := strings.SplitN(lines.Text(), "\t", 5)
		if len(fields) < 5 {
			continue
		}
		start, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			continue
		}
		took, _ := strconv.ParseInt(fields[1], 10, 64)
		output := fields[4]
		if fields[3] == "124" && strings.TrimSpace(output) == "" { // the exit code of timeout in load.sh
			output = fmt.Sprintf("no answer within %d seconds", took/1000)
		}
		requests = append(requests, request{start: time.UnixMilli(start), end: time.UnixMilli(start + took), operation: fields[2], ok: fields[3] == "0", output: output})
	}
	sort.SliceStable(requests, func(i, j int) bool { return requests[i].start.Before(requests[j].start) })
	return requests
}

var digits = regexp.MustCompile(`\d{3,}`)

func summarize(requests []request, since time.Time) map[string]Stat {
	stats := map[string]Stat{}
	lastSuccess, failing := map[string]time.Time{}, map[string]bool{}
	outage := func(operation string, end time.Time) {
		stat := stats[operation]
		if last, ok := lastSuccess[operation]; ok && failing[operation] && end.Sub(last) > stat.Outage {
			stat.Outage, stat.OutageStart = end.Sub(last), last
			stats[operation] = stat
		}
	}
	latest := map[string]time.Time{}
	for _, r := range requests {
		if r.start.Before(since) {
			continue
		}
		stat := stats[r.operation]
		if stat.Errors == nil {
			stat.Errors = map[string]int{}
		}
		stat.Requests++
		if !r.ok {
			stat.Failures++
			message := digits.ReplaceAllString(r.output, "N")
			stat.Errors[message[:min(len(message), 160)]]++
		} else {
			stat.Slowest, stat.LastSuccess = max(stat.Slowest, r.end.Sub(r.start)), r.end
		}
		stats[r.operation] = stat
		latest[r.operation] = r.end
		if r.ok {
			outage(r.operation, r.end)
			lastSuccess[r.operation], failing[r.operation] = r.end, false
		} else {
			if _, ok := lastSuccess[r.operation]; !ok {
				lastSuccess[r.operation] = r.start // the period begins with an outage
			}
			failing[r.operation] = true
		}
	}
	for operation, end := range latest {
		outage(operation, end)
	}
	return stats
}

func (l *Load) log(ctx context.Context) (string, error) {
	return l.f.Kubectl(ctx, "-n", l.namespace, "logs", l.name, "--tail=-1")
}

// Stats sums up what happened since a point in time, by operation: read, write
// and long.
func (l *Load) Stats(ctx context.Context, since time.Time) (map[string]Stat, error) {
	log, err := l.log(ctx)
	return summarize(parseRequests(log), since), err
}

// Report writes the statistics since a point in time to the test report.
func (l *Load) Report(ctx context.Context, step string, since time.Time) map[string]Stat {
	GinkgoHelper()
	stats, err := l.Stats(ctx, since)
	Expect(err).NotTo(HaveOccurred())
	for operation, stat := range stats {
		AddReportEntry(fmt.Sprintf("%s: %s of %s", step, operation, l.name), stat)
	}
	return stats
}

// WaitAnswers waits until a read and a write that began after a point in time
// worked. A request gets into the log when it ends, so a period in which all of
// them were blocked looks like a period without failures.
func (l *Load) WaitAnswers(ctx context.Context, since time.Time) {
	GinkgoHelper()
	Eventually(ctx, func() ([]string, error) {
		stats, err := l.Stats(ctx, since)
		return unanswered(stats, l.operations), err
	}).WithTimeout(4*time.Minute).WithPolling(poll).Should(BeEmpty(), "operations of %s without an answer", l.name)
}

func unanswered(stats map[string]Stat, operations []string) []string {
	var missing []string
	for _, operation := range operations {
		if stat := stats[operation]; stat.Requests == stat.Failures {
			missing = append(missing, operation)
		}
	}
	return missing
}

// slowRequest is how long a request may take while nothing is wrong.
const slowRequest = 5 * time.Second

// WaitCalm waits until reads and writes worked for more than a minute, without a
// failure and without a long wait. FE and BE keep the address of a BE for up to a
// minute, so a BE that was replaced disturbs requests after it is ready. A test of
// something else must not count them.
func (l *Load) WaitCalm(ctx context.Context) {
	GinkgoHelper()
	const period = 70 * time.Second
	Eventually(ctx, func() ([]string, error) {
		now := time.Now()
		if age := now.Sub(l.started); age < period {
			return []string{fmt.Sprintf("the load runs for only %s", age.Round(time.Second))}, nil
		}
		stats, err := l.Stats(ctx, now.Add(-period))
		return disturbed(stats, l.operations, now), err
	}).WithTimeout(5*time.Minute).WithPolling(poll).Should(BeEmpty(), "disturbed operations of %s", l.name)
}

func disturbed(stats map[string]Stat, operations []string, now time.Time) []string {
	found := unanswered(stats, operations)
	for _, operation := range operations {
		stat := stats[operation]
		if stat.Requests == stat.Failures {
			continue // unanswered has found it
		}
		// A request gets into the log when it ends, so one that hangs shows as silence. The clocks may differ a little.
		silence := now.Sub(stat.LastSuccess)
		if stat.Failures > 0 || stat.Slowest > slowRequest || silence > 2*slowRequest {
			found = append(found, fmt.Sprintf("%s: %s, the last one %s ago", operation, stat, silence.Round(time.Second)))
		}
	}
	return found
}

// ExpectNoFailures checks that every request since a point in time worked, and
// that there was at least one of each kind.
func (l *Load) ExpectNoFailures(ctx context.Context, step string, since time.Time) {
	GinkgoHelper()
	l.WaitAnswers(ctx, since)
	for operation, stat := range l.Report(ctx, step, since) {
		Expect(stat.Failures).To(BeZero(), "%s of %s during %s: %s", operation, l.name, step, stat)
	}
}

var key = regexp.MustCompile(`\b\d{13}\b`)

func acknowledged(requests []request) map[string]bool {
	keys := map[string]bool{}
	for _, r := range requests {
		if r.operation == "write" && r.ok {
			if k := key.FindString(r.output); k != "" {
				keys[k] = true
			}
		}
	}
	return keys
}

// ExpectNoLostWrites checks that every write that Doris confirmed is in the table.
func (l *Load) ExpectNoLostWrites(ctx context.Context) {
	GinkgoHelper()
	var confirmed, stored map[string]bool
	Eventually(ctx, func() error {
		log, err := l.log(ctx) // Before the table, or writes that end in between seem to be lost.
		if err != nil {
			return err
		}
		confirmed = acknowledged(parseRequests(log))
		stored, err = l.stored(ctx)
		return err
	}).WithTimeout(3*time.Minute).WithPolling(poll).Should(Succeed(), "log of %s and keys of %s", l.name, l.table)
	Expect(confirmed).NotTo(BeEmpty(), "writes that Doris confirmed")
	var lost []string
	for k := range confirmed {
		if !stored[k] {
			lost = append(lost, k)
		}
	}
	Expect(lost).To(BeEmpty(), "confirmed writes that are not in %s", l.table)
}

// stored reads the keys of the table in pages. kubectl exec can lose the end of an answer of more than about 30 KB, and not
// always with an error, so the number of keys is checked too. The load may still be writing.
func (l *Load) stored(ctx context.Context) (map[string]bool, error) {
	const page = 1000
	rows, err := l.f.SQL(ctx, l.endpoint, l.session+"\nSELECT COUNT(DISTINCT k) AS n FROM "+l.table+";")
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, fmt.Errorf("the number of keys has %d rows", len(rows))
	}
	wanted, err := strconv.Atoi(rows[0]["n"])
	if err != nil {
		return nil, err
	}
	keys, last := map[string]bool{}, "0"
	for {
		rows, err = l.f.SQL(ctx, l.endpoint, fmt.Sprintf("%s\nSELECT k FROM %s WHERE k > %s ORDER BY k LIMIT %d;", l.session, l.table, last, page))
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			last = row["k"]
			keys[last] = true
		}
		if len(rows) < page {
			break
		}
	}
	if len(keys) < wanted {
		return nil, fmt.Errorf("read %d of %d keys", len(keys), wanted)
	}
	return keys, nil
}

// Stop checks the writes and deletes the Pod. It does nothing for a load that
// was never started, because the setup of the tests failed.
func (l *Load) Stop(ctx context.Context) {
	GinkgoHelper()
	if l == nil {
		return
	}
	l.ExpectNoLostWrites(ctx)
	_, err := l.f.Kubectl(ctx, "-n", l.namespace, "delete", "pod", l.name, "--timeout=1m")
	Expect(err).NotTo(HaveOccurred())
}

func hasTagPrefix(image, prefix string) bool {
	return strings.HasPrefix(image[strings.LastIndex(image, ":")+1:], prefix)
}
