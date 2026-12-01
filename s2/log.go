package s2

import "log/slog"

func logInfo(logger *slog.Logger, msg string, attrs ...any) {
	if logger == nil {
		return
	}
	logger.Info(msg, attrs...)
}

// logDebug logs at debug level, the most an SDK error may be logged at, since
// the caller sees it through the call that failed (spec E8).
func logDebug(logger *slog.Logger, msg string, attrs ...any) {
	if logger == nil {
		return
	}

	logger.Debug(msg, attrs...)
}
