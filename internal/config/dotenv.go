package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"unicode"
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
//     #): KEY=value # note;
//   - a value in single quotes is taken literally;
//   - a value in double quotes is taken literally too, and after the closing
//     quote only white space or a # comment may follow;
//   - a key set more than once takes the value of its last line;
//   - a name without a value ("KEY") is skipped: for Compose it means "take
//     it from the environment", which is what happens here anyway.
//
// What Docker Compose would read differently from what the line seems to say
// is refused with an error that says so:
//
//   - a $ in an unquoted or double-quoted value (Compose expands variables
//     there) and a backslash in a double-quoted value (Compose decodes
//     escapes);
//   - a quoted value that does not end on its line, and a single-quoted
//     value with a backslash before the closing quote (for Compose that
//     quote is escaped and the value goes on);
//   - an unquoted value that starts with #, as in "KEY=  # note": for
//     Compose the note is the value;
//   - a full-width or other Unicode space between the key and "=" (Compose
//     fails on it) or before the value (Compose keeps it as part of the
//     value; it trims only ASCII white space, U+0085 and U+00A0 there) or
//     after a bare name (Compose fails on it). At the start of a line and
//     at the end of a value Compose drops every Unicode space, and so does
//     this loader;
//   - a line that is only "export";
//   - a NUL character anywhere: an environment variable cannot hold one,
//     and a file saved as UTF-16 is full of them.
//
// Variables that were already set in the process environment are never
// overridden. A missing file is not an error. The file is applied as a
// whole: when a line is wrong nothing is set. The error names the line and,
// once the key is known to be a name, the key; it never quotes anything else
// from the line, which may hold a secret. The number of distinct variables
// applied is returned.
func LoadDotEnv(path string) (int, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err // os.ReadFile's error already names the operation and the path
	}

	// values holds the last value of every key, keys their first-seen order.
	values := map[string]string{}
	var keys []string
	text := strings.TrimPrefix(string(data), "\uFEFF")
	for i, line := range strings.Split(text, "\n") {
		if strings.ContainsRune(line, 0) {
			return 0, fmt.Errorf("%s:%d: the line holds a NUL character: save the file as plain UTF-8 text", path, i+1)
		}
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
// sets nothing. An error never contains the value, nor a word of a line whose
// key is not a valid name: a secret pasted on a line of its own looks like
// one.
func parseDotEnvLine(line string) (key, value string, ok bool, err error) {
	// Compose skips any Unicode space in front of a statement. At the end of
	// the line it depends on what stands there, so only its own white space
	// goes here: after a bare name another space is an error for Compose.
	line = trimComposeSpace(strings.TrimLeftFunc(line, unicode.IsSpace))
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false, nil
	}
	if rest, found := strings.CutPrefix(line, "export"); found {
		switch {
		case rest == "":
			return "", "", false, errors.New("expected KEY=VALUE after export")
		case rest[0] == ' ' || rest[0] == '\t':
			line = trimComposeSpace(rest)
		}
	}
	sep := strings.IndexAny(line, "=:")
	if sep < 0 {
		// A bare name: "take it from the environment".
		if validEnvKey(line) {
			return "", "", false, nil
		}
		return "", "", false, errors.New("expected KEY=VALUE: there is no = on this line")
	}
	key = trimComposeSpace(line[:sep])
	switch {
	case key == "":
		return "", "", false, errors.New("expected KEY=VALUE: the key is empty")
	case strings.IndexFunc(key, unicode.IsSpace) >= 0:
		return "", "", false, errors.New("expected KEY=VALUE: a key cannot contain a space (also not a full-width one)")
	case !validEnvKey(key):
		return "", "", false, errors.New("expected KEY=VALUE: the key may only contain letters, digits, _ . and -")
	}
	value = trimComposeSpace(line[sep+1:])
	if value == "" {
		return key, "", true, nil
	}

	if q := value[0]; q == '"' || q == '\'' {
		end := strings.IndexByte(value[1:], q)
		if end < 0 {
			return "", "", false, fmt.Errorf("%s: the quoted value does not end on this line", key)
		}
		// After the closing quote Compose drops Unicode spaces at the end of
		// the line; anything else there has to be a # comment.
		inner, rest := value[1:end+1], trimComposeSpace(strings.TrimRightFunc(value[end+2:], unicode.IsSpace))
		if q == '\'' && strings.HasSuffix(inner, `\`) {
			return "", "", false, fmt.Errorf(`%s: the value has a \ before a single quote, which Docker Compose reads as an escaped quote; a single-quoted value cannot contain a single quote or end in \`, key)
		}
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

	// Unquoted: the value ends at the first " #", and what is left loses the
	// white space at its end (any Unicode space, as in Compose).
	if i := strings.Index(value, " #"); i >= 0 {
		value = value[:i]
	}
	value = strings.TrimRightFunc(value, unicode.IsSpace)
	switch {
	case strings.HasPrefix(value, "#"):
		return "", "", false, fmt.Errorf("%s: the value starts with #: Docker Compose reads a note after an empty value (KEY=  # note) as the value; leave the value empty and put the note on its own line (a value that really starts with # needs single quotes, and no org-agent setting may start with #)", key)
	case value != strings.TrimLeftFunc(value, unicode.IsSpace):
		// Only a Unicode space Compose does not trim can be left in front.
		return "", "", false, fmt.Errorf("%s: a full-width or other Unicode space before the value, which Docker Compose keeps as part of the value; remove it", key)
	case strings.Contains(value, "$"):
		return "", "", false, fmt.Errorf("%s: the value contains $, which Docker Compose expands; wrap the value in single quotes", key)
	}
	return key, value, true, nil
}

// trimComposeSpace trims the white space Docker Compose trims between a key,
// its "=" and the value: tab, vertical tab, form feed, carriage return,
// space, U+0085 and U+00A0. Other Unicode spaces (the full-width U+3000
// among them) stay.
func trimComposeSpace(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		switch r {
		case '\t', '\v', '\f', '\r', ' ', 0x85, 0xA0:
			return true
		}
		return false
	})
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
