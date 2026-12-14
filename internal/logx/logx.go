// Package logx builds logfmt loggers that write to stderr and, optionally, a
// private log file. stdout belongs to the protocol. Never log passwords, ssh
// argv, query text or SQL error messages (they can quote row data).
package logx

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
)

// New returns a logger tagged with the module name.
func New(w io.Writer, module string) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, nil)).With("app", "mysql-access", "module", module)
}

// Open appends to path (mode 0600) in addition to stderr.
func Open(path, module string) (*slog.Logger, io.Closer, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, nil, err
	}
	return New(io.MultiWriter(os.Stderr, f), module), f, nil
}
