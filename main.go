package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-sql-driver/mysql"
)

// MCP Protocol Types
type JSONRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      interface{}     `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type JSONRPCResponse struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      interface{} `json:"id"`
	Result  interface{} `json:"result,omitempty"`
	Error   *RPCError   `json:"error,omitempty"`
}

type RPCError struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

type Tool struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	InputSchema map[string]interface{} `json:"inputSchema"`
}

type ToolCallParam struct {
	Name      string                 `json:"name"`
	Arguments map[string]interface{} `json:"arguments"`
}

type ContentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type ToolCallResult struct {
	Content []ContentItem `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

const logPrefix = "[local-mysql] "

// Config holds the DEFAULT connection settings. A tool call may override the
// target database: one server reaches every database the credentials are
// granted on. MySQL schema == database.
type Config struct {
	User     string
	Password string
	Database string
	Port     int // local port: where MCP connects and where the tunnel listens

	SSHConfig  string
	SSHHost    string
	SSHRemote  string
	SSHTimeout time.Duration

	Mode string // "read" | "edit"
}

var (
	appCfg Config

	pools   = make(map[string]*sql.DB)
	poolsMu sync.Mutex
)

// identRe guards database names taken from tool arguments.
var identRe = regexp.MustCompile(`^[A-Za-z0-9_$\-]{1,64}$`)

const dbParamDesc = "Target database on the MySQL server (MySQL schema == database). Defaults to the configured database. Use list_databases to discover."

func objSchema(props map[string]interface{}, required ...string) map[string]interface{} {
	s := map[string]interface{}{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func dbProp() map[string]interface{} {
	return map[string]interface{}{"type": "string", "description": dbParamDesc}
}

func toolList() []Tool {
	ts := []Tool{
		{
			Name:        "list_databases",
			Description: "List every database on the MySQL server (system schemas excluded) with size and the configured default flagged.",
			InputSchema: objSchema(map[string]interface{}{}),
		},
		{
			Name:        "list_tables",
			Description: "List all tables and views in a database.",
			InputSchema: objSchema(map[string]interface{}{"database": dbProp()}),
		},
		{
			Name:        "describe_table",
			Description: "Get column definitions and primary keys for a specific table.",
			InputSchema: objSchema(map[string]interface{}{
				"table":    map[string]interface{}{"type": "string", "description": "Table name to inspect."},
				"database": dbProp(),
			}, "table"),
		},
		{
			Name:        "read_query",
			Description: "Execute a read-only SQL query (SELECT, WITH ... SELECT, EXPLAIN, SHOW, DESCRIBE) inside a READ ONLY transaction and return results as JSON.",
			InputSchema: objSchema(map[string]interface{}{
				"query":    map[string]interface{}{"type": "string", "description": "The read-only SQL query to execute."},
				"database": dbProp(),
				"limit":    map[string]interface{}{"type": "integer", "description": "Maximum number of rows to return (default: 100, max: 500)."},
			}, "query"),
		},
		{
			Name:        "tunnel_status",
			Description: "Report the SSH tunnel opened by this MCP (owned, pid, local_port, host, uptime, port_reachable). owned=false means the local port is not managed by this MCP.",
			InputSchema: objSchema(map[string]interface{}{}),
		},
		{
			Name:        "tunnel_close",
			Description: "Close the SSH tunnel that THIS MCP opened (and its connection pools). Refuses if the tunnel was not opened by this MCP.",
			InputSchema: objSchema(map[string]interface{}{}),
		},
	}
	if appCfg.Mode == "edit" {
		ts = append(ts, Tool{
			Name:        "execute_query",
			Description: "WRITE TOOL. Execute a write / DML / DDL SQL statement (INSERT, UPDATE, DELETE, ALTER, ...) against MySQL and return affected rows count and last insert id.",
			InputSchema: objSchema(map[string]interface{}{
				"query":    map[string]interface{}{"type": "string", "description": "The SQL statement to execute."},
				"database": dbProp(),
			}, "query"),
		})
	}
	return ts
}

func logf(format string, a ...interface{}) {
	fmt.Fprintf(os.Stderr, logPrefix+format+"\n", a...)
}

func main() {
	envFileFlag := flag.String("env-file", "", "Path to env file (optional; env vars are always read)")
	modeFlag := flag.String("mode", "", "read | edit (overrides MCP_MODE)")
	flag.Parse()

	loadConfig(*envFileFlag)
	if *modeFlag != "" {
		appCfg.Mode = strings.ToLower(strings.TrimSpace(*modeFlag))
	}
	if appCfg.Mode != "read" && appCfg.Mode != "edit" {
		fmt.Fprintf(os.Stderr, logPrefix+"invalid mode %q (want read|edit)\n", appCfg.Mode)
		os.Exit(2)
	}
	logf("mode=%s", appCfg.Mode)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		cleanup()
		os.Exit(0)
	}()

	// Warm the default pool so startup problems surface immediately; never fail hard.
	if _, err := getDB(appCfg.Database); err != nil {
		logf("Warning: initial DB connection failed: %v", err)
	} else {
		logf("Connected to 127.0.0.1:%d/%s", appCfg.Port, appCfg.Database)
	}
	defer cleanup()

	scanner := bufio.NewScanner(os.Stdin)
	const maxScanCapacity = 10 * 1024 * 1024
	scanner.Buffer(make([]byte, 64*1024), maxScanCapacity)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var req JSONRPCRequest
		if err := json.Unmarshal(line, &req); err != nil {
			sendError(nil, -32700, "Parse error: "+err.Error())
			continue
		}
		handleRequest(&req)
	}

	if err := scanner.Err(); err != nil && err != io.EOF {
		logf("Scanner error: %v", err)
	}
}

func cleanup() {
	closeAllPools()
	closeOwnedTunnel()
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return h + strings.TrimPrefix(p, "~")
		}
	}
	return p
}

func loadConfig(envPath string) {
	envVars := make(map[string]string)
	if envPath != "" {
		if data, err := os.ReadFile(expandHome(envPath)); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				parts := strings.SplitN(line, "=", 2)
				if len(parts) == 2 {
					k := strings.TrimSpace(parts[0])
					v := strings.TrimSpace(parts[1])
					v = strings.Trim(v, `"'`)
					envVars[k] = v
				}
			}
		} else {
			logf("Note: could not read env file %s: %v", envPath, err)
		}
	}

	getVal := func(key, def string) string {
		if v, ok := os.LookupEnv(key); ok && v != "" {
			return v
		}
		if v, ok := envVars[key]; ok && v != "" {
			return v
		}
		return def
	}

	appCfg.Port = 3306
	appCfg.User = getVal("MYSQL_USER", "root")
	appCfg.Password = getVal("MYSQL_PASSWORD", "")
	appCfg.Database = getVal("MYSQL_DATABASE", "")

	if u := getVal("MYSQL_URL", ""); u != "" {
		parseDataSourceURL(u, &appCfg)
	}
	if pStr := getVal("MYSQL_PORT", ""); pStr != "" {
		if p, err := strconv.Atoi(pStr); err == nil && p > 0 && p < 65536 {
			appCfg.Port = p
		}
	}

	appCfg.SSHConfig = expandHome(getVal("SSH_CONFIG", "~/.ssh/config"))
	appCfg.SSHHost = getVal("SSH_HOST", "")
	appCfg.SSHRemote = getVal("SSH_REMOTE_ADDR", "127.0.0.1:3306")
	appCfg.SSHTimeout = 15 * time.Second
	if d, err := time.ParseDuration(getVal("SSH_TUNNEL_TIMEOUT", "15s")); err == nil && d > 0 {
		appCfg.SSHTimeout = d
	}
	appCfg.Mode = strings.ToLower(getVal("MCP_MODE", "read"))
}

// parseDataSourceURL accepts jdbc:mysql://host:port/db. Host is ignored: the
// MCP always connects to 127.0.0.1 (the tunnel's local end).
func parseDataSourceURL(rawURL string, cfg *Config) {
	u, err := url.Parse(strings.TrimPrefix(rawURL, "jdbc:"))
	if err != nil {
		return
	}
	if u.Port() != "" {
		if p, err := strconv.Atoi(u.Port()); err == nil {
			cfg.Port = p
		}
	}
	if db := strings.TrimPrefix(u.Path, "/"); db != "" {
		cfg.Database = db
	}
	if u.User != nil {
		if u.User.Username() != "" {
			cfg.User = u.User.Username()
		}
		if pass, ok := u.User.Password(); ok {
			cfg.Password = pass
		}
	}
}

func resolveTarget(args map[string]interface{}) (string, error) {
	dbName := appCfg.Database
	if v, ok := args["database"].(string); ok && strings.TrimSpace(v) != "" {
		dbName = strings.TrimSpace(v)
	}
	if dbName != "" && !identRe.MatchString(dbName) {
		return "", fmt.Errorf("invalid database name %q", dbName)
	}
	return dbName, nil
}

func poolKey(dbName string) string { return dbName }

// getDB returns a pooled connection for the database, opening one (and the
// tunnel, if needed) on first use. A stale pool is discarded and reopened.
func getDB(dbName string) (*sql.DB, error) {
	key := poolKey(dbName)

	poolsMu.Lock()
	defer poolsMu.Unlock()

	if d, ok := pools[key]; ok {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := d.PingContext(ctx)
		cancel()
		if err == nil {
			return d, nil
		}
		d.Close()
		delete(pools, key)
	}

	d, err := openDB(dbName)
	if err != nil {
		return nil, err
	}
	pools[key] = d
	return d, nil
}

func tryConnect(dbName string) (*sql.DB, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", appCfg.Port)
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return nil, err
	}
	c.Close()

	cfg := mysql.NewConfig()
	cfg.User = appCfg.User
	cfg.Passwd = appCfg.Password
	cfg.Net = "tcp"
	cfg.Addr = addr
	cfg.DBName = dbName
	cfg.ParseTime = true
	cfg.Timeout = 5 * time.Second

	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(10 * time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func openDB(dbName string) (*sql.DB, error) {
	db, err := tryConnect(dbName)
	if err == nil {
		logf("tunnel: reuse %d ok", appCfg.Port)
		return db, nil
	}
	firstErr := err

	if appCfg.SSHHost == "" {
		return nil, fmt.Errorf("could not connect to database %q on 127.0.0.1:%d and SSH_HOST is not set: %w", dbName, appCfg.Port, firstErr)
	}

	if err := ensureTunnel(); err != nil {
		return nil, fmt.Errorf("could not connect to database %q: %w (initial error: %v)", dbName, err, firstErr)
	}

	db, err = tryConnect(dbName)
	if err != nil {
		// Our tunnel came up but MySQL is not usable through it: drop it.
		closeOwnedTunnel()
		return nil, fmt.Errorf("tunnel opened but could not connect to database %q: %w", dbName, err)
	}
	return db, nil
}

func closeAllPools() {
	poolsMu.Lock()
	defer poolsMu.Unlock()
	for k, d := range pools {
		d.Close()
		delete(pools, k)
	}
}

// ---------------------------------------------------------------- tunnel

type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

const maxStderrBytes = 4096

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room := maxStderrBytes - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.TrimSpace(l.buf.String())
}

type ownedTunnel struct {
	cmd       *exec.Cmd
	startedAt time.Time
	localPort int
	host      string
	done      chan struct{} // closed when ssh exits
	stderr    *limitedBuffer
}

var (
	tunMu sync.Mutex // serialises spawn/close and guards owned
	owned *ownedTunnel
)

func portReachable(port int) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 500*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// ensureTunnel spawns an ssh -N -L child owned by this process.
func ensureTunnel() error {
	tunMu.Lock()
	defer tunMu.Unlock()

	// Another call may have brought the port up while we waited for the lock.
	if portReachable(appCfg.Port) && owned != nil {
		select {
		case <-owned.done:
		default:
			return nil
		}
	}
	// A previous owned tunnel that no longer serves us: stop it before respawning.
	if owned != nil {
		stopTunnelLocked()
	}

	args := []string{
		"-F", appCfg.SSHConfig, "-N",
		"-L", fmt.Sprintf("%d:%s", appCfg.Port, appCfg.SSHRemote),
		"-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
		appCfg.SSHHost,
	}
	cmd := exec.Command("ssh", args...)
	stderr := &limitedBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start ssh: %w", err)
	}
	t := &ownedTunnel{
		cmd: cmd, startedAt: time.Now(), localPort: appCfg.Port,
		host: appCfg.SSHHost, done: make(chan struct{}), stderr: stderr,
	}
	logf("tunnel: spawn ssh pid=%d host=%s local_port=%d", cmd.Process.Pid, t.host, t.localPort)

	go func() {
		err := cmd.Wait()
		close(t.done)
		tunMu.Lock() // not held while the spawner polls? it is; see below
		defer tunMu.Unlock()
		if owned == t {
			owned = nil
			logf("tunnel: ssh pid=%d exited (%v); will reopen on next query", cmd.Process.Pid, err)
		}
	}()
	owned = t

	deadline := time.Now().Add(appCfg.SSHTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-t.done:
			owned = nil
			return fmt.Errorf("ssh exited before the tunnel was ready: %s", t.stderr.String())
		default:
		}
		if portReachable(t.localPort) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	stopTunnelLocked()
	return fmt.Errorf("tunnel not ready after %s; ssh stderr: %s", appCfg.SSHTimeout, t.stderr.String())
}

// stopTunnelLocked terminates the owned tunnel. Caller holds tunMu... except
// that the Wait goroutine also takes tunMu, so we wait on t.done without
// relying on it.
func stopTunnelLocked() {
	t := owned
	if t == nil {
		return
	}
	owned = nil
	select {
	case <-t.done:
		return
	default:
	}
	_ = t.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-t.done:
	case <-time.After(3 * time.Second):
		_ = t.cmd.Process.Kill()
	}
	logf("tunnel: closed ssh pid=%d", t.cmd.Process.Pid)
}

func closeOwnedTunnel() {
	tunMu.Lock()
	defer tunMu.Unlock()
	stopTunnelLocked()
}

func handleTunnelStatus() (string, error) {
	tunMu.Lock()
	t := owned
	tunMu.Unlock()

	st := map[string]interface{}{
		"owned":          false,
		"local_port":     appCfg.Port,
		"host":           appCfg.SSHHost,
		"port_reachable": portReachable(appCfg.Port),
	}
	if t != nil {
		select {
		case <-t.done:
		default:
			st["owned"] = true
			st["pid"] = t.cmd.Process.Pid
			st["local_port"] = t.localPort
			st["host"] = t.host
			st["uptime"] = time.Since(t.startedAt).Round(time.Second).String()
		}
	}
	data, _ := json.MarshalIndent(st, "", "  ")
	return string(data), nil
}

func handleTunnelClose() (string, error) {
	tunMu.Lock()
	t := owned
	tunMu.Unlock()
	if t == nil {
		return "", fmt.Errorf("no tunnel owned by this MCP; refusing to close an external tunnel")
	}
	closeAllPools()
	closeOwnedTunnel()
	return `{"status":"closed"}`, nil
}

// ---------------------------------------------------------------- protocol

func handleRequest(req *JSONRPCRequest) {
	switch req.Method {
	case "initialize":
		sendResult(req.ID, map[string]interface{}{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}},
			"serverInfo": map[string]interface{}{
				"name":    "local-mysql",
				"version": "1.0.0",
			},
		})

	case "notifications/initialized":
		// No response required

	case "ping":
		sendResult(req.ID, map[string]interface{}{})

	case "tools/list":
		sendResult(req.ID, map[string]interface{}{"tools": toolList()})

	case "tools/call":
		var callParam ToolCallParam
		if err := json.Unmarshal(req.Params, &callParam); err != nil {
			sendError(req.ID, -32602, "Invalid params: "+err.Error())
			return
		}
		textResult, err := executeTool(callParam.Name, callParam.Arguments)
		if err != nil {
			sendResult(req.ID, ToolCallResult{
				Content: []ContentItem{{Type: "text", Text: "Error: " + err.Error()}},
				IsError: true,
			})
			return
		}
		sendResult(req.ID, ToolCallResult{Content: []ContentItem{{Type: "text", Text: textResult}}})

	default:
		if req.ID == nil {
			return // unknown notification
		}
		sendError(req.ID, -32601, fmt.Sprintf("Method not found: %s", req.Method))
	}
}

func executeTool(name string, args map[string]interface{}) (string, error) {
	if args == nil {
		args = map[string]interface{}{}
	}

	switch name {
	case "tunnel_status":
		return handleTunnelStatus()
	case "tunnel_close":
		return handleTunnelClose()
	case "list_databases", "list_tables", "describe_table", "read_query":
	case "execute_query":
		if appCfg.Mode != "edit" {
			return "", fmt.Errorf("unknown tool: %s", name)
		}
	default:
		return "", fmt.Errorf("unknown tool: %s", name)
	}

	dbName, err := resolveTarget(args)
	if err != nil {
		return "", err
	}
	conn, err := getDB(dbName)
	if err != nil {
		return "", err
	}

	switch name {
	case "list_databases":
		return handleListDatabases(conn)
	case "list_tables":
		if dbName == "" {
			return "", fmt.Errorf("no database configured; pass the 'database' argument")
		}
		return handleListTables(conn, dbName)
	case "describe_table":
		table, _ := args["table"].(string)
		if strings.TrimSpace(table) == "" {
			return "", fmt.Errorf("table argument is required")
		}
		if dbName == "" {
			return "", fmt.Errorf("no database configured; pass the 'database' argument")
		}
		return handleDescribeTable(conn, dbName, strings.TrimSpace(table))
	case "read_query":
		q, _ := args["query"].(string)
		if strings.TrimSpace(q) == "" {
			return "", fmt.Errorf("query argument is required")
		}
		limit := 100
		if l, ok := args["limit"].(float64); ok && l > 0 {
			limit = int(l)
		}
		if limit > 500 {
			limit = 500
		}
		return handleReadQuery(conn, dbName, q, limit)
	default: // execute_query
		q, _ := args["query"].(string)
		if strings.TrimSpace(q) == "" {
			return "", fmt.Errorf("query argument is required")
		}
		return handleExecuteQuery(conn, dbName, q)
	}
}

func handleListDatabases(conn *sql.DB) (string, error) {
	rows, err := conn.Query(`
		SELECT s.SCHEMA_NAME,
		       COALESCE(SUM(t.DATA_LENGTH + t.INDEX_LENGTH), 0) AS size_bytes
		FROM information_schema.SCHEMATA s
		LEFT JOIN information_schema.TABLES t ON t.TABLE_SCHEMA = s.SCHEMA_NAME
		WHERE s.SCHEMA_NAME NOT IN ('mysql', 'sys', 'information_schema', 'performance_schema')
		GROUP BY s.SCHEMA_NAME
		ORDER BY s.SCHEMA_NAME`)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	type DatabaseItem struct {
		Name      string `json:"database"`
		SizeBytes int64  `json:"size_bytes"`
		IsDefault bool   `json:"is_default,omitempty"`
	}
	var dbs []DatabaseItem
	for rows.Next() {
		var item DatabaseItem
		var size sql.NullFloat64
		if err := rows.Scan(&item.Name, &size); err == nil {
			item.SizeBytes = int64(size.Float64)
			item.IsDefault = item.Name == appCfg.Database
			dbs = append(dbs, item)
		}
	}
	data, _ := json.MarshalIndent(map[string]interface{}{
		"server":           fmt.Sprintf("127.0.0.1:%d", appCfg.Port),
		"default_database": appCfg.Database,
		"count":            len(dbs),
		"databases":        dbs,
		"hint":             "Pass any of these names as the 'database' argument to the other tools.",
	}, "", "  ")
	return string(data), nil
}

func handleListTables(conn *sql.DB, dbName string) (string, error) {
	rows, err := conn.Query(`
		SELECT TABLE_NAME, TABLE_TYPE
		FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = ?
		ORDER BY TABLE_NAME`, dbName)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	type TableItem struct {
		Name string `json:"table_name"`
		Type string `json:"table_type"`
	}
	var tables []TableItem
	for rows.Next() {
		var item TableItem
		if err := rows.Scan(&item.Name, &item.Type); err == nil {
			tables = append(tables, item)
		}
	}
	data, _ := json.MarshalIndent(map[string]interface{}{
		"database": dbName,
		"count":    len(tables),
		"tables":   tables,
	}, "", "  ")
	return string(data), nil
}

func handleDescribeTable(conn *sql.DB, dbName, table string) (string, error) {
	rows, err := conn.Query(`
		SELECT COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE, COLUMN_DEFAULT,
		       CHARACTER_MAXIMUM_LENGTH, COLUMN_KEY
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
		ORDER BY ORDINAL_POSITION`, dbName, table)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	type ColumnInfo struct {
		Name         string  `json:"column_name"`
		Type         string  `json:"data_type"`
		IsNullable   string  `json:"is_nullable"`
		Default      *string `json:"column_default"`
		MaxLength    *int64  `json:"max_length,omitempty"`
		IsPrimaryKey bool    `json:"is_primary_key"`
	}
	var cols []ColumnInfo
	for rows.Next() {
		var c ColumnInfo
		var def sql.NullString
		var maxLen sql.NullInt64
		var key string
		if err := rows.Scan(&c.Name, &c.Type, &c.IsNullable, &def, &maxLen, &key); err == nil {
			if def.Valid {
				c.Default = &def.String
			}
			if maxLen.Valid {
				v := maxLen.Int64
				c.MaxLength = &v
			}
			c.IsPrimaryKey = key == "PRI"
			cols = append(cols, c)
		}
	}
	if len(cols) == 0 {
		return "", fmt.Errorf("table '%s' not found in database '%s' or contains no columns", table, dbName)
	}
	data, _ := json.MarshalIndent(map[string]interface{}{
		"database": dbName,
		"table":    table,
		"columns":  cols,
	}, "", "  ")
	return string(data), nil
}

var (
	firstWordRe = regexp.MustCompile(`^\(*\s*([A-Z]+)`)
	hasLimitRe  = regexp.MustCompile(`\bLIMIT\b`)
	intoFileRe  = regexp.MustCompile(`\bINTO\s+(OUTFILE|DUMPFILE)\b`)
)

func handleReadQuery(conn *sql.DB, dbName, q string, limit int) (string, error) {
	trimmed := strings.TrimSpace(strings.ToUpper(q))
	destructiveKeywords := []string{"INSERT", "UPDATE", "DELETE", "DROP", "TRUNCATE", "ALTER", "CREATE", "GRANT", "REVOKE"}
	for _, kw := range destructiveKeywords {
		if matched, _ := regexp.MatchString(`\b`+kw+`\b`, trimmed); matched {
			return "", fmt.Errorf("read_query does not permit mutation/DDL statement containing '%s'. Use execute_query (edit mode) instead", kw)
		}
	}
	if intoFileRe.MatchString(trimmed) {
		return "", fmt.Errorf("read_query does not permit INTO OUTFILE/DUMPFILE")
	}

	m := firstWordRe.FindStringSubmatch(trimmed)
	first := ""
	if m != nil {
		first = m[1]
	}
	switch first {
	case "SELECT", "WITH", "SHOW", "DESCRIBE", "DESC", "EXPLAIN":
	default:
		return "", fmt.Errorf("read_query only permits SELECT, WITH, SHOW, DESCRIBE, DESC, EXPLAIN statements")
	}

	finalQuery := q
	if (first == "SELECT" || first == "WITH") && !hasLimitRe.MatchString(trimmed) {
		finalQuery = fmt.Sprintf("SELECT * FROM (%s) AS _subq LIMIT %d", strings.TrimSuffix(strings.TrimSpace(q), ";"), limit)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, finalQuery)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return "", err
	}
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return "", err
	}

	results := []map[string]interface{}{}
	truncated := false
	for rows.Next() {
		if len(results) >= limit {
			truncated = true
			break
		}
		values := make([]interface{}, len(cols))
		ptrs := make([]interface{}, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return "", err
		}
		row := make(map[string]interface{}, len(cols))
		for i, col := range cols {
			row[col] = convertValue(values[i], colTypes[i].DatabaseTypeName())
		}
		results = append(results, row)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	out := map[string]interface{}{
		"database":  dbName,
		"query":     q,
		"row_count": len(results),
		"rows":      results,
	}
	if truncated {
		out["truncated"] = true
	}
	data, _ := json.MarshalIndent(out, "", "  ")
	return string(data), nil
}

// convertValue maps a driver value to a JSON-friendly one using the column's
// type name. go-sql-driver returns every text column as []byte, so guessing
// from content would turn VARCHAR "123" into a number.
func convertValue(v interface{}, typeName string) interface{} {
	switch x := v.(type) {
	case []byte:
		tn := strings.ToUpper(typeName)
		switch {
		case tn == "JSON":
			var j interface{}
			if err := json.Unmarshal(x, &j); err == nil {
				return j
			}
			return string(x)
		case strings.Contains(tn, "BLOB") || strings.Contains(tn, "BINARY") || tn == "GEOMETRY" || tn == "BIT":
			return base64.StdEncoding.EncodeToString(x)
		default:
			return string(x)
		}
	case time.Time:
		return x.Format(time.RFC3339)
	default:
		return v
	}
}

func handleExecuteQuery(conn *sql.DB, dbName, q string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	res, err := conn.ExecContext(ctx, q)
	if err != nil {
		return "", err
	}
	rowsAffected, _ := res.RowsAffected()
	lastID, _ := res.LastInsertId()
	data, _ := json.MarshalIndent(map[string]interface{}{
		"status":         "success",
		"database":       dbName,
		"rows_affected":  rowsAffected,
		"last_insert_id": lastID,
	}, "", "  ")
	return string(data), nil
}

func sendResult(id interface{}, result interface{}) {
	data, _ := json.Marshal(JSONRPCResponse{JSONRPC: "2.0", ID: id, Result: result})
	fmt.Fprintf(os.Stdout, "%s\n", data)
}

func sendError(id interface{}, code int, message string) {
	data, _ := json.Marshal(JSONRPCResponse{JSONRPC: "2.0", ID: id, Error: &RPCError{Code: code, Message: message}})
	fmt.Fprintf(os.Stdout, "%s\n", data)
}
