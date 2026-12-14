// Package mysqlgate reaches the configured MySQL datasources by alias.
package mysqlgate

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"mysql-access/internal/config"
	"mysql-access/internal/mcp"
	"mysql-access/internal/tunnel"
)

// portReachable is a short name for the tunnel package's TCP check.
var portReachable = tunnel.PortReachable

// Gate is the mysql-gate module: the aliases, their pools and the database tools.
type Gate struct {
	cfg     *config.Config
	tunnels *tunnel.Manager
	log     *slog.Logger

	poolsMu sync.Mutex
	pools   map[string]pool
}

// New returns the gate and hooks it into tunnel drops.
func New(cfg *config.Config, tunnels *tunnel.Manager, log *slog.Logger) *Gate {
	g := &Gate{cfg: cfg, tunnels: tunnels, log: log, pools: map[string]pool{}}
	tunnels.OnDrop(func(alias string) { g.ClosePools(alias) })
	return g
}

// Logger returns the mysql-gate log.
func (g *Gate) Logger() *slog.Logger { return g.log }

const (
	aliasParamDesc = "Datasource alias (environment). Defaults to the configured default alias. Use list_aliases to discover."
	dbParamDesc    = "Target database on the MySQL server (MySQL schema == database). Defaults to the alias's configured database, which may be empty. Use list_databases to discover."
)

// LogAlias names the alias a database call acts on.
func (g *Gate) LogAlias(tool, alias string) string {
	switch {
	case alias != "":
		return alias
	case tool == "list_aliases" || tool == "db_close":
		return "*"
	}
	return g.cfg.DefaultAlias
}

// Tools lists the database tools.
func (g *Gate) Tools() []mcp.Tool {
	alias := func() map[string]any { return mcp.StringProp(aliasParamDesc) }
	db := func() map[string]any { return mcp.StringProp(dbParamDesc) }
	ts := []mcp.Tool{
		{
			Name:        "list_aliases",
			Description: "List the configured datasource aliases with their mode, tunnel state and default database.",
			InputSchema: mcp.Schema(map[string]any{}),
		},
		{
			Name:        "list_databases",
			Description: "List every database on the alias's MySQL server (system schemas excluded) with size and the default flagged.",
			InputSchema: mcp.Schema(map[string]any{"alias": alias()}),
		},
		{
			Name:        "list_tables",
			Description: "List all tables and views in a database.",
			InputSchema: mcp.Schema(map[string]any{"alias": alias(), "database": db()}),
		},
		{
			Name:        "describe_table",
			Description: "Get column definitions and primary keys for a specific table.",
			InputSchema: mcp.Schema(map[string]any{"table": mcp.StringProp("Table name to inspect."), "alias": alias(), "database": db()}, "table"),
		},
		{
			Name:        "read_query",
			Description: "Execute a read-only SQL query (SELECT, WITH ... SELECT, EXPLAIN, SHOW, DESCRIBE) inside a READ ONLY transaction and return results as JSON.",
			InputSchema: mcp.Schema(map[string]any{
				"query":    mcp.StringProp("The read-only SQL query to execute."),
				"alias":    alias(),
				"database": db(),
				"limit":    mcp.IntProp("Maximum number of rows to return (default: 100, max: 500)."),
			}, "query"),
		},
		{
			Name:        "db_close",
			Description: "Level 3 shutdown: close database connection pools only; tunnels stay open. Omit alias to close all.",
			InputSchema: mcp.Schema(map[string]any{"alias": mcp.StringProp("Alias to close. Omit for all.")}),
		},
	}
	if g.cfg.HasEditAlias() {
		ts = append(ts, mcp.Tool{
			Name:        "execute_query",
			Description: "WRITE TOOL. Execute a write / DML / DDL SQL statement on an alias configured with mode=edit and return affected rows count and last insert id.",
			InputSchema: mcp.Schema(map[string]any{
				"query":    mcp.StringProp("The SQL statement to execute."),
				"alias":    alias(),
				"database": db(),
			}, "query"),
		})
	}
	return ts
}

// alias resolves the "alias" argument, falling back to the default.
func (g *Gate) alias(name string) (*config.Alias, error) {
	if name == "" {
		name = g.cfg.DefaultAlias
	}
	a, ok := g.cfg.Aliases[name]
	if !ok {
		return nil, fmt.Errorf("unknown alias %q (configured: %s)", name, strings.Join(g.cfg.AliasNames(), ", "))
	}
	return a, nil
}

// Call runs one database tool.
func (g *Gate) Call(name string, args map[string]any) (any, error) {
	aliasName, err := mcp.OptionalAlias(args)
	if err != nil {
		return nil, err
	}

	switch name {
	case "list_aliases":
		return g.listAliases(), nil
	case "db_close":
		if aliasName != "" {
			if _, err := g.alias(aliasName); err != nil {
				return nil, err
			}
		}
		return map[string]any{"closed": g.ClosePools(aliasName)}, nil
	}

	a, err := g.alias(aliasName)
	if err != nil {
		return nil, err
	}
	// Refuse before any tunnel or connection is opened.
	if name == "execute_query" && a.Mode != config.ModeEdit {
		return nil, fmt.Errorf("alias %q is read-only (mode=read); execute_query is not permitted", a.Name)
	}
	if v, present := args["database"]; present && v != nil {
		if _, ok := v.(string); !ok {
			return nil, errors.New("database must be a string")
		}
	}
	dbName := a.Database
	if v := mcp.StringArg(args, "database"); v != "" {
		dbName = v
	}
	if dbName != "" && !config.IdentRe.MatchString(dbName) {
		return nil, fmt.Errorf("invalid database name %q", dbName)
	}

	query, table := mcp.StringArg(args, "query"), mcp.StringArg(args, "table")
	switch name {
	case "read_query", "execute_query":
		if query == "" {
			return nil, fmt.Errorf("query argument is required")
		}
	case "describe_table":
		if table == "" {
			return nil, fmt.Errorf("table argument is required")
		}
	}
	if (name == "list_tables" || name == "describe_table") && dbName == "" {
		return nil, fmt.Errorf("no database configured; pass the 'database' argument")
	}

	conn, rt, err := g.getDB(a, dbName)
	if err != nil {
		return nil, err
	}

	var out map[string]any
	switch name {
	case "list_databases":
		out, err = handleListDatabases(conn, a)
	case "list_tables":
		out, err = handleListTables(conn, a.Name, dbName)
	case "describe_table":
		out, err = handleDescribeTable(conn, a.Name, dbName, table)
	case "read_query":
		limit := 100
		if l, ok := args["limit"].(float64); ok && l >= 1 {
			limit = int(min(l, 500))
		}
		out, err = handleReadQuery(conn, a.Name, dbName, query, limit)
	case "execute_query":
		if rt.Via == viaExternal && !a.Tunnel.TrustExternal {
			return nil, fmt.Errorf("alias %q: refusing to write through local port %d, which this server did not open (set trust_external = true to allow)", a.Name, rt.LocalPort)
		}
		out, err = handleExecuteQuery(conn, a.Name, dbName, query)
	default:
		return nil, fmt.Errorf("unknown tool: %s", name)
	}
	if err != nil {
		return nil, err
	}
	out["route"] = rt
	return out, nil
}

// listAliases describes the aliases without any credential.
func (g *Gate) listAliases() map[string]any {
	list := []map[string]any{}
	for _, name := range g.cfg.AliasNames() {
		a := g.cfg.Aliases[name]
		list = append(list, map[string]any{
			"alias":            name,
			"mode":             a.Mode,
			"is_default":       name == g.cfg.DefaultAlias,
			"tunnel":           a.Tunnel != nil,
			"state":            g.tunnels.State(name),
			"default_database": a.Database,
		})
	}
	return map[string]any{"aliases": list}
}
