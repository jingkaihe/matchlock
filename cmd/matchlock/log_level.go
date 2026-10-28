package main

import (
	"log/slog"

	"github.com/spf13/viper"

	"github.com/jingkaihe/matchlock/internal/logger"
)

// currentLogLevel resolves the configured --log-level/MATCHLOCK_LOG_LEVEL for
// callers that build sandbox options. Startup validation has already rejected
// invalid values, so this falls back to info rather than failing a command.
func currentLogLevel() slog.Level {
	level, err := logger.ParseLevel(viper.GetString("log-level"))
	if err != nil {
		return slog.LevelInfo
	}
	return level
}
