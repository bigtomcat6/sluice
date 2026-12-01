package credentials

import (
	"strings"

	"sluice/internal/platform"
)

func resolveFile(ref Ref) (string, error) {
	raw, err := platform.ReadPrivateFile(ref.Path, 8194)
	if err != nil {
		return "", mapSourceError(err)
	}
	value := string(raw)
	if strings.HasSuffix(value, "\r\n") {
		value = strings.TrimSuffix(value, "\r\n")
	} else {
		value = strings.TrimSuffix(value, "\n")
	}
	if !ValidKey(value) {
		return "", credErr(CodeFileInvalid, "credential file does not contain a valid API key")
	}
	return value, nil
}

// ValidKey reports whether value is safe at the Authorization boundary.
func ValidKey(value string) bool {
	if len(value) < 1 || len(value) > 8192 {
		return false
	}
	for i := range value {
		if value[i] < 0x21 || value[i] > 0x7e {
			return false
		}
	}
	return true
}
