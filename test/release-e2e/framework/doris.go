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
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const clientPod = "client"

// toolsNamespace holds the client Pod of this run.
func (f *Framework) toolsNamespace() string {
	if f.Run == "" {
		return NamespacePrefix + "tools"
	}
	return NamespacePrefix + "tools-" + f.Run
}

// Endpoint is a Doris query address with the account to use. The user defaults
// to root without a password.
type Endpoint struct {
	Host     string
	User     string
	Password string
	// From names the Pod that sends the requests. It defaults to the one of StartClient.
	From string
}

func (e Endpoint) from() string {
	if e.From == "" {
		return clientPod
	}
	return e.From
}

// ClusterEndpoint returns the address of a DorisCluster.
func ClusterEndpoint(namespace, name string) Endpoint {
	return Endpoint{Host: name + "-fe-service." + namespace}
}

// DisaggregatedEndpoint returns the address of a DorisDisaggregatedCluster.
func DisaggregatedEndpoint(namespace, name string) Endpoint {
	return Endpoint{Host: name + "-fe." + namespace}
}

// StartClient runs the Pod that sends all SQL from inside the cluster.
func (f *Framework) StartClient(ctx context.Context) {
	GinkgoHelper()
	f.startClient(ctx, map[string]string{"NAME": clientPod})
}

// StartOutsideClient runs a Pod that the cluster sees like a client on the Internet: it does not resolve the names of
// Services and Pods, and reaches a public load balancer from a public address. It returns the name for Endpoint.From and
// this address.
func (f *Framework) StartOutsideClient(ctx context.Context) (name, address string) {
	GinkgoHelper()
	name = "outside"
	f.startClient(ctx, map[string]string{"NAME": name, "DNS_POLICY": "Default"})
	out, err := f.Kubectl(ctx, "-n", f.toolsNamespace(), "exec", name, "--", "curl", "-fsS", "--max-time", "20", "https://checkip.amazonaws.com")
	Expect(err).NotTo(HaveOccurred())
	address = strings.TrimSpace(out)
	Expect(net.ParseIP(address)).NotTo(BeNil(), "public address of the client")
	return name, address
}

func (f *Framework) startClient(ctx context.Context, vars map[string]string) {
	GinkgoHelper()
	vars["NAMESPACE"] = f.toolsNamespace()
	// The namespace is new. Kubernetes refuses its Pods until the namespace has the default ServiceAccount, which takes a
	// while when the cluster has just started.
	Eventually(ctx, func() error {
		text, err := f.Render("client.yaml", vars)
		if err != nil {
			return StopTrying("the manifest is wrong").Wrap(err)
		}
		return f.Apply(ctx, text)
	}).WithTimeout(2 * time.Minute).WithPolling(poll).Should(Succeed())
	_, err := f.Kubectl(ctx, "-n", f.toolsNamespace(), "wait", "pod/"+vars["NAME"], "--for=condition=Ready", "--timeout=5m")
	Expect(err).NotTo(HaveOccurred())
}

// StopClient deletes the namespace of the client Pod.
func (f *Framework) StopClient(ctx context.Context) {
	GinkgoHelper()
	_, err := f.Kubectl(ctx, "delete", "namespace", f.toolsNamespace(), "--ignore-not-found", "--timeout=5m")
	Expect(err).NotTo(HaveOccurred())
}

// SQL runs statements and returns the rows of the last result by column name.
// The password and the statements go through standard input, so they never show
// up in a process list or in an error.
func (f *Framework) SQL(ctx context.Context, e Endpoint, statements string) ([]map[string]string, error) {
	user := e.User
	if user == "" {
		user = "root"
	}
	const script = `IFS= read -r MYSQL_PWD; export MYSQL_PWD; [ -n "$MYSQL_PWD" ] || unset MYSQL_PWD; exec timeout 120 mysql --connect-timeout=5 --batch -h"$1" -P9030 -u"$2"`
	out, err := Run(ctx, e.Password+"\n"+statements, "kubectl", "-n", f.toolsNamespace(), "exec", "-i", e.from(), "--", "bash", "-c", script, "mysql", e.Host, user)
	if err != nil {
		return nil, err
	}
	return parseRows(out), nil
}

func parseRows(out string) []map[string]string {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	header := strings.Split(lines[0], "\t")
	var rows []map[string]string
	for _, line := range lines[1:] {
		row := make(map[string]string, len(header))
		for i, value := range strings.Split(line, "\t") {
			if i < len(header) {
				row[header[i]] = value
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// MustSQL is SQL for statements that have to work at the first try.
func (f *Framework) MustSQL(ctx context.Context, e Endpoint, statements string) []map[string]string {
	GinkgoHelper()
	rows, err := f.SQL(ctx, e, statements)
	Expect(err).NotTo(HaveOccurred())
	return rows
}

// ExpectRefused checks that nobody can use the accounts without a password.
func (f *Framework) ExpectRefused(ctx context.Context, e Endpoint, users ...string) {
	GinkgoHelper()
	e.Password = ""
	for _, user := range users {
		e.User = user
		_, err := f.SQL(ctx, e, "SELECT 1")
		Expect(err).To(MatchError(ContainSubstring("Access denied")), "%s without a password", user)
	}
}

// Frontend is one row of SHOW FRONTENDS.
type Frontend struct {
	Name     string
	Role     string
	Master   bool
	Alive    bool
	Replayed int64
}

// Frontends returns the FEs that Doris knows, by Pod name.
func (f *Framework) Frontends(ctx context.Context, e Endpoint) ([]Frontend, error) {
	rows, err := f.SQL(ctx, e, "SHOW FRONTENDS")
	var members []Frontend
	for _, row := range rows {
		replayed, _ := strconv.ParseInt(row["ReplayedJournalId"], 10, 64)
		members = append(members, Frontend{Name: podOfHost(row["Host"]), Role: row["Role"], Master: row["IsMaster"] == "true", Alive: row["Alive"] == "true", Replayed: replayed})
	}
	return members, err
}

// Master returns the Pod name of the master FE, or nothing while there is none.
func (f *Framework) Master(ctx context.Context, e Endpoint) (string, error) {
	members, err := f.Frontends(ctx, e)
	for _, member := range members {
		if member.Master && member.Alive {
			return member.Name, nil
		}
	}
	return "", err
}

// Backend is one row of SHOW BACKENDS: a BE, a CN or a node of a compute group.
type Backend struct {
	Name    string
	Alive   bool
	Leaving bool
	Tablets int
}

// Backends returns the nodes that Doris knows, by Pod name.
func (f *Framework) Backends(ctx context.Context, e Endpoint) ([]Backend, error) {
	rows, err := f.SQL(ctx, e, "SHOW BACKENDS")
	var members []Backend
	for _, row := range rows {
		tablets, _ := strconv.Atoi(row["TabletNum"])
		members = append(members, Backend{Name: podOfHost(row["Host"]), Alive: row["Alive"] == "true", Leaving: row["SystemDecommissioned"] == "true", Tablets: tablets})
	}
	return members, err
}

func podOfHost(host string) string {
	name, _, _ := strings.Cut(host, ".")
	return name
}

// RetireBackend has Doris move the data of a BE to the other ones, and waits
// until Doris has removed this BE. An administrator does this before the cluster
// gets smaller, because the Operator does not move data.
func (f *Framework) RetireBackend(ctx context.Context, e Endpoint, pod string, timeout time.Duration) {
	GinkgoHelper()
	var address string
	for _, row := range f.Query(ctx, e, "SHOW BACKENDS") {
		if podOfHost(row["Host"]) == pod {
			address = row["Host"] + ":" + row["HeartbeatPort"]
		}
	}
	Expect(address).NotTo(BeEmpty(), "%s in SHOW BACKENDS", pod)
	f.MustSQL(ctx, e, fmt.Sprintf(`ALTER SYSTEM DECOMMISSION BACKEND "%s"`, address))
	Eventually(ctx, func() ([]Backend, error) { return f.Backends(ctx, e) }).
		WithTimeout(timeout).WithPolling(poll).ShouldNot(ContainElement(HaveField("Name", pod)), "Doris has moved the data of %s", pod)
}

// JVM asks the Java process of a running FE with jinfo, for example for its -flags.
func (f *Framework) JVM(ctx context.Context, namespace, pod, question string) string {
	GinkgoHelper()
	out, err := f.Exec(ctx, namespace, pod, "fe", `"$JAVA_HOME/bin/jinfo" `+question+` "$(ps -eo pid,args | awk '/[D]orisFE/ {print $1; exit}')" 2> /dev/null`)
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(out)
}

// HeapLimit returns the largest heap of a running FE in bytes.
func (f *Framework) HeapLimit(ctx context.Context, namespace, pod string) int64 {
	GinkgoHelper()
	out := f.JVM(ctx, namespace, pod, "-flag MaxHeapSize")
	_, value, _ := strings.Cut(out, "=")
	bytes, err := strconv.ParseInt(value, 10, 64)
	Expect(err).NotTo(HaveOccurred(), out)
	return bytes
}

// population counts the members of a cluster: those that serve, and those that
// Doris has registered.
type population struct {
	aliveFrontends, frontends, aliveBackends, backends int
}

func (p population) String() string {
	return fmt.Sprintf("%d of %d FEs and %d of %d nodes", p.aliveFrontends, p.frontends, p.aliveBackends, p.backends)
}

func (f *Framework) alive(ctx context.Context, e Endpoint) (population, error) {
	var p population
	frontends, err := f.Frontends(ctx, e)
	if err != nil {
		return p, err
	}
	backends, err := f.Backends(ctx, e)
	p.frontends, p.backends = len(frontends), len(backends)
	for _, member := range frontends {
		if member.Alive {
			p.aliveFrontends++
		}
	}
	for _, member := range backends {
		if member.Alive && !member.Leaving {
			p.aliveBackends++
		}
	}
	return p, err
}

// WaitMembers waits until Doris has exactly these numbers of FEs and of other
// nodes, all of them alive and none leaving.
func (f *Framework) WaitMembers(ctx context.Context, e Endpoint, frontends, backends int, timeout time.Duration) {
	GinkgoHelper()
	Eventually(ctx, func() (string, error) {
		have, err := f.alive(ctx, e)
		return have.String(), err
	}).WithTimeout(timeout).WithPolling(poll).Should(Equal(population{frontends, frontends, backends, backends}.String()), "members of %s", e.Host)
}

// ExpectStoresData shows that Doris uses a node that joined: a table that is
// created afterwards has tablets on it. Doris moves the tablets of older tables
// only if the disks are filled differently, which can take long.
func (f *Framework) ExpectStoresData(ctx context.Context, e Endpoint, pod string, t Tables) {
	GinkgoHelper()
	tablets := func() (int, error) {
		members, err := f.Backends(ctx, e)
		for _, member := range members {
			if member.Name == pod {
				return member.Tablets, nil
			}
		}
		return 0, err
	}
	before, err := tablets()
	Expect(err).NotTo(HaveOccurred())
	f.MustSQL(ctx, e, fmt.Sprintf(`%s
DROP TABLE IF EXISTS rt.joined FORCE;
CREATE TABLE rt.joined (k BIGINT) DUPLICATE KEY(k) DISTRIBUTED BY HASH(k) BUCKETS 24 %s;
INSERT INTO rt.joined SELECT number FROM numbers('number'='10000');`, t.Session, t.properties()))
	Eventually(ctx, tablets).WithTimeout(time.Minute).WithPolling(poll).Should(BeNumerically(">", before), "tablets on %s", pod)
	Expect(f.MustSQL(ctx, e, t.Session+"\nSELECT COUNT(*) AS n FROM rt.joined")).To(HaveExactElements(HaveKeyWithValue("n", "10000")))
	f.MustSQL(ctx, e, "DROP TABLE rt.joined FORCE;")
}

// Tables says how Seed creates its tables.
type Tables struct {
	// Rows of the table that never changes.
	Rows int
	// Replicas of each tablet. Zero is for a cluster with separate storage.
	Replicas int
	// Session runs before each statement, for example to select a compute group.
	Session string
}

func (t Tables) properties() string {
	if t.Replicas == 0 {
		return ""
	}
	return fmt.Sprintf("PROPERTIES('replication_num'='%d')", t.Replicas)
}

// Seed creates rt.fixed, whose content never changes, and rt.written and
// rt.balanced for the writes of a load. It replaces the tables of an earlier run.
func (f *Framework) Seed(ctx context.Context, e Endpoint, t Tables) {
	GinkgoHelper()
	statements := t.Session + "\nCREATE DATABASE IF NOT EXISTS rt;\n"
	for _, table := range []string{"fixed (k BIGINT, v VARCHAR(64))", "written (k BIGINT, t DATETIME)", "balanced (k BIGINT, t DATETIME)"} {
		name, _, _ := strings.Cut(table, " ")
		statements += fmt.Sprintf("DROP TABLE IF EXISTS rt.%s FORCE;\nCREATE TABLE rt.%s DUPLICATE KEY(k) DISTRIBUTED BY HASH(k) BUCKETS 6 %s;\n", name, table, t.properties())
	}
	statements += fmt.Sprintf("INSERT INTO rt.fixed SELECT number, md5(CAST(number AS STRING)) FROM numbers('number'='%d');", t.Rows)
	// A BE that has just started is alive before FE knows its disks, and FE
	// creates no tablet on it until then.
	Eventually(ctx, func() error {
		_, err := f.SQL(ctx, e, statements)
		return err
	}).WithTimeout(2 * time.Minute).WithPolling(poll).Should(Succeed())
}

// Query repeats a statement that only reads until it gets an answer. A node that
// has just come back with another address can refuse the first queries. The loads
// measure that, and here only the answer counts.
func (f *Framework) Query(ctx context.Context, e Endpoint, statement string) (rows []map[string]string) {
	GinkgoHelper()
	Eventually(ctx, func() (err error) {
		rows, err = f.SQL(ctx, e, statement)
		return err
	}).WithTimeout(2 * time.Minute).WithPolling(poll).Should(Succeed())
	return rows
}

// Checksum returns the row count, the sum of the keys and a hash of the content
// of rt.fixed. It has to stay the same whatever happens to the cluster.
func (f *Framework) Checksum(ctx context.Context, e Endpoint, session string) string {
	GinkgoHelper()
	rows := f.Query(ctx, e, session+"\nSET enable_sql_cache=false;\nSELECT COUNT(*) AS n, SUM(k) AS s, GROUP_BIT_XOR(xxhash_64(v)) AS h FROM rt.fixed;")
	Expect(rows).To(HaveLen(1))
	return rows[0]["n"] + " " + rows[0]["s"] + " " + rows[0]["h"]
}

// StreamLoad sends generated rows to an FE or a BE over HTTP and returns the
// answer. An FE redirects to a BE, so that address has to be reachable too.
func (f *Framework) StreamLoad(ctx context.Context, e Endpoint, address, database, table string, rows int) (string, error) {
	user := e.User
	if user == "" {
		user = "root"
	}
	const script = `IFS= read -r password; seq 1 "$4" | sed 's/$/,x/' > /tmp/rows.csv
printf 'user = "%s:%s"\n' "$1" "$password" | curl -sS --max-time 60 --location-trusted -K - -H 'Expect: 100-continue' -H 'column_separator:,' -T /tmp/rows.csv "http://$2/api/$3/_stream_load"`
	return Run(ctx, e.Password+"\n", "kubectl", "-n", f.toolsNamespace(), "exec", "-i", e.from(), "--", "bash", "-c", script, "load", user, address, database+"/"+table, strconv.Itoa(rows))
}
