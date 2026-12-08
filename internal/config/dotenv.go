package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// LoadDotEnv reads KEY=VALUE lines from path into the process environment.
// It is a convenience for running the binary directly during development;
// containers receive their environment from the orchestrator instead.
//
// The same .env has to mean the same configuration under "make run" and
// under "docker compose", which reads the file itself (env_file). So every
// line this loader accepts is read exactly as Docker Compose reads it, and a
// line the two would read differently is an error, not a guess:
//
//   - blank lines and lines starting with # are skipped; a UTF-8 byte order
//     mark and CRLF line ends are tolerated;
//   - KEY=VALUE, with optional white space around the key, an optional
//     "export" prefix, and ":" accepted in place of "=";
//   - an unquoted value is trimmed and ends at the first " #" (a space, then
//     #): KEY=value # note. A value that starts with # is the value itself,
//     so "KEY=  # note" sets KEY to "# note", as in Docker Compose;
//   - a value in single quotes is taken literally;
//   - a value in double quotes is taken literally too, and after the closing
//     quote only white space or a # comment may follow;
//   - a key set more than once takes the value of its last line;
//   - a name without a value ("KEY") is skipped: for Compose it means "take
//     it from the environment", which is what happens here anyway.
//
// What Docker Compose would change is refused with an error that says so: a
// $ in an unquoted or double-quoted value (Compose expands variables there),
// a backslash in a double-quoted value (Compose decodes escapes), and a
// quoted value that does not end on its line. Single quotes avoid all three.
//
// Variables that were already set in the process environment are never
// overridden. A missing file is not an error. The file is applied as a
// whole: when a line is wrong nothing is set, and the error names the line
// and the key but never quotes the line, which may hold a secret. The
// number of distinct variables applied is returned.
func LoadDotEnv(path string) (int, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}

	// values holds the last value of every key, keys their first-seen order.
	values := map[string]string{}
	var keys []string
	text := strings.TrimPrefix(string(data), "\uFEFF")
	for i, line := range strings.Split(text, "\n") {
		key, value, ok, err := parseDotEnvLine(line)
		if err != nil {
			return 0, fmt.Errorf("%s:%d: %w", path, i+1, err)
		}
		if !ok {
			continue
		}
		if _, seen := values[key]; !seen {
			keys = append(keys, key)
		}
		values[key] = value
	}

	applied := 0
	for _, key := range keys {
		if _, preset := os.LookupEnv(key); preset {
			continue
		}
		if err := os.Setenv(key, values[key]); err != nil {
			return applied, fmt.Errorf("%s: set %s: %w", path, key, err)
		}
		applied++
	}
	return applied, nil
}

// parseDotEnvLine reads one line of a .env file. ok is false for a line that
// sets nothing. An error never contains the value.
func parseDotEnvLine(line string) (key, value string, ok bool, err error) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false, nil
	}
	if rest, found := strings.CutPrefix(line, "export"); found && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
		line = strings.TrimSpace(rest)
	}
	sep := strings.IndexAny(line, "=:")
	if sep < 0 {
		// A bare name: "take it from the environment".
		if validEnvKey(line) {
			return "", "", false, nil
		}
		if first := strings.Fields(line)[0]; validEnvKey(first) {
			return "", "", false, fmt.Errorf("expected KEY=VALUE: %q is not followed by =", first)
		}
		return "", "", false, errors.New("expected KEY=VALUE")
	}
	key = strings.TrimSpace(line[:sep])
	switch {
	case key == "":
		return "", "", false, errors.New("expected KEY=VALUE: the key is empty")
	case strings.ContainsAny(key, " \t"):
		if first := strings.Fields(key)[0]; validEnvKey(first) {
			return "", "", false, fmt.Errorf("expected KEY=VALUE: %q is not followed by = (a key cannot contain a space)", first)
		}
		return "", "", false, errors.New("expected KEY=VALUE: a key cannot contain a space")
	case !validEnvKey(key):
		return "", "", false, errors.New("expected KEY=VALUE: the key may only contain letters, digits, _ . and -")
	}
	value = strings.TrimSpace(line[sep+1:])
	if value == "" {
		return key, "", true, nil
	}

	if q := value[0]; q == '"' || q == '\'' {
		end := strings.IndexByte(value[1:], q)
		if end < 0 {
			return "", "", false, fmt.Errorf("%s: the quoted value does not end on this line", key)
		}
		inner, rest := value[1:end+1], strings.TrimSpace(value[end+2:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", "", false, fmt.Errorf("%s: unexpected text after the closing quote (a quote inside the value is not supported)", key)
		}
		if q == '"' {
			if strings.Contains(inner, "$") {
				return "", "", false, fmt.Errorf("%s: the value contains $, which Docker Compose expands inside double quotes; use single quotes", key)
			}
			if strings.Contains(inner, `\`) {
				return "", "", false, fmt.Errorf(`%s: the value contains \, which Docker Compose decodes inside double quotes; use single quotes`, key)
			}
		}
		return key, inner, true, nil
	}

	// Unquoted: the value ends at the first " #".
	if i := strings.Index(value, " #"); i >= 0 {
		value = strings.TrimSpace(value[:i])
	}
	if strings.Contains(value, "$") {
		return "", "", false, fmt.Errorf("%s: the value contains $, which Docker Compose expands; wrap the value in single quotes", key)
	}
	return key, value, true, nil
}

// validEnvKey reports whether key is a name a .env file may set.
func validEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i, r := range key {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r == '_':
		case r >= '0' && r <= '9', r == '.', r == '-':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}
