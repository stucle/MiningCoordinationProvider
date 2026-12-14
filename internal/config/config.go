// Package config loads config.toml, the optional .env file and the credential
// files. Precedence: process env, then .env, then the files, then defaults.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Alias modes, module names and defaults.
const (
	ModeRead = "read"
	ModeEdit = "edit"

	ModuleTunnel = "tunnel"
	ModuleGate   = "mysql-gate"

	DefaultPath = "~/.config/mysql-access/config.toml"

	defaultEnvFile        = ".env" // next to config.toml
	defaultCredentialFile = "~/.config/mysql/mysql.conf"
	defaultSSHConfig      = "~/.ssh/config"
	defaultKeyDir         = "~/.ssh"
	defaultTunnelLog      = "~/.local/state/mysql-access/tunnel.log"
	defaultGateLog        = "~/.local/state/mysql-access/mysql-gate.log"
	defaultPort           = 3306
	DefaultTimeout        = 15 * time.Second
)

var (
	aliasRe = regexp.MustCompile(`^[A-Za-z0-9_\-]{1,64}$`)
	// IdentRe guards database names.
	IdentRe = regexp.MustCompile(`^[A-Za-z0-9_$\-]{1,64}$`)
)

// Config is the validated, immutable result of Load.
type Config struct {
	Modules      []string
	TunnelLog    string
	GateLog      string
	DefaultAlias string
	Aliases      map[string]*Alias
}

// Alias is one datasource. It holds the password: never marshal or log it.
// The MySQL fields are filled only when the mysql-gate module is enabled.
type Alias struct {
	Name     string
	Mode     string
	Host     string // used when Tunnel is nil
	Port     int    // used when Tunnel is nil
	User     string
	Password string
	Database string  // optional
	Tunnel   *Tunnel // nil: connect to Host:Port directly
}

// Tunnel is the resolved ssh forward of one alias.
type Tunnel struct {
	SSHHost       string
	SSHUser       string // empty: ssh config decides
	SSHConfig     string
	IdentityPath  string // empty: ssh config decides
	LocalPort     int    // 0: pick a free port
	RemoteHost    string // MySQL address as seen from the tunnel's far end
	RemotePort    int
	Timeout       time.Duration
	TrustExternal bool // allow writes through a port this process did not open
}

// Enabled reports whether the module's tools are exposed.
func (c *Config) Enabled(module string) bool { return slices.Contains(c.Modules, module) }

// AliasNames returns the alias names, sorted.
func (c *Config) AliasNames() []string {
	names := make([]string, 0, len(c.Aliases))
	for n := range c.Aliases {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// HasEditAlias reports whether any alias allows writes.
func (c *Config) HasEditAlias() bool {
	for _, a := range c.Aliases {
		if a.Mode == ModeEdit {
			return true
		}
	}
	return false
}

// fileConfig mirrors config.toml.
type fileConfig struct {
	DefaultAlias string               `toml:"default_alias"`
	Modules      []string             `toml:"modules"`
	EnvFile      string               `toml:"env_file"`
	Tunnel       fileLog              `toml:"tunnel"`
	Gate         fileLog              `toml:"mysql_gate"`
	Alias        map[string]fileAlias `toml:"alias"`
}

// fileLog is the log section of one module.
type fileLog struct {
	LogPath string `toml:"log_path"`
}

// fileAlias is one [alias.<name>] section.
type fileAlias struct {
	CredentialFile   string      `toml:"credential_file"`
	CredentialPrefix string      `toml:"credential_prefix"`
	Mode             string      `toml:"mode"`
	Tunnel           *fileTunnel `toml:"tunnel"`
}

// fileTunnel is one [alias.<name>.tunnel] section. LocalPort is a number or
// "auto".
type fileTunnel struct {
	SSHHost       string `toml:"ssh_host"`
	SSHUser       string `toml:"ssh_user"`
	SSHConfig     string `toml:"ssh_config"`
	KeyDir        string `toml:"key_dir"`
	Identity      string `toml:"identity"`
	LocalPort     any    `toml:"local_port"`
	RemoteHost    string `toml:"remote_host"`
	RemotePort    int    `toml:"remote_port"`
	Timeout       string `toml:"timeout"`
	TrustExternal bool   `toml:"trust_external"`
}

// env looks a name up in the process environment, then in the .env file. An
// empty value counts as unset.
type env struct{ file map[string]string }

// get returns the value of name, or "" when it is unset.
func (e env) get(name string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return e.file[name]
}

// or is get with a fallback for unset names.
func (e env) or(name, fallback string) string {
	if v := e.get(name); v != "" {
		return v
	}
	return fallback
}

// envToken is the form of an alias name used inside variable names.
func envToken(alias string) string {
	return strings.ToUpper(strings.ReplaceAll(alias, "-", "_"))
}

// Load reads and validates everything, reporting all alias errors at once.
func Load(path string) (*Config, error) {
	path = ExpandHome(path)
	if err := checkPrivate(path); err != nil {
		return nil, err
	}
	var fc fileConfig
	md, err := toml.DecodeFile(path, &fc)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if extra := md.Undecoded(); len(extra) > 0 {
		return nil, fmt.Errorf("%s: unknown keys: %v", path, extra)
	}
	if len(fc.Alias) == 0 {
		return nil, fmt.Errorf("%s: no [alias.<name>] section", path)
	}

	baseDir := filepath.Dir(path)
	envPath := resolve(baseDir, firstOf(fc.EnvFile, defaultEnvFile))
	envFile, err := readPrivateConf(envPath, fc.EnvFile == "")
	if err != nil {
		return nil, fmt.Errorf("env file: %w", err)
	}
	e := env{file: envFile}

	cfg := &Config{
		Modules:      fc.Modules,
		TunnelLog:    resolve(baseDir, e.or("TUNNEL_LOG_PATH", firstOf(fc.Tunnel.LogPath, defaultTunnelLog))),
		GateLog:      resolve(baseDir, e.or("MYSQL_GATE_LOG_PATH", firstOf(fc.Gate.LogPath, defaultGateLog))),
		DefaultAlias: fc.DefaultAlias,
		Aliases:      map[string]*Alias{},
	}
	if v := e.get("MCP_MODULES"); v != "" {
		cfg.Modules = strings.Split(v, ",")
	}
	if len(cfg.Modules) == 0 {
		cfg.Modules = []string{ModuleTunnel, ModuleGate}
	}
	var errs []error
	for i, m := range cfg.Modules {
		cfg.Modules[i] = strings.TrimSpace(m)
		if cfg.Modules[i] != ModuleTunnel && cfg.Modules[i] != ModuleGate {
			errs = append(errs, fmt.Errorf("unknown module %q (want %s or %s)", cfg.Modules[i], ModuleTunnel, ModuleGate))
		}
	}

	names := make([]string, 0, len(fc.Alias))
	for n := range fc.Alias {
		names = append(names, n)
	}
	slices.Sort(names)

	l := &loader{env: e, baseDir: baseDir, gate: cfg.Enabled(ModuleGate), creds: map[string]map[string]string{}}
	tokens := map[string]string{}
	fixedPorts := map[int]string{}
	for _, name := range names {
		a, aliasErrs := l.alias(name, fc.Alias[name])
		for _, err := range aliasErrs {
			errs = append(errs, fmt.Errorf("alias %q: %w", name, err))
		}
		if other, ok := tokens[envToken(name)]; ok {
			errs = append(errs, fmt.Errorf("alias %q: shares environment variable names with alias %q", name, other))
		}
		tokens[envToken(name)] = name
		// Only ports written for one alias must differ; the shared default is
		// resolved at run time by moving to a free port.
		if ft := fc.Alias[name].Tunnel; ft != nil && ft.LocalPort != nil && a.Tunnel != nil && a.Tunnel.LocalPort != 0 {
			if other, ok := fixedPorts[a.Tunnel.LocalPort]; ok {
				errs = append(errs, fmt.Errorf("alias %q: local_port %d is already used by alias %q", name, a.Tunnel.LocalPort, other))
			}
			fixedPorts[a.Tunnel.LocalPort] = name
		}
		cfg.Aliases[name] = a
	}

	switch {
	case cfg.DefaultAlias == "" && len(names) == 1:
		cfg.DefaultAlias = names[0]
	case cfg.DefaultAlias == "":
		errs = append(errs, errors.New("default_alias is required when there is more than one alias"))
	case cfg.Aliases[cfg.DefaultAlias] == nil:
		errs = append(errs, fmt.Errorf("default_alias %q is not a configured alias", cfg.DefaultAlias))
	}

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return cfg, nil
}

// firstOf returns the first non-empty value.
func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// resolve expands "~" and anchors a relative path at the config folder.
func resolve(baseDir, p string) string {
	p = ExpandHome(p)
	if !filepath.IsAbs(p) {
		p = filepath.Join(baseDir, p)
	}
	return p
}

// loader holds what is shared while the aliases are resolved.
type loader struct {
	env     env
	baseDir string
	gate    bool
	creds   map[string]map[string]string
}

// alias resolves one datasource. It collects every error instead of stopping
// at the first one.
func (l *loader) alias(name string, fa fileAlias) (*Alias, []error) {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	a := &Alias{Name: name, Mode: firstOf(fa.Mode, ModeRead)}
	if !aliasRe.MatchString(name) {
		fail("invalid alias name (allowed: letters, digits, _ and -)")
	}
	if a.Mode != ModeRead && a.Mode != ModeEdit {
		fail("invalid mode %q (want read|edit)", a.Mode)
		a.Mode = ModeRead
	}

	tunnelled := fa.Tunnel != nil || l.tunnelEnv(name, "SSH_HOST") != ""

	// Address of MySQL, also the default far end of the tunnel.
	var host, port string
	if l.gate {
		credFile := resolve(l.baseDir, firstOf(fa.CredentialFile, defaultCredentialFile))
		kv, ok := l.creds[credFile]
		if !ok {
			var err error
			kv, err = readPrivateConf(credFile, fa.CredentialFile == "")
			if err != nil {
				fail("credential file: %w", err)
				kv = map[string]string{}
			} else {
				l.creds[credFile] = kv
			}
		}
		prefix := firstOf(fa.CredentialPrefix, "mysql."+name)
		lookup := func(field string) (string, bool) {
			if v := l.env.get("MYSQL_" + envToken(name) + "_" + strings.ToUpper(field)); v != "" {
				return v, true
			}
			v, present := kv[prefix+"."+field]
			return v, present
		}
		require := func(field string, allowEmpty bool) string {
			v, present := lookup(field)
			if !present || (v == "" && !allowEmpty) {
				fail("missing %s.%s in %s (or MYSQL_%s_%s)", prefix, field, credFile, envToken(name), strings.ToUpper(field))
			}
			return v
		}
		a.User = require("user", false)
		a.Password = require("password", true)
		a.Database, _ = lookup("database")
		if a.Database != "" && !IdentRe.MatchString(a.Database) {
			fail("%s.database is not a valid database name", prefix)
		}
		if tunnelled {
			host, _ = lookup("host")
			port, _ = lookup("port")
		} else {
			host = require("host", false)
			port = require("port", false)
			a.Host = host
			if port != "" {
				n, err := parsePort(port)
				if err != nil {
					fail("%s.port: %w", prefix, err)
				}
				a.Port = n
			}
		}
	}

	if tunnelled {
		var ft fileTunnel
		if fa.Tunnel != nil {
			ft = *fa.Tunnel
		}
		t, tunnelErrs := l.tunnel(name, ft, host, port)
		for _, err := range tunnelErrs {
			fail("tunnel: %w", err)
		}
		a.Tunnel = t
	}
	return a, errs
}

// tunnelEnv looks up TUNNEL_<ALIAS>_<field>, then TUNNEL_<field>.
func (l *loader) tunnelEnv(alias, field string) string {
	return firstOf(l.env.get("TUNNEL_"+envToken(alias)+"_"+field), l.env.get("TUNNEL_"+field))
}

// parsePort parses a TCP port number.
func parsePort(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, errors.New("must be a number from 1 to 65535")
	}
	return n, nil
}

// tunnel resolves the ssh forward of one alias. dbHost and dbPort come from
// the credentials and are the default remote end.
func (l *loader) tunnel(alias string, ft fileTunnel, dbHost, dbPort string) (*Tunnel, []error) {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	pick := func(field, fromFile string) string { return firstOf(l.tunnelEnv(alias, field), fromFile) }

	t := &Tunnel{
		SSHHost:       pick("SSH_HOST", ft.SSHHost),
		SSHUser:       pick("SSH_USER", ft.SSHUser),
		SSHConfig:     ExpandHome(firstOf(pick("SSH_CONFIG", ft.SSHConfig), defaultSSHConfig)),
		RemoteHost:    firstOf(pick("REMOTE_HOST", ft.RemoteHost), dbHost, "127.0.0.1"),
		RemotePort:    defaultPort,
		LocalPort:     defaultPort,
		Timeout:       DefaultTimeout,
		TrustExternal: ft.TrustExternal,
	}
	if t.SSHHost == "" || strings.HasPrefix(t.SSHHost, "-") {
		fail("ssh_host is required and must not start with '-' (config.toml or TUNNEL_%s_SSH_HOST)", envToken(alias))
	}
	if strings.HasPrefix(t.SSHUser, "-") {
		fail("ssh_user must not start with '-'")
	}
	if _, err := os.Stat(t.SSHConfig); err != nil {
		fail("ssh_config: %w", err)
	}

	keyDirSet := pick("KEY_DIR", ft.KeyDir)
	identity := pick("IDENTITY", ft.Identity)
	keyDir := ExpandHome(firstOf(keyDirSet, defaultKeyDir))
	if keyDirSet != "" || identity != "" {
		if st, err := os.Stat(keyDir); err != nil {
			fail("key_dir: %w", err)
		} else if !st.IsDir() {
			fail("key_dir %s is not a directory", keyDir)
		}
	}
	if identity != "" {
		if filepath.Base(identity) != identity {
			fail("identity must be a file name inside key_dir")
		}
		t.IdentityPath = filepath.Join(keyDir, identity)
		// Stat only: the key content is never read here.
		if st, err := os.Stat(t.IdentityPath); err != nil {
			fail("identity: %w", err)
		} else if p := st.Mode().Perm(); !st.Mode().IsRegular() || (p != 0o600 && p != 0o400) {
			fail("identity %s must be a file with mode 0600 or 0400", t.IdentityPath)
		}
	}

	local := l.tunnelEnv(alias, "LOCAL_PORT")
	if local == "" {
		switch v := ft.LocalPort.(type) {
		case nil:
		case string:
			local = v
		case int64:
			local = strconv.FormatInt(v, 10)
		default:
			local = "invalid"
		}
	}
	switch local {
	case "":
	case "auto":
		t.LocalPort = 0
	default:
		n, err := parsePort(local)
		if err != nil {
			fail(`local_port must be "auto" or a port number`)
		}
		t.LocalPort = n
	}

	remote := l.tunnelEnv(alias, "REMOTE_PORT")
	if remote == "" && ft.RemotePort != 0 {
		remote = strconv.Itoa(ft.RemotePort)
	}
	if remote = firstOf(remote, dbPort); remote != "" {
		n, err := parsePort(remote)
		if err != nil {
			fail("remote_port: %w", err)
		}
		t.RemotePort = n
	}

	if v := pick("TIMEOUT", ft.Timeout); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			fail("timeout must be a positive duration such as \"15s\"")
		} else {
			t.Timeout = d
		}
	}
	if v := l.tunnelEnv(alias, "TRUST_EXTERNAL"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			fail("trust_external must be true or false")
		}
		t.TrustExternal = b
	}
	return t, errs
}
