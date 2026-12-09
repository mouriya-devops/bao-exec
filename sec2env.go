package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const sec2envHelp = "usage: " + sec2envSynopsis + `

Turns every regular file in --dir into an environment variable and replaces
itself with the command. The variable name is the file name upper-cased with
'-' and '.' replaced by '_', unless --map names it.

  --dir <dir>                  directory to read (default /run/secrets)
  --trim-newline=true|false    strip one trailing \n or \r\n from each value
                               (default true)
  --map <file>=<ENV>,...       explicit variable name for a file;
                               comma-separated, repeatable`

const defaultSecretsDir = "/run/secrets"

type sec2envOptions struct {
	dir         string
	trimNewline bool
	mapping     map[string]string
	command     []string
}

func runSec2env(args []string) (int, error) {
	opts, help, err := parseSec2envArgs(args)
	if err != nil {
		return 1, err
	}
	if help {
		fmt.Fprintln(os.Stderr, sec2envHelp)
		return 0, nil
	}
	fields, err := readSecretFiles(opts)
	if err != nil {
		return 1, err
	}
	return execCommand(opts.command, fields)
}

func parseSec2envArgs(args []string) (sec2envOptions, bool, error) {
	parsed, err := splitFlags(args, []string{"--dir", "--trim-newline", "--map"}, sec2envSynopsis)
	if err != nil || parsed.help {
		return sec2envOptions{}, parsed.help, err
	}
	opts := sec2envOptions{
		dir:         defaultSecretsDir,
		trimNewline: true,
		mapping:     make(map[string]string),
		command:     parsed.command,
	}
	for _, flag := range parsed.flags {
		switch flag.name {
		case "--dir":
			if flag.value == "" {
				return sec2envOptions{}, false, fail(catUsage, "--dir needs a value")
			}
			opts.dir = flag.value
		case "--trim-newline":
			opts.trimNewline, err = parseBoolFlag(flag.name, flag.value)
			if err != nil {
				return sec2envOptions{}, false, err
			}
		case "--map":
			entries, err := splitList(flag.name, flag.value)
			if err != nil {
				return sec2envOptions{}, false, err
			}
			for _, entry := range entries {
				file, envName, found := strings.Cut(entry, "=")
				file = strings.TrimSpace(file)
				envName = strings.TrimSpace(envName)
				if !found || file == "" || strings.ContainsRune(file, '/') || strings.ContainsRune(file, filepath.Separator) {
					return sec2envOptions{}, false, fail(catUsage, "invalid --map entry %q: expected <file>=<ENV> with a plain file name", entry)
				}
				if !fieldNamePattern.MatchString(envName) {
					return sec2envOptions{}, false, fail(catUsage, "invalid --map variable name %q for %s", envName, file)
				}
				if _, duplicate := opts.mapping[file]; duplicate {
					return sec2envOptions{}, false, fail(catUsage, "--map names %s more than once", file)
				}
				opts.mapping[file] = envName
			}
		}
	}
	if len(opts.command) == 0 {
		return sec2envOptions{}, false, fail(catUsage, "no command after --; usage: %s", sec2envSynopsis)
	}
	return opts, false, nil
}

func readSecretFiles(opts sec2envOptions) (map[string]string, error) {
	entries, err := os.ReadDir(opts.dir)
	if err != nil {
		return nil, fail(catConfig, "cannot read --dir: %v", err)
	}
	var files []string
	regular := make(map[string]bool)
	for _, entry := range entries {
		info, err := os.Stat(filepath.Join(opts.dir, entry.Name()))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		files = append(files, entry.Name())
		regular[entry.Name()] = true
	}

	mapped := make([]string, 0, len(opts.mapping))
	for file := range opts.mapping {
		mapped = append(mapped, file)
	}
	sort.Strings(mapped)
	for _, file := range mapped {
		if !regular[file] {
			return nil, fail(catConfig, "--map %s: no regular file of that name in %s", file, opts.dir)
		}
	}

	fields := make(map[string]string, len(files))
	origin := make(map[string]string, len(files))
	for _, file := range files {
		envName, isMapped := opts.mapping[file]
		if !isMapped {
			envName = envNameForFile(file)
			if !fieldNamePattern.MatchString(envName) {
				return nil, fail(catField, "%s: the file name does not form a valid variable name; name it with --map", file)
			}
		}
		if previous, seen := origin[envName]; seen {
			return nil, fail(catField, "%q is produced by both %s and %s", envName, previous, file)
		}
		data, err := os.ReadFile(filepath.Join(opts.dir, file))
		if err != nil {
			return nil, fail(catConfig, "cannot read %s: %v", file, err)
		}
		origin[envName] = file
		fields[envName] = secretFileValue(data, opts.trimNewline)
	}
	return fields, nil
}

func envNameForFile(file string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r == '-' || r == '.':
			return '_'
		}
		return r
	}, file)
}

func secretFileValue(data []byte, trimNewline bool) string {
	value := string(data)
	if !trimNewline {
		return value
	}
	if trimmed, ok := strings.CutSuffix(value, "\r\n"); ok {
		return trimmed
	}
	return strings.TrimSuffix(value, "\n")
}
