package tunnel

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"

	"mysql-access/internal/config"
	"mysql-access/internal/mcp"
)

const (
	defaultLogLines = 50
	maxLogLines     = 500
	maxLogReadBytes = 256 * 1024
)

// Module exposes the tunnel tools.
type Module struct {
	cfg     *config.Config
	manager *Manager
}

// NewModule returns the tunnel tools backed by manager.
func NewModule(cfg *config.Config, manager *Manager) *Module {
	return &Module{cfg: cfg, manager: manager}
}

// Logger returns the tunnel log.
func (mod *Module) Logger() *slog.Logger { return mod.manager.log }

// LogAlias names the alias a tunnel call acts on.
func (mod *Module) LogAlias(tool, alias string) string {
	switch {
	case alias != "":
		return alias
	case tool == "tunnel_enable":
		return mod.cfg.DefaultAlias
	}
	return "*"
}

// Tools lists the tunnel tools.
func (mod *Module) Tools() []mcp.Tool {
	alias := func(desc string) map[string]any { return mcp.StringProp(desc) }
	return []mcp.Tool{
		{
			Name:        "tunnel_enable",
			Description: "Open the SSH tunnel of an alias without connecting to MySQL. Uses a free local port when the configured one is busy.",
			InputSchema: mcp.Schema(map[string]any{"alias": alias("Alias to open. Defaults to the default alias.")}),
		},
		{
			Name:        "tunnel_drop",
			Description: "Level 2 shutdown: close the alias's database pools, then the SSH tunnel THIS server opened. Omit alias to drop all. Never closes a tunnel it did not open.",
			InputSchema: mcp.Schema(map[string]any{"alias": alias("Alias to drop. Omit for all.")}),
		},
		{
			Name:        "tunnel_status",
			Description: "Report each alias's tunnel: state (open, external, closed, direct), pid, local_port, remote, uptime, last error.",
			InputSchema: mcp.Schema(map[string]any{"alias": alias("Alias to report. Omit for all.")}),
		},
		{
			Name:        "tunnel_log",
			Description: "Show the latest lines of the tunnel log, including ssh messages.",
			InputSchema: mcp.Schema(map[string]any{
				"alias": alias("Only lines of this alias. Omit for all."),
				"lines": mcp.IntProp("Number of lines (default 50, max 500)."),
			}),
		},
	}
}

// Call runs one tunnel tool.
func (mod *Module) Call(name string, args map[string]any) (any, error) {
	alias, err := mcp.OptionalAlias(args)
	if err != nil {
		return nil, err
	}
	if alias != "" && mod.cfg.Aliases[alias] == nil {
		return nil, fmt.Errorf("unknown alias %q (configured: %s)", alias, strings.Join(mod.cfg.AliasNames(), ", "))
	}
	names := mod.cfg.AliasNames()
	if alias != "" {
		names = []string{alias}
	}

	switch name {
	case "tunnel_enable":
		if alias == "" {
			alias = mod.cfg.DefaultAlias
		}
		if _, _, err := mod.manager.Open(alias, false); err != nil {
			return nil, err
		}
		return mod.manager.Info(alias), nil
	case "tunnel_drop":
		dropped := []string{}
		for _, n := range names {
			if mod.manager.Drop(n) {
				dropped = append(dropped, n)
			}
		}
		if len(dropped) == 0 {
			return nil, fmt.Errorf("no tunnel owned by this server for %s; refusing to close an external tunnel", strings.Join(names, ", "))
		}
		return map[string]any{"dropped": dropped}, nil
	case "tunnel_status":
		list := []map[string]any{}
		for _, n := range names {
			list = append(list, mod.manager.Info(n))
		}
		return map[string]any{"tunnels": list}, nil
	case "tunnel_log":
		limit := defaultLogLines
		if v, ok := args["lines"].(float64); ok && v >= 1 {
			limit = int(min(v, maxLogLines))
		}
		lines, err := tailLog(mod.cfg.TunnelLog, alias, limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"log_path": mod.cfg.TunnelLog, "lines": lines}, nil
	}
	return nil, fmt.Errorf("unknown tool: %s", name)
}

// tailLog returns the last matching lines from the end of the log file.
func tailLog(path, alias string, limit int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	offset := max(st.Size()-maxLogReadBytes, 0)
	data, err := io.ReadAll(io.NewSectionReader(f, offset, maxLogReadBytes))
	if err != nil {
		return nil, err
	}
	all := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if offset > 0 && len(all) > 0 {
		all = all[1:] // partial first line
	}
	out := []string{}
	for _, line := range all {
		if line == "" || (alias != "" && !slices.Contains(strings.Fields(line), "alias="+alias)) {
			continue
		}
		out = append(out, line)
	}
	return out[max(len(out)-limit, 0):], nil
}
