package credentials

import (
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"
)

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// ParseReference validates reference syntax only; it never reads a source.
func ParseReference(raw, authFile string) (Ref, error) {
	if strings.HasPrefix(raw, "{") && strings.HasSuffix(raw, "}") {
		kind, value, ok := strings.Cut(raw[1:len(raw)-1], ":")
		if ok && !strings.ContainsAny(value, "{}") {
			switch kind {
			case KindEnv:
				if envNameRE.MatchString(value) {
					return Ref{Kind: kind, Env: value}, nil
				}
			case KindFile:
				if validReferenceText(value, 4096) && CredentialPathReason(value, runtime.GOOS == "windows") == "" {
					return Ref{Kind: kind, Path: value}, nil
				}
			case KindOpenCode:
				if validOpenCodeSelector(value) && validReferenceText(authFile, 4096) && CredentialPathReason(authFile, runtime.GOOS == "windows") == "" {
					return Ref{Kind: kind, Path: authFile, ProviderID: value}, nil
				}
			}
		}
	}
	return Ref{}, credErr(CodeFileInvalid, "only {env:...}, {file:...} or {opencode:...} credential references are supported")
}

// ValidReferenceText exposes the shared reference text grammar (bounded, valid
// UTF-8, no control bytes) so the graph compiler applies the same managed-path
// rule the credentials parser uses.
func ValidReferenceText(value string, max int) bool { return validReferenceText(value, max) }

// validOpenCodeSelector is the OpenCode entry grammar: the shared reference
// text rule with the brace characters the surrounding {opencode:...} syntax
// reserves. The accounts reader and ParseReference use the same predicate.
func validOpenCodeSelector(value string) bool {
	return validReferenceText(value, 256) && !strings.ContainsAny(value, "{}")
}

// Preserve the existing V2 text bounds and control/UTF-8 checks without I/O.
func validReferenceText(value string, max int) bool {
	if len(value) == 0 || len(value) > max || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return false
		}
	}
	return true
}
