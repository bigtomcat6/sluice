//go:build !darwin && !linux && !windows

package platform

// RenameDirNoReplace is unavailable on platforms without the supported
// directory migration path.
func RenameDirNoReplace(string, string) error {
	return platErr(CodeUnsupported, "directory migration is not supported on this platform")
}

func renameDirNoReplaceAt(int, string, int, string) error {
	return platErr(CodeUnsupported, "directory migration is not supported on this platform")
}
