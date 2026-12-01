package credentials

import (
	"context"
	"errors"
	"os"

	"sluice/internal/platform"
)

// Resolve returns the API key selected by ref. It reads the process
// environment or the configured file on every call, caches nothing and never
// falls back between sources.
func Resolve(ctx context.Context, ref Ref) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var value string
	var err error
	switch ref.Kind {
	case KindEnv:
		value, err = resolveEnv(ref)
	case KindFile:
		value, err = resolveFile(ref)
	case KindOpenCode:
		value, err = resolveOpenCode(ctx, ref, readAuthFile)
	case KindManagedLocal:
		value, err = resolveManaged(ref)
	default:
		return "", credErr(CodeTypeNotSupported, "credential kind is not supported")
	}
	if err != nil {
		return "", err
	}
	if !ValidKey(value) {
		return "", credErr(CodeFileInvalid, "credential source does not contain a valid API key")
	}
	return value, nil
}

// resolveEnv reads exactly the named process environment variable. An unset or
// empty variable is missing; there is no fallback to another name.
func resolveEnv(ref Ref) (string, error) {
	if ref.Env == "" {
		return "", credErr(CodeMissing, "credential env name is empty")
	}
	value, ok := os.LookupEnv(ref.Env)
	if !ok || value == "" {
		return "", credErr(CodeMissing, "credential environment variable is missing or empty")
	}
	return value, nil
}

// mapSourceError converts a platform validation or local read failure into one
// of the stable credential categories. It never includes file content.
func mapSourceError(err error) error {
	var perr *platform.Error
	if errors.As(err, &perr) && perr != nil {
		switch perr.Code {
		case platform.CodeInsecurePermissions:
			return credErr(CodePermissionDenied, "credential file permissions are not private")
		case platform.CodeUnsafePath, platform.CodeFileTooLarge:
			return credErr(CodeFileInvalid, "credential file is not a bounded private regular file")
		}
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return credErr(CodeMissing, "credential file does not exist")
	case errors.Is(err, os.ErrPermission):
		return credErr(CodePermissionDenied, "credential file is not readable")
	default:
		return credErr(CodeFileInvalid, "credential file could not be read")
	}
}
