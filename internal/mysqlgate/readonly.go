package mysqlgate

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	firstWordRe  = regexp.MustCompile(`^[\s(]*([A-Z]+)`)
	hasLimitRe   = regexp.MustCompile(`\bLIMIT\b`)
	intoFileRe   = regexp.MustCompile(`\bINTO\s+(OUTFILE|DUMPFILE)\b`)
	mutationRe   = regexp.MustCompile(`\b(INSERT|UPDATE|DELETE|DROP|TRUNCATE|ALTER|CREATE|GRANT|REVOKE)\b`)
	showCreateRe = regexp.MustCompile(`^(\s*SHOW\s+)CREATE\b`)
)

// blankQuoted returns q with string literals, quoted identifiers and comments
// replaced by spaces, keeping the byte length. Executable comments (/*! and
// /*+) are left visible because the server runs them.
func blankQuoted(q string) (string, error) {
	out := []byte(q)
	blank := func(from, to int) {
		for i := from; i < to; i++ {
			out[i] = ' '
		}
	}
	for i := 0; i < len(q); i++ {
		switch c := q[i]; {
		case c == '\'' || c == '"' || c == '`':
			end := i + 1
			for end < len(q) && q[end] != c {
				if q[end] == '\\' && c != '`' {
					end++
				}
				end++
			}
			if end >= len(q) {
				return "", errors.New("unterminated quoted text in query")
			}
			blank(i, end+1)
			i = end
		case c == '#' || (c == '-' && i+1 < len(q) && q[i+1] == '-' && (i+2 == len(q) || q[i+2] <= ' ')):
			end := strings.IndexByte(q[i:], '\n')
			if end < 0 {
				end = len(q) - i
			}
			blank(i, i+end)
			i += end - 1
		case c == '/' && i+2 < len(q) && q[i+1] == '*' && q[i+2] != '!' && q[i+2] != '+':
			end := strings.Index(q[i+2:], "*/")
			if end < 0 {
				return "", errors.New("unterminated comment in query")
			}
			blank(i, i+end+4)
			i += end + 3
		}
	}
	return string(out), nil
}

// prepareReadQuery rejects anything but a read statement and returns the SQL to
// run. SELECT and WITH without a LIMIT are wrapped to cap the result.
//
// This is a guard in front of the READ ONLY transaction, which is what stops
// writes; the first-word check is what keeps out DDL, which would commit it.
func prepareReadQuery(q string, limit int) (string, error) {
	code, err := blankQuoted(q)
	if err != nil {
		return "", err
	}
	upper := strings.ToUpper(code)
	// SHOW CREATE only reads a definition.
	checked := showCreateRe.ReplaceAllString(upper, "${1}")
	if kw := mutationRe.FindString(checked); kw != "" {
		return "", fmt.Errorf("read_query does not permit mutation/DDL statement containing '%s'. Use execute_query (edit mode) instead", kw)
	}
	// The raw text is checked too, in case the server splits quotes differently.
	if intoFileRe.MatchString(upper) || intoFileRe.MatchString(strings.ToUpper(q)) {
		return "", errors.New("read_query does not permit INTO OUTFILE/DUMPFILE")
	}

	first := ""
	if m := firstWordRe.FindStringSubmatch(upper); m != nil {
		first = m[1]
	}
	switch first {
	case "SELECT", "WITH", "SHOW", "DESCRIBE", "DESC", "EXPLAIN":
	default:
		return "", errors.New("read_query only permits SELECT, WITH, SHOW, DESCRIBE, DESC, EXPLAIN statements")
	}
	if (first != "SELECT" && first != "WITH") || hasLimitRe.MatchString(upper) {
		return q, nil
	}

	// Drop a final ";" (possibly followed by a comment). The newline ends any
	// remaining "--" comment before the closing parenthesis.
	body := q
	if trimmed := strings.TrimRight(code, " \t\r\n"); strings.HasSuffix(trimmed, ";") {
		body = q[:len(trimmed)-1]
	}
	return fmt.Sprintf("SELECT * FROM (%s\n) AS _subq LIMIT %d", body, limit), nil
}
