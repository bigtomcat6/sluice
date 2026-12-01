package control

import "sluice/internal/managedselection"

// ManagedErrorResponse is the shared strict error envelope for the additive
// /api/v3/opencode-managed namespace. The handler writes only the stable code
// and a safe message; capabilities, credentials, request bodies and upstream
// prose never appear here.
type ManagedErrorResponse struct {
	Error managedselection.ErrorBody `json:"error"`
}
