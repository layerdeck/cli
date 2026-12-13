package printhook

import (
	"time"

	"github.com/layerdeck/cli/internal/config"
)

// SwitchServer is --server for `layerdeck config set server`: the same
// switch, saved, with the old server's token, pending link and saved items
// dropped. It returns the config now in use.
func SwitchServer(server string) (config.Config, error) {
	cfg, err := config.Load()
	if err != nil {
		return cfg, err
	}
	return setServer(cfg, server, false, time.Time{})
}
