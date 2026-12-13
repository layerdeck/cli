package daemon

import "github.com/layerdeck/cli/internal/logx"

// Logs is logs.get: the daemon's recent log lines (layerdeck run keeps
// the last 1000 with logx.KeepRecent).
func (d *Daemon) Logs(n int, after int) ([]string, int) { return logx.Recent(n, after) }
