package main

import (
	"slices"
	"strings"
)

type flagValue struct {
	name  string
	value string
}

type parsedArgs struct {
	flags   []flagValue
	command []string
	help    bool
}

func splitFlags(args []string, known []string, synopsis string) (parsedArgs, error) {
	var parsed parsedArgs
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			parsed.command = args[i+1:]
			return parsed, nil
		}
		if arg == "--help" || arg == "-h" {
			return parsedArgs{help: true}, nil
		}
		name, value, inline := strings.Cut(arg, "=")
		if !slices.Contains(known, name) {
			return parsedArgs{}, fail(catUsage, "unexpected argument %q before the command; usage: %s", arg, synopsis)
		}
		if !inline {
			if i+1 >= len(args) {
				return parsedArgs{}, fail(catUsage, "%s needs a value", name)
			}
			i++
			value = args[i]
		}
		parsed.flags = append(parsed.flags, flagValue{name: name, value: value})
	}
	return parsed, nil
}

func parseBoolFlag(name, value string) (bool, error) {
	switch value {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fail(catUsage, "%s must be true or false", name)
}

func splitList(name, value string) ([]string, error) {
	parts := strings.Split(value, ",")
	for i, part := range parts {
		parts[i] = strings.TrimSpace(part)
		if parts[i] == "" {
			return nil, fail(catUsage, "%s has an empty entry", name)
		}
	}
	return parts, nil
}
