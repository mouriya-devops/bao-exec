package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFixtureFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func secretsFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFixtureFile(t, dir, "db-password", "db-pass\n")
	writeFixtureFile(t, dir, "api.token", "tok\r\n")
	writeFixtureFile(t, dir, "keep_trailing", "a \n\n")
	writeFixtureFile(t, dir, "raw", "x")
	writeFixtureFile(t, dir, "renamed.txt", "mapped\n")
	outside := t.TempDir()
	writeFixtureFile(t, outside, "target", "linked-value\n")
	if err := os.Symlink(filepath.Join(outside, "target"), filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, filepath.Join(dir, "nested"), "inner", "nested-sentinel\n")
	return dir
}

func TestSec2envExecsCommandWithFileValues(t *testing.T) {
	dir := secretsFixture(t)
	args := append([]string{"sec2env", "--dir", dir, "--map", "renamed.txt=CUSTOM_NAME", "--"}, dumpEnvCommand(t, 0)...)
	result := runBaoExec(t, t.TempDir(), nil, args...)
	if result.code != 0 {
		t.Fatalf("exit %d, stderr %q", result.code, result.stderr)
	}
	dump := parseEnvDump(t, result.stdout)
	want := map[string]string{
		"DB_PASSWORD":   "db-pass",
		"API_TOKEN":     "tok",
		"KEEP_TRAILING": "a \n",
		"RAW":           "x",
		"CUSTOM_NAME":   "mapped",
		"LINKED":        "linked-value",
	}
	for name, value := range want {
		if dump.Env[name] != value {
			t.Fatalf("%s = %q, want %q", name, dump.Env[name], value)
		}
	}
	for _, absent := range []string{"RENAMED_TXT", "NESTED", "INNER"} {
		if _, found := dump.Env[absent]; found {
			t.Fatalf("%s should not be exported", absent)
		}
	}
	assertNoLeak(t, result.stdout, "nested-sentinel")
	if dump.PID != result.pid {
		t.Fatalf("sec2env did not replace its process: child pid %d, bao-exec pid %d", dump.PID, result.pid)
	}
}

func TestSec2envKeepsContentWhenTrimDisabled(t *testing.T) {
	dir := secretsFixture(t)
	for _, flag := range [][]string{{"--trim-newline=false"}, {"--trim-newline", "false"}} {
		args := append(append([]string{"sec2env", "--dir=" + dir, "--map=renamed.txt=CUSTOM_NAME"}, flag...), "--")
		result := runBaoExec(t, t.TempDir(), nil, append(args, dumpEnvCommand(t, 0)...)...)
		if result.code != 0 {
			t.Fatalf("%v: exit %d, stderr %q", flag, result.code, result.stderr)
		}
		dump := parseEnvDump(t, result.stdout)
		if dump.Env["DB_PASSWORD"] != "db-pass\n" || dump.Env["API_TOKEN"] != "tok\r\n" || dump.Env["KEEP_TRAILING"] != "a \n\n" {
			t.Fatalf("%v: values were trimmed: %q %q %q", flag, dump.Env["DB_PASSWORD"], dump.Env["API_TOKEN"], dump.Env["KEEP_TRAILING"])
		}
	}
}

func TestSec2envFailuresStartNothingAndLeakNothing(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		dirs  []string
		args  []string
		want  string
	}{
		{
			name:  "mapped file missing",
			files: map[string]string{"present": "leak-sentinel-1"},
			args:  []string{"--map", "absent=ABSENT"},
			want:  "bao-exec: config: --map absent: no regular file of that name in ",
		},
		{
			name: "mapped name is a directory",
			dirs: []string{"sub"},
			args: []string{"--map", "sub=SUB"},
			want: "bao-exec: config: --map sub: no regular file of that name in ",
		},
		{
			name:  "two files give one variable",
			files: map[string]string{"a-b": "leak-sentinel-2", "a.b": "leak-sentinel-3"},
			want:  `bao-exec: field: "A_B" is produced by both a-b and a.b`,
		},
		{
			name:  "mapped name collides with a derived name",
			files: map[string]string{"db": "leak-sentinel-4", "other": "leak-sentinel-5"},
			args:  []string{"--map", "other=DB"},
			want:  `bao-exec: field: "DB" is produced by both db and other`,
		},
		{
			name:  "derived name invalid",
			files: map[string]string{"1secret": "leak-sentinel-6"},
			want:  "bao-exec: field: 1secret: the file name does not form a valid variable name",
		},
		{
			name: "same file mapped twice",
			args: []string{"--map", "x=A", "--map=x=B"},
			want: "bao-exec: usage: --map names x more than once",
		},
		{
			name: "map entry with a path",
			args: []string{"--map", "sub/x=A"},
			want: `bao-exec: usage: invalid --map entry "sub/x=A"`,
		},
		{
			name: "map entry without a variable",
			args: []string{"--map", "x"},
			want: `bao-exec: usage: invalid --map entry "x"`,
		},
		{
			name: "map variable invalid",
			args: []string{"--map", "x=1BAD"},
			want: `bao-exec: usage: invalid --map variable name "1BAD" for x`,
		},
		{
			name: "trim flag invalid",
			args: []string{"--trim-newline", "yes"},
			want: "bao-exec: usage: --trim-newline must be true or false",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			var sentinels []string
			for name, content := range tc.files {
				writeFixtureFile(t, dir, name, content)
				sentinels = append(sentinels, content)
			}
			for _, sub := range tc.dirs {
				if err := os.Mkdir(filepath.Join(dir, sub), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			args := append(append([]string{"sec2env", "--dir", dir}, tc.args...), "--")
			result := runBaoExec(t, t.TempDir(), nil, append(args, dumpEnvCommand(t, 0)...)...)
			if result.code != 1 {
				t.Fatalf("exit %d, stderr %q", result.code, result.stderr)
			}
			if !strings.HasPrefix(result.stderr, tc.want) {
				t.Fatalf("stderr = %q, want prefix %q", result.stderr, tc.want)
			}
			if result.stdout != "" {
				t.Fatalf("command ran: %q", result.stdout)
			}
			assertNoLeak(t, result.stderr, sentinels...)
		})
	}
}

func TestSec2envRequiresCommandAndReadableDir(t *testing.T) {
	result := runBaoExec(t, t.TempDir(), nil, "sec2env", "--dir", t.TempDir())
	if result.code != 1 || !strings.HasPrefix(result.stderr, "bao-exec: usage: no command after --") {
		t.Fatalf("missing command: exit %d, stderr %q", result.code, result.stderr)
	}
	missing := filepath.Join(t.TempDir(), "none")
	result = runBaoExec(t, t.TempDir(), nil, append([]string{"sec2env", "--dir", missing, "--"}, dumpEnvCommand(t, 0)...)...)
	if result.code != 1 || !strings.HasPrefix(result.stderr, "bao-exec: config: cannot read --dir") {
		t.Fatalf("missing dir: exit %d, stderr %q", result.code, result.stderr)
	}
}

func TestParseSec2envArgsDefaults(t *testing.T) {
	opts, help, err := parseSec2envArgs([]string{"--map", "a=A,b=B", "--map=c=C", "--", "app"})
	if err != nil || help {
		t.Fatalf("help=%v err=%v", help, err)
	}
	if opts.dir != "/run/secrets" || !opts.trimNewline {
		t.Fatalf("defaults: dir=%q trim=%v", opts.dir, opts.trimNewline)
	}
	if len(opts.mapping) != 3 || opts.mapping["a"] != "A" || opts.mapping["b"] != "B" || opts.mapping["c"] != "C" {
		t.Fatalf("mapping = %v", opts.mapping)
	}
}
