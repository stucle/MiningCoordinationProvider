package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string, mode os.FileMode) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

const testCreds = `mysql.dev.host=127.0.0.1
mysql.dev.port=3306
mysql.dev.user=u
mysql.dev.password=s3cret-value
mysql.dev.database=app
mysql.uat.host=db.internal
mysql.uat.port=3307
mysql.uat.user=u
mysql.uat.password=
`

// load writes a config.toml next to a mysql.conf and loads it.
func load(t *testing.T, toml string) (*Config, error) {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "mysql.conf"), testCreds, 0o600)
	writeFile(t, filepath.Join(dir, "key.pem"), "not a real key", 0o600)
	writeFile(t, filepath.Join(dir, "open.pem"), "not a real key", 0o644)
	writeFile(t, filepath.Join(dir, "ssh_config"), "", 0o600)
	toml = strings.ReplaceAll(toml, "DIR", dir)
	return Load(writeFile(t, filepath.Join(dir, "config.toml"), toml, 0o600))
}

const devAlias = "[alias.dev]\ncredential_file=\"mysql.conf\"\n"
const uatAlias = "[alias.uat]\ncredential_file=\"mysql.conf\"\n"

func tunnelTOML(alias, extra string) string {
	return "[alias." + alias + ".tunnel]\nssh_host=\"h\"\nssh_config=\"DIR/ssh_config\"\nkey_dir=\"DIR\"\n" + extra + "\n"
}

func TestParseConf(t *testing.T) {
	path := writeFile(t, filepath.Join(t.TempDir(), "c"), strings.Join([]string{
		"# comment", "", "a=maverick   # trailing", `b=" x # y "`, "c='q'  # note", "d=pa#ss=word", "e=",
	}, "\n"), 0o600)
	got, err := parseConf(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a": "maverick", "b": " x # y ", "c": "q", "d": "pa#ss=word", "e": ""}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	for name, content := range map[string]string{
		"duplicate": "a=1\na=2", "no equals": "s3cret", "open quote": `a="s3cret`, "after quote": `a="s3cret"x`,
	} {
		_, err := parseConf(writeFile(t, path, content, 0o600))
		if err == nil {
			t.Errorf("%s: expected error", name)
		} else if strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: error leaks line content: %v", name, err)
		}
	}
}

func TestLoad(t *testing.T) {
	cfg, err := load(t, "default_alias=\"uat\"\n"+devAlias+uatAlias+"mode=\"edit\"\n"+
		tunnelTOML("dev", `identity="key.pem"`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultAlias != "uat" || !cfg.HasEditAlias() || cfg.Aliases["dev"].Mode != ModeRead {
		t.Errorf("unexpected config: default=%s", cfg.DefaultAlias)
	}
	tun := cfg.Aliases["dev"].Tunnel
	if tun.LocalPort != 3306 || tun.RemotePort != 3306 || tun.Timeout != DefaultTimeout {
		t.Errorf("unexpected tunnel defaults: %+v", tun)
	}

	cfg, err = load(t, devAlias)
	if err != nil || cfg.DefaultAlias != "dev" || cfg.HasEditAlias() {
		t.Errorf("single alias should be the default and read-only: %v", err)
	}
}

func TestRelativeLogPathFollowsConfigDir(t *testing.T) {
	cfg, err := load(t, "[tunnel]\nlog_path=\"log/tunnel.log\"\n"+devAlias)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(cfg.TunnelLog) || !strings.HasSuffix(cfg.TunnelLog, filepath.Join("log", "tunnel.log")) {
		t.Errorf("tunnel log = %s", cfg.TunnelLog)
	}
}

func TestEnvOverrides(t *testing.T) {
	t.Setenv("TUNNEL_SSH_HOST", "from-global")
	t.Setenv("TUNNEL_DEV_LOCAL_PORT", "auto")
	t.Setenv("MYSQL_DEV_USER", "from-env")
	cfg, err := load(t, devAlias+tunnelTOML("dev", `local_port=13306`))
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Aliases["dev"]
	if a.User != "from-env" || a.Tunnel.SSHHost != "from-global" || a.Tunnel.LocalPort != 0 {
		t.Errorf("env did not override the files: %+v", a.Tunnel)
	}
}

func TestLoadErrors(t *testing.T) {
	two := "default_alias=\"dev\"\n" + devAlias + uatAlias
	cases := map[string]struct{ toml, want string }{
		"no default":       {devAlias + uatAlias, "default_alias is required"},
		"unknown default":  {"default_alias=\"prod\"\n" + devAlias, "not a configured alias"},
		"unknown key":      {devAlias + "pasword=\"x\"\n", "unknown keys"},
		"missing creds":    {"[alias.prod]\ncredential_file=\"mysql.conf\"\n", "missing mysql.prod.password"},
		"bad mode":         {devAlias + "mode=\"write\"\n", "invalid mode"},
		"missing key file": {devAlias + tunnelTOML("dev", `identity="nope.pem"`), "identity"},
		"wide key perms":   {devAlias + tunnelTOML("dev", `identity="open.pem"`), "0600 or 0400"},
		"bad local_port":   {devAlias + tunnelTOML("dev", `local_port="any"`), "local_port"},
		"port too big":     {devAlias + tunnelTOML("dev", `local_port=70000`), "local_port"},
		"shared port": {two + tunnelTOML("dev", `local_port=13306`) + tunnelTOML("uat", `local_port=13306`),
			"already used"},
	}
	for name, c := range cases {
		_, err := load(t, c.toml)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", name, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: error leaks password", name)
		}
	}
}

func TestWidePermsRejected(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, filepath.Join(dir, "config.toml"), devAlias, 0o644)
	if _, err := Load(path); err == nil {
		t.Error("readable config.toml accepted")
	}
	writeFile(t, filepath.Join(dir, "mysql.conf"), testCreds, 0o640)
	writeFile(t, path, devAlias, 0o600)
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("readable mysql.conf accepted: %v", err)
	}
}
