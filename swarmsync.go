package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
)

const swarmSyncHelp = "usage: " + swarmSyncSynopsis + `

Stores every field of the KV v2 paths (or only --keys) as an immutable Docker
Swarm secret named <stack>_<lowercase key>_<sha8 of the value> and runs the
command with BAO_SEC_<KEY>=<secret name>. Values never reach the command's
environment, argv, stdout, stderr or a file.

  --stack <stack>      stack name matching [A-Za-z0-9][A-Za-z0-9_.-]* (required)
  --path <kv path>     KV v2 path, repeatable (at least one)
  --keys K1,K2         sync only these fields; comma-separated, repeatable
  --env-file <file>    KEY=VALUE file added to the command environment without
                       overriding variables already set (default .env, skipped
                       when the default file does not exist)
  --prune=true|false   after the command exits 0, remove this stack's other
                       bao-exec secrets that are not in use (default true)`

const defaultEnvFile = ".env"

const maxSecretNameLength = 64

var stackNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

type swarmSyncOptions struct {
	stack   string
	paths   []string
	keys    []string
	envFile envFileSource
	prune   bool
	command []string
}

type plannedSecret struct {
	key   string
	name  string
	sha8  string
	value string
}

func runSwarmSync(args []string) (int, error) {
	opts, help, err := parseSwarmSyncArgs(args)
	if err != nil {
		return 1, err
	}
	if help {
		fmt.Fprintln(os.Stderr, swarmSyncHelp)
		return 0, nil
	}

	socket, err := dockerSocketPath()
	if err != nil {
		return 1, err
	}
	dotenv, err := readEnvFile(opts.envFile)
	if err != nil {
		return 1, err
	}
	cfg, err := loadConfig()
	if err != nil {
		return 1, err
	}

	docker := newDockerClient(socket)
	if err := docker.requireSwarmManager(); err != nil {
		return 1, err
	}

	client := newClient(cfg.addresses)
	token, err := authenticate(cfg, client)
	if err != nil {
		return 1, err
	}
	fields, err := readFields(client, token, opts.paths)
	if err != nil {
		return 1, err
	}
	selected, err := selectFields(fields, opts.keys)
	if err != nil {
		return 1, err
	}
	secrets, err := planSecrets(opts.stack, selected)
	if err != nil {
		return 1, err
	}

	existing, err := docker.listManagedSecrets(opts.stack)
	if err != nil {
		return 1, err
	}
	present := make(map[string]bool, len(existing))
	for _, secret := range existing {
		present[secret.name] = true
	}
	for _, secret := range secrets {
		if present[secret.name] {
			continue
		}
		if err := docker.createSecret(opts.stack, secret); err != nil {
			return 1, err
		}
	}

	code, err := runCommand(opts.command, swarmSyncEnvironment(dotenv, secrets))
	if err != nil || code != 0 || !opts.prune {
		return code, err
	}

	active := make(map[string]bool, len(secrets))
	for _, secret := range secrets {
		active[secret.name] = true
	}
	for _, secret := range existing {
		if active[secret.name] {
			continue
		}
		if err := docker.removeSecret(secret); err != nil {
			return 1, err
		}
	}
	return 0, nil
}

func parseSwarmSyncArgs(args []string) (swarmSyncOptions, bool, error) {
	parsed, err := splitFlags(args, []string{"--stack", "--path", "--keys", "--env-file", "--prune"}, swarmSyncSynopsis)
	if err != nil || parsed.help {
		return swarmSyncOptions{}, parsed.help, err
	}
	opts := swarmSyncOptions{
		envFile: envFileSource{path: defaultEnvFile},
		prune:   true,
		command: parsed.command,
	}
	seenKeys := make(map[string]bool)
	for _, flag := range parsed.flags {
		switch flag.name {
		case "--stack":
			opts.stack = flag.value
		case "--path":
			opts.paths = append(opts.paths, flag.value)
		case "--keys":
			keys, err := splitList(flag.name, flag.value)
			if err != nil {
				return swarmSyncOptions{}, false, err
			}
			for _, key := range keys {
				if !fieldNamePattern.MatchString(key) {
					return swarmSyncOptions{}, false, fail(catUsage, "invalid --keys entry %q", key)
				}
				if !seenKeys[key] {
					seenKeys[key] = true
					opts.keys = append(opts.keys, key)
				}
			}
		case "--env-file":
			if flag.value == "" {
				return swarmSyncOptions{}, false, fail(catUsage, "--env-file needs a value")
			}
			opts.envFile = envFileSource{path: flag.value, required: true}
		case "--prune":
			opts.prune, err = parseBoolFlag(flag.name, flag.value)
			if err != nil {
				return swarmSyncOptions{}, false, err
			}
		}
	}
	if opts.stack == "" {
		return swarmSyncOptions{}, false, fail(catUsage, "--stack is required; usage: %s", swarmSyncSynopsis)
	}
	if !stackNamePattern.MatchString(opts.stack) {
		return swarmSyncOptions{}, false, fail(catUsage, "invalid --stack %q: must match [A-Za-z0-9][A-Za-z0-9_.-]*", opts.stack)
	}
	if len(opts.paths) == 0 {
		return swarmSyncOptions{}, false, fail(catUsage, "at least one --path is required; usage: %s", swarmSyncSynopsis)
	}
	if len(opts.command) == 0 {
		return swarmSyncOptions{}, false, fail(catUsage, "no command after --; usage: %s", swarmSyncSynopsis)
	}
	return opts, false, nil
}

func selectFields(fields map[string]string, keys []string) (map[string]string, error) {
	if len(keys) == 0 {
		return fields, nil
	}
	selected := make(map[string]string, len(keys))
	for _, key := range keys {
		value, ok := fields[key]
		if !ok {
			return nil, fail(catField, "--keys %q is not a field of the given paths", key)
		}
		selected[key] = value
	}
	return selected, nil
}

func planSecrets(stack string, fields map[string]string) ([]plannedSecret, error) {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	byLowerKey := make(map[string]string, len(keys))
	secrets := make([]plannedSecret, 0, len(keys))
	for _, key := range keys {
		value := fields[key]
		if value == "" {
			return nil, fail(catField, "%q is empty; a Swarm secret cannot be empty", key)
		}
		lowerKey := strings.ToLower(key)
		if previous, seen := byLowerKey[lowerKey]; seen {
			return nil, fail(catField, "%q and %q map to the same secret name", previous, key)
		}
		byLowerKey[lowerKey] = key
		name, sha8 := secretName(stack, key, value)
		secrets = append(secrets, plannedSecret{key: key, name: name, sha8: sha8, value: value})
	}
	return secrets, nil
}

func secretName(stack, key, value string) (string, string) {
	valueSum := sha256.Sum256([]byte(value))
	sha8 := hex.EncodeToString(valueSum[:4])
	lowerKey := strings.ToLower(key)
	name := stack + "_" + lowerKey + "_" + sha8
	if len(name) <= maxSecretNameLength {
		return name, sha8
	}
	keySum := sha256.Sum256([]byte(stack + ":" + key))
	return truncate(stack, 16) + "_" + hex.EncodeToString(keySum[:2]) + "_" + truncate(lowerKey, 24) + "_" + sha8, sha8
}

func truncate(value string, length int) string {
	if len(value) <= length {
		return value
	}
	return value[:length]
}

func swarmSyncEnvironment(dotenv map[string]string, secrets []plannedSecret) []string {
	fields := make(map[string]string, len(dotenv)+len(secrets))
	for name, value := range dotenv {
		if _, set := os.LookupEnv(name); !set {
			fields[name] = value
		}
	}
	for _, secret := range secrets {
		fields["BAO_SEC_"+strings.ToUpper(secret.key)] = secret.name
	}
	return mergedEnvironment(fields)
}
