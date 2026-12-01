package store

// IsTerminalFinalizationError reports whether err proves a logical terminal
// outcome for one frozen finalization, so retrying the same metadata can never
// succeed. Transport, busy, timeout, cancellation and shutdown errors stay
// retryable. It shares the completion worker's classifier so the queue and its
// callers cannot disagree about which store errors are terminal.
func IsTerminalFinalizationError(err error) bool {
	return terminalFinalizationError(err)
}
