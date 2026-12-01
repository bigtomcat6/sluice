package credentials

import "strings"

// Windows resolves these device names even when they look like ordinary files.
var reservedDOSNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
	"COM\u00b9": true, "COM\u00b2": true, "COM\u00b3": true,
	"LPT\u00b9": true, "LPT\u00b2": true, "LPT\u00b3": true,
}

// CredentialPathReason is the shared lexical path/device policy, without I/O
// or text bounds. windows selects syntax independently of the running host.
func CredentialPathReason(path string, windows bool) string {
	if strings.Contains(path, "://") {
		return "must be a local file, not a URL"
	}
	if windows {
		if strings.HasPrefix(path, `\\.\`) || strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `//./`) || strings.HasPrefix(path, `//?/`) {
			return "must be an ordinary file, not a device namespace"
		}
		if isReservedDOSName(path) {
			return "must be an ordinary file, not a reserved DOS device"
		}
		if !isWindowsAbs(path) {
			return "must be an absolute path"
		}
	} else {
		if !strings.HasPrefix(path, "/") {
			return "must be an absolute path"
		}
		clean := cleanUnixPath(path)
		if clean == "/dev" || strings.HasPrefix(clean, "/dev/") {
			return "must be an ordinary file, not a device"
		}
		if clean == "/" {
			return "must be a file, not a directory"
		}
	}
	if isDirectoryPath(path, windows) {
		return "must be a file, not a directory"
	}
	return ""
}

func cleanUnixPath(path string) string {
	absolute := strings.HasPrefix(path, "/")
	stack := make([]string, 0, strings.Count(path, "/")+1)
	for _, part := range strings.Split(path, "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			if len(stack) > 0 && stack[len(stack)-1] != ".." {
				stack = stack[:len(stack)-1]
			} else if !absolute {
				stack = append(stack, "..")
			}
		default:
			stack = append(stack, part)
		}
	}
	clean := strings.Join(stack, "/")
	if absolute {
		clean = "/" + clean
	}
	if clean == "" {
		if absolute {
			return "/"
		}
		return "."
	}
	return clean
}

func isWindowsAbs(path string) bool {
	if len(path) >= 3 && isASCIILetter(path[0]) && path[1] == ':' && (path[2] == '\\' || path[2] == '/') {
		return true
	}
	if strings.HasPrefix(path, `\\`) {
		rest := path[2:]
		if i := strings.IndexAny(rest, `\/`); i > 0 {
			share := rest[i+1:]
			return share != "" && share[0] != '\\' && share[0] != '/'
		}
	}
	return false
}
func isASCIILetter(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') }
func isReservedDOSName(path string) bool {
	name := path
	if i := strings.LastIndexAny(name, `\/`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.TrimRight(name, " .")
	if i := strings.IndexAny(name, ".:"); i >= 0 {
		name = name[:i]
	}
	return reservedDOSNames[strings.ToUpper(name)]
}
func isDirectoryPath(path string, windows bool) bool {
	if strings.HasSuffix(path, "/") || (windows && strings.HasSuffix(path, `\`)) {
		return true
	}
	if windows && len(path) == 2 && path[1] == ':' {
		return true
	}
	return false
}
