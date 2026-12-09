package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("BAO_EXEC_TEST_MAIN") == "1" {
		runAsProcess()
	}
	os.Exit(m.Run())
}

type envDump struct {
	PID int               `json:"pid"`
	Env map[string]string `json:"env"`
}

func runAsProcess() {
	switch os.Args[1] {
	case "dump-env":
		dump := envDump{PID: os.Getpid(), Env: make(map[string]string)}
		for _, entry := range os.Environ() {
			name, value, _ := strings.Cut(entry, "=")
			dump.Env[name] = value
		}
		_ = json.NewEncoder(os.Stdout).Encode(dump)
		code, _ := strconv.Atoi(os.Args[2])
		os.Exit(code)
	case "kill-self":
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		time.Sleep(10 * time.Second)
		os.Exit(99)
	case "wait-for-signal":
		os.Stdout.WriteString("ready\n")
		time.Sleep(30 * time.Second)
		os.Exit(98)
	}
	main()
	os.Exit(0)
}

type processResult struct {
	stdout string
	stderr string
	code   int
	pid    int
}

func testBinary(t *testing.T) string {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatalf("executable: %v", err)
	}
	return path
}

func baoExecCommand(t *testing.T, dir string, env []string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(testBinary(t), args...)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "BAO_EXEC_TEST_MAIN=1"}, env...)
	return cmd
}

func runBaoExec(t *testing.T, dir string, env []string, args ...string) processResult {
	t.Helper()
	cmd := baoExecCommand(t, dir, env, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	result := processResult{stdout: stdout.String(), stderr: stderr.String(), pid: cmd.Process.Pid}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		result.code = exitErr.ExitCode()
	default:
		t.Fatalf("run bao-exec: %v", err)
	}
	return result
}

func dumpEnvCommand(t *testing.T, code int) []string {
	return []string{testBinary(t), "dump-env", strconv.Itoa(code)}
}

func parseEnvDump(t *testing.T, stdout string) envDump {
	t.Helper()
	var dump envDump
	if err := json.Unmarshal([]byte(stdout), &dump); err != nil {
		t.Fatalf("child did not dump its environment (stdout %q): %v", stdout, err)
	}
	return dump
}

func assertNoLeak(t *testing.T, text string, values ...string) {
	t.Helper()
	for _, value := range values {
		if strings.Contains(text, value) {
			t.Fatalf("output leaked %q: %s", value, text)
		}
	}
}

func TestHelpExitsZero(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		args     []string
		contains string
	}{
		{[]string{"--help"}, swarmSyncSynopsis},
		{[]string{"swarm-sync", "--help"}, "--prune=true|false"},
		{[]string{"swarm-sync", "-h"}, "usage: " + swarmSyncSynopsis},
		{[]string{"sec2env", "--help"}, "--trim-newline=true|false"},
		{[]string{"sec2env", "-h"}, "usage: " + sec2envSynopsis},
	}
	for _, tc := range cases {
		result := runBaoExec(t, dir, nil, tc.args...)
		if result.code != 0 {
			t.Fatalf("%v: exit %d, stderr %q", tc.args, result.code, result.stderr)
		}
		if !strings.Contains(result.stderr, tc.contains) {
			t.Fatalf("%v: help %q lacks %q", tc.args, result.stderr, tc.contains)
		}
	}
	top := runBaoExec(t, dir, nil, "--help")
	if !strings.Contains(top.stderr, sec2envSynopsis) {
		t.Fatalf("top-level usage lacks sec2env: %q", top.stderr)
	}
}

func TestRunStillInjectsFieldsAndKeepsExitCode(t *testing.T) {
	server := fakeKV(t, map[string]any{"/v1/kv/data/t/a/runtime": map[string]any{"DB_PASSWORD": "run-sentinel"}})
	dir := t.TempDir()
	env := []string{"BAO_ADDR=" + server.URL, "BAO_TOKEN=test-token"}
	result := runBaoExec(t, dir, env, append([]string{"run", "--path", "kv/t/a/runtime", "--"}, dumpEnvCommand(t, 3)...)...)
	if result.code != 3 {
		t.Fatalf("exit = %d, stderr %q", result.code, result.stderr)
	}
	dump := parseEnvDump(t, result.stdout)
	if dump.Env["DB_PASSWORD"] != "run-sentinel" {
		t.Fatalf("run did not inject the field")
	}
	if dump.PID != result.pid {
		t.Fatalf("run did not replace its process: child pid %d, bao-exec pid %d", dump.PID, result.pid)
	}
	if result.stderr != "" {
		t.Fatalf("stderr = %q", result.stderr)
	}
}
