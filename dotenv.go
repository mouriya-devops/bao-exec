package main

import (
	"errors"
	"io/fs"
	"os"
	"strings"
)

type envFileSource struct {
	path     string
	required bool
}

func readEnvFile(source envFileSource) (map[string]string, error) {
	data, err := os.ReadFile(source.path)
	if errors.Is(err, fs.ErrNotExist) && !source.required {
		return nil, nil
	}
	if err != nil {
		return nil, fail(catConfig, "cannot read env file %q: %v", source.path, err)
	}
	return parseEnvFile(source.path, string(data))
}

func parseEnvFile(path, content string) (map[string]string, error) {
	values := make(map[string]string)
	for index, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "export "); ok {
			line = strings.TrimSpace(rest)
		}
		name, value, found := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		if !found || !fieldNamePattern.MatchString(name) {
			return nil, fail(catConfig, "%s line %d: not a KEY=VALUE assignment", path, index+1)
		}
		unquoted, ok := unquoteEnvValue(strings.TrimSpace(value))
		if !ok {
			return nil, fail(catConfig, "%s line %d: unterminated quote in the value of %s", path, index+1, name)
		}
		values[name] = unquoted
	}
	return values, nil
}

func unquoteEnvValue(value string) (string, bool) {
	if value == "" {
		return "", true
	}
	quote := value[0]
	if quote != '"' && quote != '\'' {
		return value, true
	}
	if len(value) < 2 || value[len(value)-1] != quote {
		return "", false
	}
	return value[1 : len(value)-1], true
}
