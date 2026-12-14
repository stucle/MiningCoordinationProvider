package mysqlgate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"mysql-access/internal/config"
)

const (
	viaDirect   = "direct"
	viaTunnel   = "tunnel"   // a tunnel this process owns
	viaExternal = "external" // a port served by someone else
)

// route says how a connection reaches MySQL.
type route struct {
	Via       string `json:"via"`
	LocalPort int    `json:"local_port,omitempty"`
	addr      string
	spawned   bool // this request started the tunnel
}

// localRoute builds a route through a local port.
func localRoute(via string, port int, spawned bool) route {
	return route{Via: via, LocalPort: port, addr: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), spawned: spawned}
}

// driverLogger routes the MySQL driver's own messages into our log.
type driverLogger struct {
	log   *slog.Logger
	alias string
}

func (l driverLogger) Print(v ...any) {
	l.log.Warn("mysql driver", "alias", l.alias, "detail", fmt.Sprint(v...))
}

// pool is a connection pool and the route it was opened with.
type pool struct {
	db    *sql.DB
	route route
}

// poolKey identifies the pool of one alias and database.
func poolKey(alias, dbName string) string { return alias + "\x00" + dbName }

// getDB returns a pooled connection for alias+database. A stale pool is
// discarded and the route is worked out again.
func (g *Gate) getDB(a *config.Alias, dbName string) (*sql.DB, route, error) {
	g.poolsMu.Lock()
	defer g.poolsMu.Unlock()

	key := poolKey(a.Name, dbName)
	if p, ok := g.pools[key]; ok {
		if g.current(a, p.route) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			err := p.db.PingContext(ctx)
			cancel()
			if err == nil {
				return p.db, p.route, nil
			}
		}
		p.db.Close()
		delete(g.pools, key)
	}

	start := time.Now()
	rt, err := g.route(a)
	if err != nil {
		return nil, route{}, fmt.Errorf("alias %q: %w", a.Name, err)
	}
	db, err := g.connect(a, rt.addr, dbName)
	if err != nil {
		return nil, route{}, g.connectError(a, rt, dbName, time.Since(start), err)
	}
	g.log.Info("mysql connected", "alias", a.Name, "database", dbName, "addr", rt.addr, "via", rt.Via, "duration", time.Since(start))
	g.pools[key] = pool{db: db, route: rt}
	return db, rt, nil
}

// current reports whether a pooled route still matches the tunnel state.
func (g *Gate) current(a *config.Alias, rt route) bool {
	switch rt.Via {
	case viaDirect:
		return true
	case viaTunnel:
		port, ok := g.tunnels.Port(a.Name)
		return ok && port == rt.LocalPort
	default:
		_, ok := g.tunnels.Port(a.Name)
		return !ok
	}
}

// route picks the address to use:
//  0. our own tunnel, if it answers; on a network failure reopen it once
//  1. configured port free: open a tunnel there
//  2. port in use: use it if MySQL accepts our login
//  3. otherwise open a tunnel on a new port
//
// It must not call Manager.Drop: its hook would take poolsMu again.
func (g *Gate) route(a *config.Alias) (route, error) {
	if a.Tunnel == nil {
		return route{Via: viaDirect, addr: net.JoinHostPort(a.Host, strconv.Itoa(a.Port))}, nil
	}

	if port, ok := g.tunnels.Port(a.Name); ok {
		rt := localRoute(viaTunnel, port, false)
		err := g.ping(a, rt.addr)
		var sqlErr *mysql.MySQLError
		switch {
		case err == nil:
			return rt, nil
		case errors.As(err, &sqlErr):
			return route{}, err // MySQL answered: a new tunnel would not help
		}
		g.log.Warn("own tunnel does not reach mysql, reopening", "alias", a.Name, "local_port", port, "error", err)
		g.tunnels.Discard(a.Name)
		return g.openTunnel(a, true)
	}

	port := a.Tunnel.LocalPort
	// A port held by another alias's tunnel leads to another environment.
	if port == 0 || g.tunnels.Holder(port) != "" || !portReachable(port) {
		return g.openTunnel(a, false)
	}
	rt := localRoute(viaExternal, port, false)
	err := g.ping(a, rt.addr)
	if err == nil {
		g.log.Info("using external port", "alias", a.Name, "local_port", port)
		return rt, nil
	}
	g.log.Warn("external port refused ping, opening own tunnel", "alias", a.Name, "local_port", port)
	return g.openTunnel(a, true)
}

// openTunnel opens or reuses the alias's own tunnel.
func (g *Gate) openTunnel(a *config.Alias, forceFree bool) (route, error) {
	port, spawned, err := g.tunnels.Open(a.Name, forceFree)
	if err != nil {
		return route{}, err
	}
	return localRoute(viaTunnel, port, spawned), nil
}

// connectError logs a failed connect and describes where it was going.
func (g *Gate) connectError(a *config.Alias, rt route, dbName string, took time.Duration, cause error) error {
	target := "addr=" + rt.addr
	attrs := []any{"alias", a.Name, "database", dbName, "addr", rt.addr, "via", rt.Via, "duration", took}
	// MySQL's own messages can quote data: log only their codes.
	var sqlErr *mysql.MySQLError
	if errors.As(cause, &sqlErr) {
		attrs = append(attrs, "mysql_code", sqlErr.Number, "sqlstate", string(sqlErr.SQLState[:]))
	} else {
		attrs = append(attrs, "error", cause)
	}
	if rt.Via == viaTunnel {
		remote := net.JoinHostPort(a.Tunnel.RemoteHost, strconv.Itoa(a.Tunnel.RemotePort))
		// Give ssh a moment to report a refused forward.
		time.Sleep(100 * time.Millisecond)
		stderr := g.tunnels.Stderr(a.Name)
		if rt.spawned && sqlErr == nil {
			g.tunnels.Discard(a.Name)
		}
		target = fmt.Sprintf("local=%s remote=%s via ssh %s; ssh stderr: %q", rt.addr, remote, a.Tunnel.SSHHost, stderr)
		attrs = append(attrs, "remote", remote, "ssh_host", a.Tunnel.SSHHost)
	}
	g.log.Error("mysql connect failed", attrs...)
	return fmt.Errorf("alias %q: could not connect to database %q (%s): %w", a.Name, dbName, target, cause)
}

// connectorConfig is the driver configuration of an alias at addr.
func (g *Gate) connectorConfig(a *config.Alias, addr, dbName string) *mysql.Config {
	cfg := mysql.NewConfig()
	cfg.User = a.User
	cfg.Passwd = a.Password
	cfg.Net = "tcp"
	cfg.Addr = addr
	cfg.DBName = dbName
	cfg.ParseTime = true
	cfg.Timeout = 5 * time.Second
	cfg.Logger = driverLogger{log: g.log, alias: a.Name}
	return cfg
}

// probe makes exactly one attempt: database/sql would silently retry.
func (g *Gate) probe(a *config.Alias, addr, dbName string) error {
	connector, err := mysql.NewConnector(g.connectorConfig(a, addr, dbName))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := connector.Connect(ctx)
	if err != nil {
		return err
	}
	return conn.Close()
}

// ping logs in without selecting a database, so a wrong database name does not
// look like a dead port.
func (g *Gate) ping(a *config.Alias, addr string) error { return g.probe(a, addr, "") }

// connect checks the login once, then returns a lazily filled pool.
func (g *Gate) connect(a *config.Alias, addr, dbName string) (*sql.DB, error) {
	if err := g.probe(a, addr, dbName); err != nil {
		return nil, err
	}
	connector, err := mysql.NewConnector(g.connectorConfig(a, addr, dbName))
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(10 * time.Minute)
	return db, nil
}

// ClosePools closes the pools of one alias, or all of them when alias is "",
// and returns the aliases that had one.
func (g *Gate) ClosePools(alias string) []string {
	g.poolsMu.Lock()
	defer g.poolsMu.Unlock()
	closed := map[string]bool{}
	for k, p := range g.pools {
		name, _, _ := strings.Cut(k, "\x00")
		if alias == "" || name == alias {
			p.db.Close()
			delete(g.pools, k)
			closed[name] = true
		}
	}
	names := []string{}
	for _, name := range g.cfg.AliasNames() {
		if closed[name] {
			names = append(names, name)
		}
	}
	return names
}
