// Command bao-exec reads OpenBao KV v2 secrets and executes a child process
// with the fields injected as environment variables.
//
// Contract: mouriya-devops/homelab-tf#641 decision 6897333750 §8. Values and
// tokens never appear in argv, stdout or stderr.
package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	runSynopsis       = "bao-exec run [--path <kv path>...] [--token-env <env var>...] -- <command> [args...]"
	loginSynopsis     = "bao-exec login [--output <path>]"
	swarmSyncSynopsis = "bao-exec swarm-sync --stack <stack> --path <kv path>... [--keys K1,K2] [--env-file <file>] [--prune=true|false] -- <command> [args...]"
	sec2envSynopsis   = "bao-exec sec2env [--dir <dir>] [--trim-newline=true|false] [--map <file>=<ENV>,...] -- <command> [args...]"
)

const usage = "usage: " + runSynopsis + "\n       " + loginSynopsis + "\n       " + swarmSyncSynopsis + "\n       " + sec2envSynopsis

// errorCategory is the class of failure; it decides the message prefix and
// nothing else. Keeping it explicit prevents a generic error string from
// hiding which stage failed.
type errorCategory string

const (
	catConfig   errorCategory = "config"
	catAuth     errorCategory = "auth"
	catPath     errorCategory = "path"
	catField    errorCategory = "field"
	catAddress  errorCategory = "addresses"
	catExec     errorCategory = "exec"
	catDocker   errorCategory = "docker"
	catUsage    errorCategory = "usage"
	catInternal errorCategory = "internal"
)

type baoError struct {
	category errorCategory
	detail   string
}

func (e *baoError) Error() string { return string(e.category) + ": " + e.detail }

func fail(category errorCategory, format string, args ...any) *baoError {
	return &baoError{category: category, detail: fmt.Sprintf(format, args...)}
}

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		var be *baoError
		if errors.As(err, &be) {
			fmt.Fprintf(os.Stderr, "bao-exec: %s\n", be.Error())
		} else {
			fmt.Fprintf(os.Stderr, "bao-exec: internal: %v\n", err)
		}
	}
	if err != nil || code != 0 {
		os.Exit(code)
	}
}

// run parses the command line, reads the requested paths and replaces the
// process with the child command. It returns only on failure.
func run(args []string) (int, error) {
	if len(args) == 0 {
		return 1, fail(catUsage, "%s", usage)
	}
	if args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(os.Stderr, usage)
		return 0, nil
	}
	switch args[0] {
	case "login":
		return runLogin(args[1:])
	case "swarm-sync":
		return runSwarmSync(args[1:])
	case "sec2env":
		return runSec2env(args[1:])
	case "run":
	default:
		return 1, fail(catUsage, "unknown command %q; %s", args[0], usage)
	}

	paths, tokenEnvs, command, err := parseRunArgs(args[1:])
	if err != nil {
		return 1, err
	}

	cfg, err := loadConfig()
	if err != nil {
		return 1, err
	}

	client := newClient(cfg.addresses)
	token, err := authenticate(cfg, client)
	if err != nil {
		return 1, err
	}

	fields, err := readFields(client, token, paths)
	if err != nil {
		return 1, err
	}
	for _, envName := range tokenEnvs {
		if _, exists := fields[envName]; exists {
			return 1, fail(catField, "%q is defined by both --token-env and a KV path", envName)
		}
		fields[envName] = token
	}

	return execCommand(command, fields)
}

func runLogin(args []string) (int, error) {
	outputPath, err := parseLoginArgs(args)
	if err != nil {
		return 1, err
	}
	cfg, err := loadConfig()
	if err != nil {
		return 1, err
	}
	client := newClient(cfg.addresses)
	token, err := authenticate(cfg, client)
	if err != nil {
		return 1, err
	}
	target, err := resolveTokenOutputPath(outputPath)
	if err != nil {
		return 1, err
	}
	if err := writeSecretFile(target, token); err != nil {
		return 1, fail(catInternal, "cannot write token file %q: %v", target, err)
	}
	return 0, nil
}

func parseLoginArgs(args []string) (string, error) {
	var outputPath string
	i := 0
	for i < len(args) {
		arg := args[i]
		switch {
		case arg == "--output":
			if i+1 >= len(args) {
				return "", fail(catUsage, "--output needs a value")
			}
			outputPath = args[i+1]
			i += 2
		case strings.HasPrefix(arg, "--output="):
			outputPath = strings.TrimPrefix(arg, "--output=")
			i++
		default:
			return "", fail(catUsage, "unexpected argument %q; %s", arg, usage)
		}
	}
	return strings.TrimSpace(outputPath), nil
}

func resolveTokenOutputPath(flagPath string) (string, error) {
	if flagPath != "" {
		return flagPath, nil
	}
	if envPath := strings.TrimSpace(os.Getenv("BAO_TOKEN_PATH")); envPath != "" {
		return envPath, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fail(catConfig, "cannot determine home directory for ~/.vault-token")
	}
	return filepath.Join(home, ".vault-token"), nil
}

func writeSecretFile(path, value string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".bao-token-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(value); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func parseRunArgs(args []string) ([]string, []string, []string, error) {
	var paths []string
	var tokenEnvs []string
	var command []string
	i := 0
	for i < len(args) {
		arg := args[i]
		switch {
		case arg == "--":
			command = args[i+1:]
			i = len(args)
		case arg == "--path":
			if i+1 >= len(args) {
				return nil, nil, nil, fail(catUsage, "--path needs a value")
			}
			paths = append(paths, args[i+1])
			i += 2
		case strings.HasPrefix(arg, "--path="):
			paths = append(paths, strings.TrimPrefix(arg, "--path="))
			i++
		case arg == "--token-env":
			if i+1 >= len(args) {
				return nil, nil, nil, fail(catUsage, "--token-env needs a value")
			}
			name := args[i+1]
			if !fieldNamePattern.MatchString(name) {
				return nil, nil, nil, fail(catUsage, "invalid --token-env name %q", name)
			}
			tokenEnvs = append(tokenEnvs, name)
			i += 2
		case strings.HasPrefix(arg, "--token-env="):
			name := strings.TrimPrefix(arg, "--token-env=")
			if !fieldNamePattern.MatchString(name) {
				return nil, nil, nil, fail(catUsage, "invalid --token-env name %q", name)
			}
			tokenEnvs = append(tokenEnvs, name)
			i++
		default:
			return nil, nil, nil, fail(catUsage, "unexpected argument %q before the command; %s", arg, usage)
		}
	}
	if len(paths) == 0 && len(tokenEnvs) == 0 {
		return nil, nil, nil, fail(catUsage, "at least one --path or --token-env is required; %s", usage)
	}
	if len(command) == 0 {
		return nil, nil, nil, fail(catUsage, "no command after --; %s", usage)
	}
	return paths, tokenEnvs, command, nil
}
