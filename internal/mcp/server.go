// Package mcp is a minimal stdio JSON-RPC server that dispatches tool calls to
// modules.
package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Tool is one MCP tool definition.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Module contributes tools. Call returns a value that is sent back as JSON.
type Module interface {
	Tools() []Tool
	Call(name string, args map[string]any) (any, error)
	Logger() *slog.Logger
	// LogAlias names the alias a call acts on, "*" for all of them.
	LogAlias(tool, alias string) string
}

// Schema builds an object input schema.
func Schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

// StringProp describes a string argument.
func StringProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

// IntProp describes an integer argument.
func IntProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

// StringArg returns the trimmed string argument, or "".
func StringArg(args map[string]any, name string) string {
	v, _ := args[name].(string)
	return strings.TrimSpace(v)
}

// OptionalAlias is like StringArg for "alias", but a non-string value is an
// error rather than a silent fall back to another datasource.
func OptionalAlias(args map[string]any) (string, error) {
	if v, present := args["alias"]; present && v != nil {
		if _, ok := v.(string); !ok {
			return "", errors.New("alias must be a string")
		}
	}
	return StringArg(args, "alias"), nil
}

const shutdownTool = "shutdown"

// Server serves the tools of its modules over stdio.
type Server struct {
	modules []Module
	out     io.Writer
}

// NewServer returns a server that writes responses to out.
func NewServer(out io.Writer, modules ...Module) *Server {
	return &Server{modules: modules, out: out}
}

// request is an incoming JSON-RPC message; notifications have no ID.
type request struct {
	ID     any             `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// response is an outgoing JSON-RPC message.
type response struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id"`
	Result  any       `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type contentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content []contentItem `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// Serve handles requests one at a time until stdin closes or the shutdown tool
// is called.
func (s *Server) Serve(in io.Reader) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), 10*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			s.sendError(nil, -32700, "Parse error: "+err.Error())
			continue
		}
		if s.handle(&req) {
			return nil
		}
	}
	return scanner.Err()
}

// handle reports true when the server must stop.
func (s *Server) handle(req *request) bool {
	switch req.Method {
	case "initialize":
		s.send(req.ID, map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "mysql-access", "version": "3.0.0"},
		})
	case "notifications/initialized":
	case "ping":
		s.send(req.ID, map[string]any{})
	case "tools/list":
		s.send(req.ID, map[string]any{"tools": s.tools()})
	case "tools/call":
		var call struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &call); err != nil {
			s.sendError(req.ID, -32602, "Invalid params: "+err.Error())
			return false
		}
		if call.Name == shutdownTool {
			s.sendText(req.ID, "Shutting down: closing database pools and tunnels, then exiting. Reconnect with /mcp.", false)
			return true
		}
		text, err := s.call(req.ID, call.Name, call.Arguments)
		if err != nil {
			s.sendText(req.ID, "Error: "+err.Error(), true)
			return false
		}
		s.sendText(req.ID, text, false)
	default:
		if req.ID != nil {
			s.sendError(req.ID, -32601, fmt.Sprintf("Method not found: %s", req.Method))
		}
	}
	return false
}

// tools lists the tools of every module, followed by shutdown.
func (s *Server) tools() []Tool {
	tools := []Tool{}
	for _, m := range s.modules {
		tools = append(tools, m.Tools()...)
	}
	return append(tools, Tool{
		Name:        shutdownTool,
		Description: "Level 1 shutdown: close all database pools and every tunnel this server opened, then exit the server process.",
		InputSchema: Schema(map[string]any{}),
	})
}

// call runs a tool in the module that declares it and encodes its result.
func (s *Server) call(id any, name string, args map[string]any) (string, error) {
	if args == nil {
		args = map[string]any{}
	}
	for _, m := range s.modules {
		for _, t := range m.Tools() {
			if t.Name != name {
				continue
			}
			start := time.Now()
			out, err := m.Call(name, args)
			logCall(m.Logger(), id, name, m.LogAlias(name, StringArg(args, "alias")), time.Since(start), err)
			if err != nil {
				return "", err
			}
			data, err := json.MarshalIndent(out, "", "  ")
			return string(data), err
		}
	}
	return "", fmt.Errorf("unknown tool: %s", name)
}

// logCall records one line per call. SQL errors are logged as codes only.
func logCall(log *slog.Logger, id any, tool, alias string, took time.Duration, err error) {
	attrs := []any{"req", id, "tool", tool, "alias", alias, "duration", took}
	var sqlErr *mysql.MySQLError
	switch {
	case err == nil:
		log.Info("tool call", attrs...)
	case errors.As(err, &sqlErr):
		log.Error("tool call failed", append(attrs, "mysql_code", sqlErr.Number, "sqlstate", string(sqlErr.SQLState[:]))...)
	default:
		log.Error("tool call failed", append(attrs, "error", err)...)
	}
}

// write emits one message per line, as the stdio transport requires.
func (s *Server) write(r response) {
	r.JSONRPC = "2.0"
	data, _ := json.Marshal(r)
	fmt.Fprintf(s.out, "%s\n", data)
}

func (s *Server) send(id, result any) { s.write(response{ID: id, Result: result}) }

func (s *Server) sendText(id any, text string, isError bool) {
	s.send(id, toolResult{Content: []contentItem{{Type: "text", Text: text}}, IsError: isError})
}

func (s *Server) sendError(id any, code int, message string) {
	s.write(response{ID: id, Error: &rpcError{Code: code, Message: message}})
}
