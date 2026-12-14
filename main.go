// Command mysql-access is an MCP server (stdio) with two modules: "tunnel"
// manages SSH tunnels and "mysql-gate" reaches MySQL datasources by alias.
package main

import (
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"mysql-access/internal/config"
	"mysql-access/internal/logx"
	"mysql-access/internal/mcp"
	"mysql-access/internal/mysqlgate"
	"mysql-access/internal/tunnel"
)

func main() {
	configFlag := flag.String("config", config.DefaultPath, "Path to config.toml")
	flag.Parse()
	slog.SetDefault(logx.New(os.Stderr, "main"))

	cfg, err := config.Load(*configFlag)
	if err != nil {
		slog.Error("invalid configuration", "config", *configFlag, "error", err)
		os.Exit(2)
	}

	// The tunnel manager and its log exist even when the tunnel tools are off:
	// mysql-gate opens tunnels through it.
	tunnelLog, tunnelFile, err := logx.Open(cfg.TunnelLog, config.ModuleTunnel)
	if err != nil {
		slog.Error("cannot open tunnel log", "path", cfg.TunnelLog, "error", err)
		os.Exit(2)
	}
	defer tunnelFile.Close()
	manager := tunnel.NewManager(cfg, tunnelLog)

	var modules []mcp.Module
	var gate *mysqlgate.Gate
	if cfg.Enabled(config.ModuleTunnel) {
		modules = append(modules, tunnel.NewModule(cfg, manager))
	}
	if cfg.Enabled(config.ModuleGate) {
		gateLog, gateFile, err := logx.Open(cfg.GateLog, config.ModuleGate)
		if err != nil {
			slog.Error("cannot open mysql-gate log", "path", cfg.GateLog, "error", err)
			os.Exit(2)
		}
		defer gateFile.Close()
		gate = mysqlgate.New(cfg, manager, gateLog)
		modules = append(modules, gate)
	}
	slog.Info("started", "modules", cfg.Modules, "aliases", cfg.AliasNames(), "default_alias", cfg.DefaultAlias)

	// Tunnels first: a pool lock may be held by a request waiting on ssh.
	shutdown := func() {
		manager.Shutdown()
		if gate != nil {
			gate.ClosePools("")
		}
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-sigCh
		shutdown()
		os.Exit(0)
	}()
	defer shutdown()

	if err := mcp.NewServer(os.Stdout, modules...).Serve(os.Stdin); err != nil {
		slog.Error("stdin read failed", "error", err)
	}
}
