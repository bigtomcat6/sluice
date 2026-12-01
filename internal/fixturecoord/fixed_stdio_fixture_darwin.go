//go:build lifecyclefixture && darwin

package fixturecoord

import (
	"crypto/sha256"
	"encoding/hex"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
)

func writeDescriptorPlan(root DescriptorRoot, id string, raw []byte) error {
	if !Hex(id, 32) || len(raw) > Limit || !filepath.IsAbs(root.Path) {
		return ErrAbort
	}
	fd, e := unix.Open(root.Path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if e != nil {
		return e
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || uint64(st.Dev) != root.Device || st.Ino != root.Inode || int(st.Uid) != root.UID || st.Mode&0777 != 0700 {
		return ErrAbort
	}
	output, e := unix.Openat(fd, ".fixture-fd-"+id+".json", unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if e != nil {
		return e
	}
	f := os.NewFile(uintptr(output), "private exact descriptor plan")
	_, we := f.Write(raw)
	se := f.Sync()
	ce := f.Close()
	if we != nil {
		return we
	}
	if se != nil {
		return se
	}
	if ce != nil {
		return ce
	}
	var entry unix.Stat_t
	if unix.Lstat(root.Path, &entry) != nil || entry.Dev != st.Dev || entry.Ino != st.Ino || entry.Mode != st.Mode || entry.Uid != st.Uid {
		return ErrAbort
	}
	return nil
}

func localDescriptorEntry(cfg configuration) ([]map[string]any, error) {
	raw, e := privateRead(filepath.Join(cfg.Root, ".fixture-fd-"+cfg.LaunchID+".json"), Limit)
	if e != nil {
		return nil, e
	}
	h := sha256.Sum256(raw)
	if hex.EncodeToString(h[:]) != cfg.FDPlanSHA256 {
		return nil, ErrAbort
	}
	var plan DescriptorPlan
	if StrictJSON(raw, &plan) != nil || plan.SchemaVersion != 1 || plan.Kind != "fixture_fixed_descriptors" || !plan.Test || plan.Nonce != cfg.Nonce || plan.LaunchID != cfg.LaunchID || plan.Role != cfg.Role || plan.RawSHA256 != cfg.RawSHA256 || plan.SourceSHA256 != cfg.SourceSHA256 || plan.BindingSHA256 != cfg.BindingSHA256 || !validLaunchCorrelation(plan.Role, plan.OperationID, plan.Revision, plan.Ordinal) {
		return nil, ErrAbort
	}
	kind := "runtime_actor"
	if cfg.Role == "bootstrap_describe" {
		kind = "bootstrap_describe"
	}
	if plan.Scope.Kind != kind || plan.Scope.OuterRoot != cfg.OuterRoot || plan.Scope.RuntimeRoot != (DescriptorRoot{cfg.Root, cfg.Device, cfg.Inode, cfg.UID}) || len(plan.Objects) < 2 || len(plan.Objects) > 3 || len(plan.Mappings) != 3 || len(plan.Provenance) != 3 {
		return nil, ErrAbort
	}
	objects := map[string]DescriptorObject{}
	fds := map[int]bool{}
	for _, object := range plan.Objects {
		if object.ID != "stdin" && object.ID != "output" && object.ID != "stderr" {
			return nil, ErrAbort
		}
		if _, ok := objects[object.ID]; ok || object.ParentFD < 0 || fds[object.ParentFD] {
			return nil, ErrAbort
		}
		objects[object.ID] = object
		fds[object.ParentFD] = true
	}
	local := []map[string]any{}
	used := map[string]bool{}
	for target, mapping := range plan.Mappings {
		provenance := plan.Provenance[target]
		if mapping.Target != target || mapping.ChildCloexec != "clear_after_exec" || provenance.Target != target || provenance.ObjectID != mapping.ObjectID || (provenance.Operation != "direct_same_file" && provenance.Operation != "try_clone_from_retained") {
			return nil, ErrAbort
		}
		expected, ok := objects[mapping.ObjectID]
		if !ok {
			return nil, ErrAbort
		}
		if target == 0 && mapping.ObjectID != "stdin" || target == 1 && mapping.ObjectID != "output" || target == 2 && mapping.ObjectID != "output" && mapping.ObjectID != "stderr" {
			return nil, ErrAbort
		}
		used[mapping.ObjectID] = true
		actual, e := borrowDescriptor(target)
		if e != nil {
			return nil, e
		}
		if actual.ParentCloexec {
			return nil, ErrAbort
		}
		actual.ID = expected.ID
		actual.ParentFD = expected.ParentFD
		actual.ParentCloexec = expected.ParentCloexec
		if actual != expected {
			return nil, ErrAbort
		}
		fact := map[string]any{"target": target, "kind": actual.Kind, "device": actual.Device, "inode": actual.Inode, "rdev": actual.Rdev, "mode": actual.Mode, "uid": actual.UID, "nlink": actual.Nlink, "access": actual.Access, "append": actual.Append, "nonblock": actual.Nonblock, "cloexec": false}
		local = append(local, fact)
	}
	if len(used) != len(objects) {
		return nil, ErrAbort
	}
	return local, nil
}
