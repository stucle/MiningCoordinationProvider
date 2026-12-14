package config

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// ExpandHome resolves a leading "~".
func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return h + strings.TrimPrefix(p, "~")
		}
	}
	return p
}

// checkPrivate refuses files that group or other can access.
func checkPrivate(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s has mode %04o; group/other must have no access (chmod 600)", path, st.Mode().Perm())
	}
	return nil
}

// readPrivateConf parses a private key=value file. A missing file is an empty
// map when optional is true.
func readPrivateConf(path string, optional bool) (map[string]string, error) {
	if err := checkPrivate(path); err != nil {
		if optional && errors.Is(err, fs.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	return parseConf(path)
}

// parseConf reads a key=value file. Error messages carry line numbers only,
// never line content, because lines may hold passwords.
func parseConf(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	out := map[string]string{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return nil, fmt.Errorf("%s line %d: expected key=value", path, n)
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("%s line %d: duplicate key %q", path, n, key)
		}
		v, err := parseValue(val)
		if err != nil {
			return nil, fmt.Errorf("%s line %d: %w", path, n, err)
		}
		out[key] = v
	}
	return out, sc.Err()
}

// parseValue keeps a quoted value verbatim; an unquoted value ends at the first
// "#" that follows whitespace.
func parseValue(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v != "" && (v[0] == '"' || v[0] == '\'') {
		end := strings.LastIndexByte(v, v[0])
		if end == 0 {
			return "", errors.New("unterminated quoted value")
		}
		if rest := strings.TrimSpace(v[end+1:]); rest != "" && !strings.HasPrefix(rest, "#") {
			return "", errors.New("unexpected text after quoted value")
		}
		return v[1:end], nil
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '#' && i > 0 && (raw[i-1] == ' ' || raw[i-1] == '\t') {
			return strings.TrimSpace(raw[:i]), nil
		}
	}
	return v, nil
}
