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

package computegroups

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	dv1 "github.com/apache/doris-operator/api/disaggregated/v1"
	sc "github.com/apache/doris-operator/pkg/controller/sub_controller"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
)

// fakeStopBEScript stands in for stop_be.sh. FAKE_MODE=fail exits like
// stop_be.sh does when the BE is not running, FAKE_MODE=fast finishes at once,
// and the default waits for a release file like a drain in progress.
const fakeStopBEScript = `#!/bin/sh
dir=$(dirname "$0")
echo $$ >"$dir/fake.pid"
if [ "$1" != "--grace" ]; then echo "unexpected arguments: $*"; exit 3; fi
case "$FAKE_MODE" in
fail) echo "ERROR: be process with PID 42 does not exist"; exit 1 ;;
fast) : >"$dir/started"; echo "stop doris_be and remove PID file"; exit 0 ;;
esac
: >"$dir/started"
echo "Waiting for be process with PID 42 to terminate"
i=0
while [ ! -f "$dir/release" ] && [ "$i" -lt 300 ]; do
	sleep 0.1
	i=$((i+1))
done
: >"$dir/done"
`

type drainScriptResult struct {
	exitCode int
	output   string
	elapsed  time.Duration
}

// runStartBEGraceScript runs the drain trigger script with an early-exit
// window of the given seconds against the fake stop_be.sh, and fails the test
// if the script keeps its output pipe open.
func runStartBEGraceScript(t *testing.T, dir, outputPath, mode string, window int) drainScriptResult {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the drain trigger script runs in the Linux BE container")
	}
	command := filepath.Join(dir, "stop_be.sh")
	if err := os.WriteFile(command, []byte(fakeStopBEScript), 0o755); err != nil {
		t.Fatalf("write fake stop_be.sh: %v", err)
	}
	t.Cleanup(func() {
		// Stop the fake drain if an assertion failed before releasing it.
		_ = os.WriteFile(filepath.Join(dir, "release"), nil, 0o644)
		if raw, err := os.ReadFile(filepath.Join(dir, "fake.pid")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				if p, err := os.FindProcess(pid); err == nil {
					_ = p.Kill()
				}
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", startBEGraceScript(command, outputPath, window))
	cmd.Env = append(os.Environ(), "FAKE_MODE="+mode)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	// The exec stream of a real Pod stays open while any process holds it.
	cmd.WaitDelay = 3 * time.Second
	start := time.Now()
	err := cmd.Run()
	elapsed := time.Since(start)
	if errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("the background stop_be.sh kept the output of the trigger script open")
	}
	exitCode := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exitCode = exitErr.ExitCode()
	} else if err != nil {
		t.Fatalf("run the drain trigger script: %v", err)
	}
	return drainScriptResult{exitCode: exitCode, output: out.String(), elapsed: elapsed}
}

// earlyExitWindows are the early-exit windows that a test tries in turn. The
// script judges stop_be.sh when the window ends. On a busy machine, such as
// while go test runs all packages, the background shell may not have run by
// then; such a run says nothing about the script, so the test tries again
// with a longer window. A script that never does what ran checks fails with
// every window.
var earlyExitWindows = []int{1, 3, 10}

// runStartBEGraceScriptUntil runs the script in a new directory for each
// window until ran accepts the result, and returns the last run.
func runStartBEGraceScriptUntil(t *testing.T, mode string, ran func(drainScriptResult) bool) (dir string, res drainScriptResult, window int) {
	t.Helper()
	for _, window = range earlyExitWindows {
		dir = t.TempDir()
		res = runStartBEGraceScript(t, dir, filepath.Join(dir, "stop_be.out"), mode, window)
		if ran(res) {
			break
		}
		t.Logf("the fake stop_be.sh had not run within %ds: exit code %d, output %q", window, res.exitCode, res.output)
	}
	return dir, res, window
}

func waitForFile(t *testing.T, path string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func TestStartBEGraceScriptReturnsWhileDrainContinues(t *testing.T) {
	dir, res, window := runStartBEGraceScriptUntil(t, "wait", func(res drainScriptResult) bool {
		return strings.Contains(res.output, "Waiting for be process")
	})

	if res.exitCode != 0 {
		t.Fatalf("expected exit code 0 while the drain runs, got %d, output %q", res.exitCode, res.output)
	}
	if res.elapsed > time.Duration(window+5)*time.Second {
		t.Fatalf("expected the script to return without waiting for the drain, took %s", res.elapsed)
	}
	if !strings.Contains(res.output, "Waiting for be process") {
		t.Fatalf("expected the stop_be.sh output so far, got %q", res.output)
	}
	if _, err := os.Stat(filepath.Join(dir, "done")); err == nil {
		t.Fatal("the fake drain finished before it was released")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "fake.pid"))
	if err != nil {
		t.Fatalf("read fake stop_be.sh pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse fake stop_be.sh pid %q: %v", raw, err)
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("find fake stop_be.sh: %v", err)
	}
	if err := p.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("expected stop_be.sh to keep running after the script returned: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o644); err != nil {
		t.Fatalf("release the fake drain: %v", err)
	}
	if !waitForFile(t, filepath.Join(dir, "done"), 10*time.Second) {
		t.Fatal("the background stop_be.sh did not finish the drain")
	}
}

func TestStartBEGraceScriptReportsEarlyFailure(t *testing.T) {
	_, res, _ := runStartBEGraceScriptUntil(t, "fail", func(res drainScriptResult) bool { return res.exitCode != 0 })

	if res.exitCode != 1 {
		t.Fatalf("expected the exit code of stop_be.sh, got %d, output %q", res.exitCode, res.output)
	}
	if !strings.Contains(res.output, "ERROR: be process with PID 42 does not exist") {
		t.Fatalf("expected the stop_be.sh error in the output, got %q", res.output)
	}
}

func TestStartBEGraceScriptRunsWithoutOutputDirectory(t *testing.T) {
	dir := t.TempDir()
	// Pods created before the graceful runtime volume existed lack the directory.
	res := runStartBEGraceScript(t, dir, filepath.Join(dir, "missing", "stop_be.out"), "fast", earlyExitWindows[0])

	if res.exitCode != 0 {
		t.Fatalf("expected exit code 0, got %d, output %q", res.exitCode, res.output)
	}
	// On a busy machine stop_be.sh can start after the window.
	if !waitForFile(t, filepath.Join(dir, "started"), 10*time.Second) {
		t.Fatal("expected stop_be.sh to run without the output directory")
	}
}

type recordedExec struct {
	command []string
	timeout time.Duration
}

func stubExecInPod(t *testing.T, drainStdout string, drainErr error) *[]recordedExec {
	t.Helper()
	calls := &[]recordedExec{}
	oldExecInPod := sc.ExecInPod
	t.Cleanup(func() { sc.ExecInPod = oldExecInPod })
	sc.ExecInPod = func(_ context.Context, _ *rest.Config, _, _, _ string, command []string, timeout time.Duration) (string, string, error) {
		*calls = append(*calls, recordedExec{command: command, timeout: timeout})
		if len(*calls) == 1 {
			return "", "", nil
		}
		return drainStdout, "", drainErr
	}
	return calls
}

func drainEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case e := <-recorder.Events:
			events = append(events, e)
		default:
			return events
		}
	}
}

func TestTriggerDrainStartsStopBEInBackground(t *testing.T) {
	dcgs, cluster, _, _, _, _ := newGracefulScaleDownTestObjects(t)
	recorder := record.NewFakeRecorder(10)
	dcgs.K8srecorder = recorder
	calls := stubExecInPod(t, "Waiting for be process with PID 303 to terminate\n", nil)
	ga := &dv1.GracefulAction{Type: dv1.GracefulActionRollingUpdate, Phase: dv1.GracefulPhaseTriggerDrain, CurrentPod: "doris-cg1-0"}

	dcgs.triggerDrain(context.Background(), &rest.Config{}, cluster, ga)

	if len(*calls) != 2 {
		t.Fatalf("expected the sentinel exec and the drain exec, got %d calls", len(*calls))
	}
	sentinel := strings.Join((*calls)[0].command, " ")
	if !strings.Contains(sentinel, beTerminatingSentinelPath) {
		t.Fatalf("expected the first exec to write the sentinel, got %q", sentinel)
	}
	drain := (*calls)[1].command
	if len(drain) != 3 || drain[0] != "sh" || drain[1] != "-c" {
		t.Fatalf("expected the drain to run through sh -c, got %q", drain)
	}
	if want := stopBEGraceCommand + " " + stopBEGraceArg + ` >>"$out" 2>&1 </dev/null &`; !strings.Contains(drain[2], want) {
		t.Fatalf("expected stop_be.sh --grace to run in the background, script:\n%s", drain[2])
	}
	if !ga.DrainTriggered || !ga.SentinelWritten {
		t.Fatalf("expected the drain and the sentinel to be recorded, got drainTriggered=%t sentinelWritten=%t", ga.DrainTriggered, ga.SentinelWritten)
	}
	for _, e := range drainEvents(recorder) {
		if strings.HasPrefix(e, string(sc.EventWarning)) {
			t.Fatalf("expected no warning when the drain starts, got %q", e)
		}
	}
}

func TestTriggerDrainReportsStartFailure(t *testing.T) {
	dcgs, cluster, _, _, _, _ := newGracefulScaleDownTestObjects(t)
	recorder := record.NewFakeRecorder(10)
	dcgs.K8srecorder = recorder
	stubExecInPod(t, "ERROR: be process with PID 303 does not exist\n", errors.New("command terminated with exit code 1"))
	ga := &dv1.GracefulAction{Type: dv1.GracefulActionRollingUpdate, Phase: dv1.GracefulPhaseTriggerDrain, CurrentPod: "doris-cg1-0"}

	dcgs.triggerDrain(context.Background(), &rest.Config{}, cluster, ga)

	if !ga.DrainTriggered {
		t.Fatal("expected the action to move on and wait for the container")
	}
	var warning string
	for _, e := range drainEvents(recorder) {
		if strings.HasPrefix(e, string(sc.EventWarning)+" "+string(sc.GracefulDrainExecFailed)) {
			warning = e
		}
	}
	if warning == "" {
		t.Fatal("expected a GracefulDrainExecFailed warning")
	}
	for _, want := range []string{"doris-cg1-0", "command terminated with exit code 1", "ERROR: be process with PID 303 does not exist"} {
		if !strings.Contains(warning, want) {
			t.Fatalf("expected %q in the warning, got %q", want, warning)
		}
	}
}

func TestExecOutputSummaryKeepsTheEnd(t *testing.T) {
	if got := execOutputSummary("  out\n", "\nerr  "); got != "out\nerr" {
		t.Fatalf("unexpected summary %q", got)
	}
	long := strings.Repeat("a", 300) + "ERROR: last line"
	got := execOutputSummary(long, "")
	if !strings.HasPrefix(got, "...") || !strings.HasSuffix(got, "ERROR: last line") || len([]rune(got)) != 259 {
		t.Fatalf("expected the last 256 characters, got %d characters: %q", len([]rune(got)), got)
	}
}
