//go:build darwin

package fixturecoord

import (
	"golang.org/x/sys/unix"
	"os"
)

// Only a local borrowed descriptor is sampled here. In particular child slots
// are never wrapped in os.NewFile: they belong to the runtime, not this reader.
func borrowDescriptor(fd int) (DescriptorObject, error) {
	var st unix.Stat_t
	flags, e := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	cloexec, ce := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if fd < 0 || e != nil || ce != nil || unix.Fstat(fd, &st) != nil {
		return DescriptorObject{}, ErrUnsupported
	}
	kind := "regular"
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		if st.Uid != uint32(os.Getuid()) || st.Nlink != 1 || st.Mode&0777 != 0600 {
			return DescriptorObject{}, ErrUnsupported
		}
	case unix.S_IFCHR:
		var null unix.Stat_t
		if unix.Stat(os.DevNull, &null) != nil || null.Mode&unix.S_IFMT != unix.S_IFCHR || st.Rdev != null.Rdev {
			return DescriptorObject{}, ErrUnsupported
		}
		kind = "null"
	case unix.S_IFIFO:
		kind = "pipe"
	default:
		return DescriptorObject{}, ErrUnsupported
	}
	access := ""
	switch flags & unix.O_ACCMODE {
	case unix.O_RDONLY:
		access = "read"
	case unix.O_WRONLY:
		access = "write"
	case unix.O_RDWR:
		access = "readwrite"
	default:
		return DescriptorObject{}, ErrUnsupported
	}
	return DescriptorObject{ParentFD: fd, Kind: kind, Device: uint32(st.Dev), Inode: st.Ino, Rdev: uint32(st.Rdev), Mode: st.Mode, UID: st.Uid, Nlink: st.Nlink, Access: access, Append: flags&unix.O_APPEND != 0, Nonblock: flags&unix.O_NONBLOCK != 0, ParentCloexec: cloexec&unix.FD_CLOEXEC != 0}, nil
}

func (s *FixedStdio) facts() ([]DescriptorObject, []DescriptorMapping, []DescriptorProvenance, error) {
	if s == nil {
		return nil, nil, nil, ErrUnsupported
	}
	objects := []DescriptorObject{}
	mappings := []DescriptorMapping{}
	provenance := []DescriptorProvenance{}
	seen := map[*os.File]string{}
	for target, file := range s.files {
		if file == nil {
			return nil, nil, nil, ErrUnsupported
		}
		id, ok := seen[file]
		if !ok {
			id = []string{"stdin", "output", "stderr"}[target]
			fact, e := borrowDescriptor(int(file.Fd()))
			if e != nil {
				return nil, nil, nil, e
			}
			fact.ID = id
			if target == 0 && (fact.Kind != "null" || fact.Access != "read") {
				return nil, nil, nil, ErrUnsupported
			}
			if target > 0 && (fact.Kind == "pipe" || fact.Access == "read") {
				return nil, nil, nil, ErrUnsupported
			}
			seen[file] = id
			objects = append(objects, fact)
		}
		mappings = append(mappings, DescriptorMapping{target, id, "clear_after_exec"})
		provenance = append(provenance, DescriptorProvenance{target, id, "direct_same_file"})
	}
	return objects, mappings, provenance, nil
}
