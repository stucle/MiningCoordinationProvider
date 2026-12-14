package mysqlgate

import (
	"strings"
	"testing"
)

func TestPrepareReadQuery(t *testing.T) {
	allowed := []string{
		"SELECT 1", "SHOW CREATE TABLE t", "show create view v", "SELECT 'delete' AS w",
		`SELECT "a \" drop b"`, "SELECT `update` FROM t", "/* insert */ SELECT 1",
		"SELECT 1 -- drop", "SELECT 1 # drop", "SELECT 1; -- c", "WITH x AS (SELECT 1) SELECT * FROM x",
	}
	for _, q := range allowed {
		if _, err := prepareReadQuery(q, 10); err != nil {
			t.Errorf("%q rejected: %v", q, err)
		}
	}
	denied := []string{
		"DELETE FROM t", "DROP TABLE t", "CREATE TABLE t (a int)", "SHOW TABLES; DROP TABLE t",
		"WITH x AS (SELECT 1) DELETE FROM t", "/* c */ UPDATE t SET a=1", "SELECT 1 /*! INTO OUTFILE '/x' */",
		"SELECT 1 INTO/**/OUTFILE '/x'", "SELECT 1--1 FROM t WHERE DELETE", "SELECT 'open", "SELECT 1 /* open",
	}
	for _, q := range denied {
		if _, err := prepareReadQuery(q, 10); err == nil {
			t.Errorf("%q allowed", q)
		}
	}
}

func TestPrepareReadQueryWraps(t *testing.T) {
	for q, want := range map[string]string{
		"SELECT 1 -- c":     "SELECT * FROM (SELECT 1 -- c\n) AS _subq LIMIT 10",
		"SELECT 1; -- c":    "SELECT * FROM (SELECT 1\n) AS _subq LIMIT 10",
		"SELECT ';' AS s ;": "SELECT * FROM (SELECT ';' AS s \n) AS _subq LIMIT 10",
		"SELECT 'limit'":    "SELECT * FROM (SELECT 'limit'\n) AS _subq LIMIT 10",
		"SELECT 1 LIMIT 2":  "SELECT 1 LIMIT 2",
		"SHOW TABLES":       "SHOW TABLES",
	} {
		if got, err := prepareReadQuery(q, 10); err != nil || got != want {
			t.Errorf("%q: got %q err %v", q, strings.ReplaceAll(got, "\n", `\n`), err)
		}
	}
}
