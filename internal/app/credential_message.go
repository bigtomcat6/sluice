package app

import (
	"fmt"

	"sluice/internal/credentials"
)

// credentialFailureMessage is shared by the switch edge and offline diagnostics.
// Callers supply only a Graph-validated provider ID/reference and a SafeReason
// category. Original reference spelling is retained; no key or raw error enters.
func credentialFailureMessage(provider string, ref credentials.Ref, category string) string {
	var reference string
	switch ref.Kind {
	case credentials.KindEnv:
		reference = "{env:" + ref.Env + "}"
	case credentials.KindFile:
		reference = "{file:" + ref.Path + "}"
	case credentials.KindOpenCode:
		reference = "{opencode:" + ref.ProviderID + "}"
	default:
		return "credential is unavailable"
	}
	reason := "credential is unavailable"
	switch category {
	case credentials.CodeMissing:
		switch ref.Kind {
		case credentials.KindEnv:
			reason = "environment variable is missing or empty"
		case credentials.KindFile:
			reason = "credential file is missing"
		case credentials.KindOpenCode:
			// SafeReason intentionally collapses file-missing and entry-missing.
			reason = "auth file or API-key entry is missing"
		}
	case credentials.CodePermissionDenied:
		reason = "credential source is not readable or its permissions are not private"
	case credentials.CodeFileInvalid:
		reason = "credential source is invalid or does not contain a valid API key"
	case credentials.CodeTypeNotSupported:
		reason = "credential type is not supported; an API-key entry is required"
	}
	return fmt.Sprintf("provider %s %s: %s", provider, reference, reason)
}
