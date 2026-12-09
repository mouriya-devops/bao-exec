package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseEnvFile(t *testing.T) {
	content := strings.Join([]string{
		"# comment",
		"",
		"   # indented comment",
		"PLAIN=value",
		"export EXPORTED=yes",
		`DOUBLE="two words"`,
		"SINGLE='it''s'",
		`WITH_EQUALS=a=b=c`,
		`QUOTED_EQUALS="x=y"`,
		"  SPACED  =  padded  ",
		"EMPTY=",
		"CRLF=windows\r",
		"",
	}, "\n")
	values, err := parseEnvFile(".env", content)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := map[string]string{
		"PLAIN":         "value",
		"EXPORTED":      "yes",
		"DOUBLE":        "two words",
		"SINGLE":        "it''s",
		"WITH_EQUALS":   "a=b=c",
		"QUOTED_EQUALS": "x=y",
		"SPACED":        "padded",
		"EMPTY":         "",
		"CRLF":          "windows",
	}
	if len(values) != len(want) {
		t.Fatalf("values = %v", values)
	}
	for name, value := range want {
		if values[name] != value {
			t.Fatalf("%s = %q, want %q", name, values[name], value)
		}
	}
}

func TestParseEnvFileRejectsInvalidLinesWithoutValues(t *testing.T) {
	cases := []struct {
		content string
		want    string
	}{
		{"OK=1\nleaked-sentinel-line\n", "config: .env line 2: not a KEY=VALUE assignment"},
		{"1BAD=leaked-sentinel\n", "config: .env line 1: not a KEY=VALUE assignment"},
		{"TOKEN=\"leaked-sentinel\n", "config: .env line 1: unterminated quote in the value of TOKEN"},
		{"TOKEN='leaked-sentinel\"\n", "config: .env line 1: unterminated quote in the value of TOKEN"},
	}
	for _, tc := range cases {
		_, err := parseEnvFile(".env", tc.content)
		if err == nil || err.Error() != tc.want {
			t.Fatalf("content %q: error = %v, want %q", tc.content, err, tc.want)
		}
		assertNoLeak(t, err.Error(), "leaked-sentinel")
	}
}

func TestReadEnvFileMissing(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, ".env")
	values, err := readEnvFile(envFileSource{path: missing})
	if err != nil || values != nil {
		t.Fatalf("absent default file: values=%v err=%v", values, err)
	}
	_, err = readEnvFile(envFileSource{path: missing, required: true})
	if err == nil || !strings.HasPrefix(err.Error(), "config: cannot read env file") {
		t.Fatalf("absent explicit file: err=%v", err)
	}
	if err := os.WriteFile(missing, []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	values, err = readEnvFile(envFileSource{path: missing})
	if err != nil || values["A"] != "1" {
		t.Fatalf("present file: values=%v err=%v", values, err)
	}
}
