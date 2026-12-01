package requestbudget

import (
	"bufio"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// cgroupFileLimit bounds one small procfs/cgroup file. A cgroup limit is a
	// single short line; anything larger is not a value this probe trusts.
	cgroupFileLimit = 64 << 10
	// cgroupLineLimit bounds one mountinfo line. Real lines are far shorter;
	// a line beyond this makes the whole mount table untrusted.
	cgroupLineLimit = 64 << 10
	// cgroupUnlimited is the threshold both cgroup versions use for "unlimited"
	// (v1 uses a value just below 1<<63, v2 uses the text "max").
	cgroupUnlimited = int64(1) << 50
	// cgroupMaxDepth bounds the ancestor walk even if a path never reaches its
	// mountpoint.
	cgroupMaxDepth = 256
)

// cgroupMembership is one hierarchy the process belongs to. version is 1 for a
// memory-controller v1 hierarchy and 2 for the unified hierarchy.
type cgroupMembership struct {
	version int
	path    string
}

// cgroupMount is one cgroup mount visible to the process. root is the subtree
// of the hierarchy the mount exposes; mountpoint is where it is visible.
type cgroupMount struct {
	version    int
	root       string
	mountpoint string
}

// cgroupMemoryBound returns the smallest memory limit that constrains this
// process in any cgroup hierarchy it belongs to, or zero when no usable limit
// was found. It follows the process's own membership from /proc/self/cgroup,
// maps it through /proc/self/mountinfo, and reads that group and every ancestor
// up to the mount root. The root-only read this replaces missed the common
// case of a process inside a limited subgroup below an unlimited root.
func cgroupMemoryBound(selfCgroupPath, mountInfoPath string) int64 {
	memberships, ok := readCgroupMemberships(selfCgroupPath)
	if !ok || len(memberships) == 0 {
		return 0
	}
	mounts, ok := readCgroupMounts(mountInfoPath)
	if !ok || len(mounts) == 0 {
		return 0
	}
	var smallest int64
	for _, membership := range memberships {
		for _, mount := range mounts {
			if mount.version != membership.version {
				continue
			}
			dir, ok := cgroupVisibleDir(mount, membership.path)
			if !ok {
				continue
			}
			name, unlimited := "memory.max", "max"
			if mount.version == 1 {
				name, unlimited = "memory.limit_in_bytes", ""
			}
			if n := smallestCgroupLimit(dir, mount.mountpoint, name, unlimited); n > 0 &&
				(smallest == 0 || n < smallest) {
				smallest = n
			}
		}
	}
	return smallest
}

func readCgroupMemberships(name string) ([]cgroupMembership, bool) {
	raw, ok := readSmallFile(name)
	if !ok {
		return nil, false
	}
	return parseCgroupMemberships(string(raw)), true
}

// parseCgroupMemberships keeps the unified hierarchy and every v1 memory
// hierarchy. Other v1 controllers and malformed lines carry no memory bound.
func parseCgroupMemberships(text string) []cgroupMembership {
	var memberships []cgroupMembership
	for _, line := range strings.Split(text, "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) != 3 || fields[2] == "" || strings.IndexByte(fields[2], 0) >= 0 {
			continue
		}
		cgpath := path.Clean(fields[2])
		if !strings.HasPrefix(cgpath, "/") {
			continue
		}
		switch {
		case fields[0] == "0" && fields[1] == "":
			memberships = append(memberships, cgroupMembership{version: 2, path: cgpath})
		case hasOption(fields[1], "memory"):
			memberships = append(memberships, cgroupMembership{version: 1, path: cgpath})
		}
	}
	return memberships
}

func readCgroupMounts(name string) ([]cgroupMount, bool) {
	f, err := os.Open(name)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4096), cgroupLineLimit)
	var mounts []cgroupMount
	for scanner.Scan() {
		if mount, ok := parseCgroupMountLine(scanner.Text()); ok {
			mounts = append(mounts, mount)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, false
	}
	return mounts, true
}

// parseCgroupMountLine accepts unified cgroup2 mounts and v1 mounts that carry
// the memory controller. Mountinfo escapes spaces and backslashes octally.
func parseCgroupMountLine(line string) (cgroupMount, bool) {
	left, right, ok := strings.Cut(line, " - ")
	if !ok {
		return cgroupMount{}, false
	}
	leftFields := strings.Fields(left)
	rightFields := strings.Fields(right)
	if len(leftFields) < 5 || len(rightFields) < 3 {
		return cgroupMount{}, false
	}
	var version int
	switch rightFields[0] {
	case "cgroup2":
		version = 2
	case "cgroup":
		if !hasOption(rightFields[2], "memory") {
			return cgroupMount{}, false
		}
		version = 1
	default:
		return cgroupMount{}, false
	}
	root := unescapeMountField(leftFields[3])
	mountpoint := unescapeMountField(leftFields[4])
	if !strings.HasPrefix(root, "/") || !strings.HasPrefix(mountpoint, "/") {
		return cgroupMount{}, false
	}
	return cgroupMount{
		version:    version,
		root:       path.Clean(root),
		mountpoint: filepath.Clean(mountpoint),
	}, true
}

// cgroupVisibleDir maps the process's cgroup path into the directory visible at
// this mount. /proc/self/cgroup can be relative to a cgroup namespace root while
// mountinfo reports the hierarchy root; in that case the mountpoint is the
// visible namespace root and the namespaced path applies below it. Every result
// is forced to stay below the mountpoint.
func cgroupVisibleDir(mount cgroupMount, membershipPath string) (string, bool) {
	membershipPath = path.Clean(membershipPath)
	if !strings.HasPrefix(membershipPath, "/") {
		return "", false
	}
	relative := membershipPath
	namespaceRelative := false
	switch {
	case membershipPath == mount.root:
		relative = ""
	case mount.root == "/":
		// Use the full hierarchy path below the mountpoint.
	case strings.HasPrefix(membershipPath, mount.root+"/"):
		relative = membershipPath[len(mount.root):]
	default:
		namespaceRelative = true
	}
	dir := filepath.Join(mount.mountpoint, filepath.FromSlash(strings.TrimPrefix(relative, "/")))
	if !withinMount(mount.mountpoint, dir) {
		return "", false
	}
	if namespaceRelative {
		// An unrelated bind mount must not lend ancestor limits to a nonexistent group.
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			return "", false
		}
	}
	return dir, true
}

// smallestCgroupLimit reads the limit at dir and at each ancestor up to the
// mountpoint, returning the smallest usable one. It never steps above the
// mountpoint, so it cannot read a path outside the mounted hierarchy.
func smallestCgroupLimit(dir, mountpoint, name, unlimited string) int64 {
	dir = filepath.Clean(dir)
	mountpoint = filepath.Clean(mountpoint)
	var smallest int64
	for depth := 0; depth < cgroupMaxDepth; depth++ {
		if !withinMount(mountpoint, dir) {
			break
		}
		if n := cgroupLimitFile(filepath.Join(dir, name), unlimited); n > 0 &&
			(smallest == 0 || n < smallest) {
			smallest = n
		}
		if dir == mountpoint {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return smallest
}

func cgroupLimitFile(name, unlimited string) int64 {
	raw, ok := readSmallFile(name)
	if !ok {
		return 0
	}
	text := strings.TrimSpace(string(raw))
	if text == "" || (unlimited != "" && text == unlimited) {
		return 0
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n <= 0 || n >= cgroupUnlimited {
		return 0
	}
	return n
}

// readSmallFile reads a file with a hard size bound. An oversized or unreadable
// file is treated as unavailable rather than parsed partially.
func readSmallFile(name string) ([]byte, bool) {
	f, err := os.Open(name)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, cgroupFileLimit+1))
	if err != nil || len(raw) > cgroupFileLimit {
		return nil, false
	}
	return raw, true
}

func withinMount(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." ||
		(rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

func hasOption(list, want string) bool {
	for _, option := range strings.Split(list, ",") {
		if option == want {
			return true
		}
	}
	return false
}

var mountEscapes = strings.NewReplacer(
	`\040`, " ",
	`\011`, "\t",
	`\012`, "\n",
	`\134`, `\`,
)

func unescapeMountField(s string) string {
	return mountEscapes.Replace(s)
}
