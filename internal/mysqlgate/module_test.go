package mysqlgate

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-sql-driver/mysql"

	"mysql-access/internal/config"
	"mysql-access/internal/logx"
	"mysql-access/internal/tunnel"
)

func gate(aliases ...*config.Alias) *Gate {
	cfg := &config.Config{DefaultAlias: aliases[0].Name, Aliases: map[string]*config.Alias{}}
	for _, a := range aliases {
		cfg.Aliases[a.Name] = a
	}
	log := logx.New(io.Discard, config.ModuleGate)
	return New(cfg, tunnel.NewManager(cfg, log), log)
}

func TestToolGating(t *testing.T) {
	g := gate(
		&config.Alias{Name: "dev", Mode: config.ModeRead, Host: "db.internal", Password: "s3cret-value"},
		&config.Alias{Name: "uat", Mode: config.ModeEdit},
	)
	_, err := g.Call("execute_query", map[string]any{"query": "DELETE FROM t"})
	if err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("read alias accepted a write: %v", err)
	}
	if _, err := g.Call("read_query", map[string]any{"alias": 1.0, "query": "SELECT 1"}); err == nil {
		t.Error("non-string alias fell back to the default")
	}
	if _, err := g.Call("execute_query", map[string]any{"alias": "uat", "database": 1.0, "query": "DELETE FROM t"}); err == nil || !strings.Contains(err.Error(), "database must be a string") {
		t.Errorf("non-string database: got %v", err)
	}
	out, err := g.Call("list_aliases", nil)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(out)
	if s := string(data); strings.Contains(s, "s3cret") || strings.Contains(s, "db.internal") {
		t.Errorf("list_aliases leaks settings: %s", s)
	}
}

func TestConnectTriesOnce(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			c.Close()
		}
	}()
	a := &config.Alias{Name: "dev", Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port, User: "u", Password: "s3cret-value"}

	_, _, err = gate(a).getDB(a, "")
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("got %v", err)
	}
	if n := accepted.Load(); n != 1 {
		t.Errorf("connect attempts = %d, want 1", n)
	}
}

func TestCheckDistinctColumns(t *testing.T) {
	if err := checkDistinctColumns([]string{"id", "name"}); err != nil {
		t.Errorf("checkDistinctColumns(distinct) = %v, want nil", err)
	}
	err := checkDistinctColumns([]string{"id", "name", "id"})
	if err == nil || !strings.Contains(err.Error(), "columns 1 and 3") {
		t.Errorf("checkDistinctColumns(duplicate) = %v, want columns 1 and 3", err)
	}
}

func TestConnectErrorLogsNoSQLMessage(t *testing.T) {
	var logs bytes.Buffer
	g := gate(&config.Alias{Name: "dev"})
	g.log = logx.New(&logs, config.ModuleGate)
	cause := &mysql.MySQLError{Number: 1045, SQLState: [5]byte{'2', '8', '0', '0', '0'}, Message: "row-data-in-message"}

	g.connectError(g.cfg.Aliases["dev"], route{Via: viaDirect}, "app", 0, cause)

	got := logs.String()
	if !strings.Contains(got, "mysql_code=1045") || strings.Contains(got, "row-data-in-message") {
		t.Errorf("connectError log = %q, want the code without the message", got)
	}
}
