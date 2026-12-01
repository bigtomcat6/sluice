//go:build windows

package supervisor

import "context"

// Run is an explicit unsupported stub. Windows keeps the router CLI
// cross-compilable; no PID or named-pipe signal is presented as equivalent.
func Run(context.Context, Options) error {
	return platformErrorUnsupported()
}
