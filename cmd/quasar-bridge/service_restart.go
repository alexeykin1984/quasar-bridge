package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"

	"quasarbridge/internal/update"
)

func restartBridge(configPath string) func(context.Context) (any, error) {
	return func(ctx context.Context) (any, error) {
		if runtime.GOOS != "android" || os.Getenv("QUASAR_STATION1_SUPERVISED") != "1" {
			return update.New(configPath).Restart(ctx)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		marker := filepath.Join(filepath.Dir(configPath), "restart-request")
		file, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		if err := file.Close(); err != nil {
			_ = os.Remove(marker)
			return nil, err
		}
		return update.RestartResult{Status: "scheduled", Message: "Quasar Bridge перезапустится через несколько секунд"}, nil
	}
}
