package s2

import "log/slog"

// logDebug logs at debug level, the only level the SDK logs at: the caller
// gets errors from the call that failed (spec L2, E8).
func logDebug(logger *slog.Logger, msg string, attrs ...any) {
	if logger == nil {
		return
	}

	logger.Debug(msg, attrs...)
}
