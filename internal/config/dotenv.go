package config

import (
	"bufio"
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
// Variables that were already set in the process environment are never
// overridden. When the file sets a key more than once, the last line wins,
// which is also what Docker Compose does with an env_file: the same .env
// then means the same configuration under "make run" and "docker compose".
// A missing file is not an error. The number of distinct variables applied
// is returned. Supported syntax: blank lines, # comments, an optional
// "export " prefix, and values optionally wrapped in single or double quotes.
func LoadDotEnv(path string) (int, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	// preset remembers, per key, whether the environment already had it
	// before this file was read; fromFile are the keys this call applied.
	preset := map[string]bool{}
	fromFile := map[string]bool{}
	sc := bufio.NewScanner(f)
	for line := 1; sc.Scan(); line++ {
		key, value, ok, err := parseDotEnvLine(sc.Text())
		if err != nil {
			return len(fromFile), fmt.Errorf("%s:%d: %w", path, line, err)
		}
		if !ok {
			continue
		}
		if !fromFile[key] {
			if _, known := preset[key]; !known {
				_, preset[key] = os.LookupEnv(key)
			}
			if preset[key] {
				continue
			}
		}
		if err := os.Setenv(key, value); err != nil {
			return len(fromFile), fmt.Errorf("%s:%d: %w", path, line, err)
		}
		fromFile[key] = true
	}
	if err := sc.Err(); err != nil {
		return len(fromFile), fmt.Errorf("read %s: %w", path, err)
	}
	return len(fromFile), nil
}

func parseDotEnvLine(line string) (key, value string, ok bool, err error) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false, nil
	}
	line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
	key, value, found := strings.Cut(line, "=")
	key = strings.TrimSpace(key)
	if !found || key == "" || strings.ContainsAny(key, " \t") {
		return "", "", false, fmt.Errorf("expected KEY=VALUE, got %q", line)
	}
	value = strings.TrimSpace(value)
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') {
		// A quoted value ends at its closing quote; only white space or a
		// comment may follow (KEY="value"  # note), as in Docker Compose.
		if end := strings.IndexByte(value[1:], value[0]); end >= 0 {
			rest := strings.TrimSpace(value[end+2:])
			if rest == "" || strings.HasPrefix(rest, "#") {
				return key, value[1 : end+1], true, nil
			}
		}
		// Quotes inside the value (KEY="say "hi""): the outermost pair is
		// the delimiter.
		if value[len(value)-1] == value[0] {
			return key, value[1 : len(value)-1], true, nil
		}
	}
	// Unquoted values may carry a trailing comment: KEY=value # note. A value
	// that starts with "#" is a comment after an empty value (KEY=  # note),
	// which is also how Docker Compose reads it.
	if strings.HasPrefix(value, "#") {
		return key, "", true, nil
	}
	if i := strings.Index(value, " #"); i >= 0 {
		value = strings.TrimSpace(value[:i])
	}
	if i := strings.Index(value, "\t#"); i >= 0 {
		value = strings.TrimSpace(value[:i])
	}
	return key, value, true, nil
}
