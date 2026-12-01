package requestbudget

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeProbeFixture(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatalf("create fixture directory: %v", err)
	}
	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		t.Fatalf("write fixture %s: %v", name, err)
	}
}

func mountInfoLine(root, mountpoint, fstype, superOptions string) string {
	return "36 29 0:28 " + escapeMountField(root) + " " + escapeMountField(mountpoint) +
		" rw,nosuid,nodev,noexec - " + fstype + " cgroup " + superOptions
}

func escapeMountField(s string) string {
	return strings.NewReplacer(
		`\`, `\134`,
		" ", `\040`,
		"\t", `\011`,
		"\n", `\012`,
	).Replace(s)
}

func TestCgroupV2ReadsAncestorBelowUnlimitedRoot(t *testing.T) {
	root := t.TempDir()
	mountpoint := filepath.Join(root, "sys", "fs", "cgroup")
	writeProbeFixture(t, filepath.Join(mountpoint, "memory.max"), "max\n")
	writeProbeFixture(t, filepath.Join(mountpoint, "system.slice", "memory.max"), "536870912\n")
	writeProbeFixture(t, filepath.Join(mountpoint, "system.slice", "api.service", "memory.max"), "max\n")
	self := filepath.Join(root, "self.cgroup")
	writeProbeFixture(t, self, "0::/system.slice/api.service\n")
	mountinfo := filepath.Join(root, "mountinfo")
	writeProbeFixture(t, mountinfo, mountInfoLine("/", mountpoint, "cgroup2", "rw,memory_recursiveprot")+"\n")

	if got := cgroupMemoryBound(self, mountinfo); got != 512<<20 {
		t.Fatalf("cgroup bound = %d, want the 512 MiB ancestor limit", got)
	} else if limit := LimitFor(got, true); limit != 16<<20 {
		// The review's example: a 512 MiB group on a machine with at least
		// 16 GiB must yield a 16 MiB budget, not the 512 MiB a root-only read
		// would produce.
		t.Fatalf("budget for the 512 MiB group = %d, want 16 MiB", limit)
	}
}

func TestCgroupV2UsesOwnGroupLimit(t *testing.T) {
	root := t.TempDir()
	mountpoint := filepath.Join(root, "cgroup")
	writeProbeFixture(t, filepath.Join(mountpoint, "memory.max"), "max\n")
	writeProbeFixture(t, filepath.Join(mountpoint, "system.slice", "memory.max"), "536870912\n")
	writeProbeFixture(t, filepath.Join(mountpoint, "system.slice", "api.service", "memory.max"), "134217728\n")
	self := filepath.Join(root, "self.cgroup")
	writeProbeFixture(t, self, "0::/system.slice/api.service\n")
	mountinfo := filepath.Join(root, "mountinfo")
	writeProbeFixture(t, mountinfo, mountInfoLine("/", mountpoint, "cgroup2", "rw")+"\n")

	if got := cgroupMemoryBound(self, mountinfo); got != 128<<20 {
		t.Fatalf("cgroup bound = %d, want the process group's 128 MiB limit", got)
	}
}

func TestCgroupV2UnlimitedEverywhereIsUnknown(t *testing.T) {
	root := t.TempDir()
	mountpoint := filepath.Join(root, "cgroup")
	writeProbeFixture(t, filepath.Join(mountpoint, "memory.max"), "max\n")
	writeProbeFixture(t, filepath.Join(mountpoint, "app", "memory.max"), "max\n")
	self := filepath.Join(root, "self.cgroup")
	writeProbeFixture(t, self, "0::/app\n")
	mountinfo := filepath.Join(root, "mountinfo")
	writeProbeFixture(t, mountinfo, mountInfoLine("/", mountpoint, "cgroup2", "rw")+"\n")

	if got := cgroupMemoryBound(self, mountinfo); got != 0 {
		t.Fatalf("cgroup bound = %d, want unknown for an unlimited hierarchy", got)
	}
}

func TestCgroupV1MapsNonRootMount(t *testing.T) {
	root := t.TempDir()
	mountpoint := filepath.Join(root, "memory")
	writeProbeFixture(t, filepath.Join(mountpoint, "memory.limit_in_bytes"), "536870912\n")
	self := filepath.Join(root, "self.cgroup")
	writeProbeFixture(t, self, "6:memory:/docker/abc\n")
	mountinfo := filepath.Join(root, "mountinfo")
	writeProbeFixture(t, mountinfo, mountInfoLine("/docker/abc", mountpoint, "cgroup", "rw,memory")+"\n")

	if got := cgroupMemoryBound(self, mountinfo); got != 512<<20 {
		t.Fatalf("v1 non-root mount bound = %d, want 512 MiB", got)
	}
}

func TestCgroupV1ReadsNestedAncestors(t *testing.T) {
	root := t.TempDir()
	mountpoint := filepath.Join(root, "memory")
	writeProbeFixture(t, filepath.Join(mountpoint, "memory.limit_in_bytes"), "1073741824\n")
	writeProbeFixture(t, filepath.Join(mountpoint, "work", "memory.limit_in_bytes"), "536870912\n")
	self := filepath.Join(root, "self.cgroup")
	writeProbeFixture(t, self, "6:memory:/docker/abc/work\n")
	mountinfo := filepath.Join(root, "mountinfo")
	writeProbeFixture(t, mountinfo, mountInfoLine("/docker/abc", mountpoint, "cgroup", "rw,memory")+"\n")

	if got := cgroupMemoryBound(self, mountinfo); got != 512<<20 {
		t.Fatalf("v1 nested bound = %d, want the 512 MiB ancestor", got)
	}
}

func TestCgroupV1UnlimitedSentinelIsUnknown(t *testing.T) {
	root := t.TempDir()
	mountpoint := filepath.Join(root, "memory")
	writeProbeFixture(t, filepath.Join(mountpoint, "memory.limit_in_bytes"), "9223372036854771712\n")
	self := filepath.Join(root, "self.cgroup")
	writeProbeFixture(t, self, "6:memory:/docker/abc\n")
	mountinfo := filepath.Join(root, "mountinfo")
	writeProbeFixture(t, mountinfo, mountInfoLine("/docker/abc", mountpoint, "cgroup", "rw,memory")+"\n")

	if got := cgroupMemoryBound(self, mountinfo); got != 0 {
		t.Fatalf("v1 unlimited bound = %d, want unknown", got)
	}
}

func TestCgroupV1IgnoresMountWithoutMemoryController(t *testing.T) {
	root := t.TempDir()
	mountpoint := filepath.Join(root, "cpu")
	writeProbeFixture(t, filepath.Join(mountpoint, "memory.limit_in_bytes"), "67108864\n")
	self := filepath.Join(root, "self.cgroup")
	writeProbeFixture(t, self, "6:memory:/docker/abc\n")
	mountinfo := filepath.Join(root, "mountinfo")
	writeProbeFixture(t, mountinfo, mountInfoLine("/docker/abc", mountpoint, "cgroup", "rw,cpu,cpuacct")+"\n")

	if got := cgroupMemoryBound(self, mountinfo); got != 0 {
		t.Fatalf("cpu-only mount produced bound %d, want unknown", got)
	}
}

func TestCgroupNamespaceRelativePathUsesMountPoint(t *testing.T) {
	root := t.TempDir()
	mountpoint := filepath.Join(root, "cgroup")
	writeProbeFixture(t, filepath.Join(mountpoint, "memory.max"), "max\n")
	writeProbeFixture(t, filepath.Join(mountpoint, "work", "memory.max"), "536870912\n")
	self := filepath.Join(root, "self.cgroup")
	// The process sees its namespace root, while mountinfo reports the host
	// hierarchy root.
	writeProbeFixture(t, self, "0::/work\n")
	mountinfo := filepath.Join(root, "mountinfo")
	writeProbeFixture(t, mountinfo, mountInfoLine("/kubepods/abc", mountpoint, "cgroup2", "rw")+"\n")

	if got := cgroupMemoryBound(self, mountinfo); got != 512<<20 {
		t.Fatalf("namespaced bound = %d, want 512 MiB", got)
	}
}

func TestCgroupUnrelatedBindMountDoesNotLowerBudget(t *testing.T) {
	for _, hierarchy := range []struct {
		name, membership, fstype, options, limitFile string
	}{
		{"v2", "0::/system.slice/router.service\n", "cgroup2", "rw", "memory.max"},
		{"v1", "6:memory:/system.slice/router.service\n", "cgroup", "rw,memory", "memory.limit_in_bytes"},
	} {
		for _, c := range []struct {
			name, candidate, ownLimit string
			wantMemory, wantBudget    int64
		}{
			{"missing group", "missing", "8589934592\n", 8 << 30, 256 << 20},
			{"ancestor only", "ancestor", "8589934592\n", 8 << 30, 256 << 20},
			{"not a directory", "file", "8589934592\n", 8 << 30, 256 << 20},
			{"smaller own group", "missing", "33554432\n", 32 << 20, 1 << 20},
		} {
			t.Run(hierarchy.name+"/"+c.name, func(t *testing.T) {
				root := t.TempDir()
				mountpoint := filepath.Join(root, "cgroup")
				writeProbeFixture(t, filepath.Join(mountpoint, hierarchy.limitFile), "17179869184\n")
				writeProbeFixture(t, filepath.Join(mountpoint, "system.slice", "router.service", hierarchy.limitFile), c.ownLimit)
				unrelated := filepath.Join(root, "mnt", "limited")
				writeProbeFixture(t, filepath.Join(unrelated, hierarchy.limitFile), "33554432\n")
				switch c.candidate {
				case "ancestor":
					writeProbeFixture(t, filepath.Join(unrelated, "system.slice", hierarchy.limitFile), "33554432\n")
				case "file":
					writeProbeFixture(t, filepath.Join(unrelated, "system.slice", "router.service"), "not a cgroup directory\n")
				}
				self := filepath.Join(root, "self.cgroup")
				writeProbeFixture(t, self, hierarchy.membership)
				mountinfo := filepath.Join(root, "mountinfo")
				writeProbeFixture(t, mountinfo,
					mountInfoLine("/", mountpoint, hierarchy.fstype, hierarchy.options)+"\n"+
						mountInfoLine("/tenants/limited", unrelated, hierarchy.fstype, hierarchy.options)+"\n")

				got := cgroupMemoryBound(self, mountinfo)
				if got != c.wantMemory {
					t.Errorf("cgroup bound = %d, want %d; unrelated 32 MiB bind mount must not apply", got, c.wantMemory)
				}
				if budget := LimitFor(got, true); budget != c.wantBudget {
					t.Errorf("budget = %d, want %d", budget, c.wantBudget)
				}
			})
		}
	}
}

func TestCgroupNamespaceRelativeDirectoryKeepsAncestorLimit(t *testing.T) {
	for _, hierarchy := range []struct {
		name, membership, fstype, options, limitFile string
	}{
		{"v2", "0::/work/leaf\n", "cgroup2", "rw", "memory.max"},
		{"v1", "6:memory:/work/leaf\n", "cgroup", "rw,memory", "memory.limit_in_bytes"},
	} {
		t.Run(hierarchy.name, func(t *testing.T) {
			root := t.TempDir()
			mountpoint := filepath.Join(root, "cgroup")
			writeProbeFixture(t, filepath.Join(mountpoint, hierarchy.limitFile), "8589934592\n")
			writeProbeFixture(t, filepath.Join(mountpoint, "work", hierarchy.limitFile), "33554432\n")
			if err := os.MkdirAll(filepath.Join(mountpoint, "work", "leaf"), 0o755); err != nil {
				t.Fatalf("create current cgroup directory: %v", err)
			}
			self := filepath.Join(root, "self.cgroup")
			writeProbeFixture(t, self, hierarchy.membership)
			mountinfo := filepath.Join(root, "mountinfo")
			writeProbeFixture(t, mountinfo, mountInfoLine("/kubepods/abc", mountpoint, hierarchy.fstype, hierarchy.options)+"\n")

			if got := cgroupMemoryBound(self, mountinfo); got != 32<<20 {
				t.Fatalf("namespaced bound = %d, want the 32 MiB ancestor even without a leaf limit file", got)
			}
		})
	}
}

func TestCgroupHybridTakesSmallestHierarchy(t *testing.T) {
	root := t.TempDir()
	v2 := filepath.Join(root, "unified")
	v1 := filepath.Join(root, "memory")
	writeProbeFixture(t, filepath.Join(v2, "memory.max"), "max\n")
	writeProbeFixture(t, filepath.Join(v1, "memory.limit_in_bytes"), "134217728\n")
	self := filepath.Join(root, "self.cgroup")
	writeProbeFixture(t, self, "0::/\n6:memory:/\n")
	mountinfo := filepath.Join(root, "mountinfo")
	writeProbeFixture(t, mountinfo,
		mountInfoLine("/", v2, "cgroup2", "rw")+"\n"+
			mountInfoLine("/", v1, "cgroup", "rw,memory")+"\n")

	if got := cgroupMemoryBound(self, mountinfo); got != 128<<20 {
		t.Fatalf("hybrid bound = %d, want the smaller 128 MiB v1 limit", got)
	}
}

func TestCgroupMissingOrMalformedEvidenceFallsBackToUnknown(t *testing.T) {
	root := t.TempDir()
	mountpoint := filepath.Join(root, "cgroup")
	writeProbeFixture(t, filepath.Join(mountpoint, "memory.max"), "536870912\n")
	validSelf := filepath.Join(root, "valid.cgroup")
	writeProbeFixture(t, validSelf, "0::/\n")
	validMountInfo := filepath.Join(root, "valid.mountinfo")
	writeProbeFixture(t, validMountInfo, mountInfoLine("/", mountpoint, "cgroup2", "rw")+"\n")

	cases := []struct {
		name      string
		self      string
		mountinfo string
	}{
		{name: "missing self cgroup", self: filepath.Join(root, "absent.cgroup"), mountinfo: validMountInfo},
		{name: "missing mountinfo", self: validSelf, mountinfo: filepath.Join(root, "absent.mountinfo")},
		{name: "no memory membership", self: func() string {
			name := filepath.Join(root, "cpu.cgroup")
			writeProbeFixture(t, name, "6:cpu:/work\n")
			return name
		}(), mountinfo: validMountInfo},
		{name: "malformed mountinfo", self: validSelf, mountinfo: func() string {
			name := filepath.Join(root, "garbage.mountinfo")
			writeProbeFixture(t, name, "not a mountinfo line\n")
			return name
		}()},
		{name: "empty files", self: func() string {
			name := filepath.Join(root, "empty.cgroup")
			writeProbeFixture(t, name, "")
			return name
		}(), mountinfo: func() string {
			name := filepath.Join(root, "empty.mountinfo")
			writeProbeFixture(t, name, "")
			return name
		}()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := cgroupMemoryBound(c.self, c.mountinfo); got != 0 {
				t.Fatalf("cgroup bound = %d, want unknown", got)
			}
		})
	}
}

func TestCgroupVisibleDirStaysInsideMount(t *testing.T) {
	mountpoint := filepath.Join(t.TempDir(), "cgroup")
	mount := cgroupMount{version: 2, root: "/", mountpoint: mountpoint}
	dir, ok := cgroupVisibleDir(mount, "/../../etc")
	if !ok {
		t.Fatal("visible dir rejected")
	}
	if !withinMount(mountpoint, dir) {
		t.Fatalf("visible dir %q escapes mountpoint %q", dir, mountpoint)
	}
	if dir != filepath.Join(mountpoint, "etc") {
		t.Fatalf("visible dir = %q, want %q", dir, filepath.Join(mountpoint, "etc"))
	}
}

func TestCgroupLimitFileRejectsUnboundedValues(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name      string
		content   string
		unlimited string
		want      int64
	}{
		{name: "v2 max", content: "max\n", unlimited: "max", want: 0},
		{name: "v1 sentinel", content: "9223372036854771712\n", want: 0},
		{name: "zero", content: "0\n", want: 0},
		{name: "negative", content: "-1\n", want: 0},
		{name: "empty", content: "\n", want: 0},
		{name: "garbage", content: "not-a-number\n", want: 0},
		{name: "plain value", content: "536870912\n", want: 512 << 20},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			name := filepath.Join(dir, strings.ReplaceAll(c.name, " ", "-"))
			writeProbeFixture(t, name, c.content)
			if got := cgroupLimitFile(name, c.unlimited); got != c.want {
				t.Fatalf("cgroupLimitFile(%q) = %d, want %d", c.content, got, c.want)
			}
		})
	}
}

func TestCgroupReadIsBounded(t *testing.T) {
	name := filepath.Join(t.TempDir(), "memory.max")
	writeProbeFixture(t, name, strings.Repeat("1", cgroupFileLimit+1))
	if _, ok := readSmallFile(name); ok {
		t.Fatal("oversized cgroup file was accepted")
	}
}

func TestCgroupMountEscapesAreDecoded(t *testing.T) {
	line := mountInfoLine("/docker/with space", "/sys/fs/cgroup", "cgroup", "rw,memory")
	mount, ok := parseCgroupMountLine(line)
	if !ok {
		t.Fatalf("parseCgroupMountLine(%q) rejected", line)
	}
	if mount.root != "/docker/with space" {
		t.Fatalf("root = %q, want the decoded space", mount.root)
	}
}
