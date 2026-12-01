package fixturecoord

import "os"

// FixedStdio borrows actual creator-owned File objects. It cannot be created
// from a PID, numeric descriptor or pathname and never closes caller objects.
type FixedStdio struct{ files [3]*os.File }

func BindFixedStdio(stdin, stdout, stderr *os.File) (*FixedStdio, error) {
	if stdin == nil || stdout == nil || stderr == nil {
		return nil, ErrUnsupported
	}
	return &FixedStdio{files: [3]*os.File{stdin, stdout, stderr}}, nil
}

type DescriptorRoot struct {
	Path   string `json:"path"`
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
	UID    int    `json:"uid"`
}
type DescriptorScope struct {
	Kind        string         `json:"kind"`
	OuterRoot   DescriptorRoot `json:"outer_root"`
	RuntimeRoot DescriptorRoot `json:"runtime_root"`
}
type DescriptorObject struct {
	ID            string `json:"id"`
	ParentFD      int    `json:"parent_fd"`
	Kind          string `json:"kind"`
	Device        uint32 `json:"device"`
	Inode         uint64 `json:"inode"`
	Rdev          uint32 `json:"rdev"`
	Mode          uint16 `json:"mode"`
	UID           uint32 `json:"uid"`
	Nlink         uint16 `json:"nlink"`
	Access        string `json:"access"`
	Append        bool   `json:"append"`
	Nonblock      bool   `json:"nonblock"`
	ParentCloexec bool   `json:"parent_cloexec"`
}
type DescriptorMapping struct {
	Target       int    `json:"target"`
	ObjectID     string `json:"object_id"`
	ChildCloexec string `json:"child_cloexec"`
}
type DescriptorProvenance struct {
	Target    int    `json:"target"`
	ObjectID  string `json:"object_id"`
	Operation string `json:"operation"`
}
type DescriptorPlan struct {
	SchemaVersion int                    `json:"schema_version"`
	Kind          string                 `json:"kind"`
	Test          bool                   `json:"test"`
	Nonce         string                 `json:"nonce"`
	LaunchID      string                 `json:"launch_id"`
	Role          string                 `json:"role"`
	SourceSHA256  string                 `json:"source_tree_sha256"`
	BindingSHA256 string                 `json:"binding_sha256"`
	RawSHA256     string                 `json:"raw_sha256"`
	OperationID   string                 `json:"operation_id"`
	Revision      uint64                 `json:"revision"`
	Ordinal       uint64                 `json:"ordinal"`
	Scope         DescriptorScope        `json:"scope"`
	Objects       []DescriptorObject     `json:"objects"`
	Mappings      []DescriptorMapping    `json:"mappings"`
	Provenance    []DescriptorProvenance `json:"mapping_provenance"`
}

// LaunchAdmission is minted only by an already-admitted compiled-fixture
// channel. Ordinary/unsupported stubs return nil before any new acquisition.
type LaunchAdmission struct {
	client                         *Client
	root                           DescriptorRoot
	outer                          DescriptorRoot
	nonce, source, binding, policy string
	role, path, operation          string
	args, env                      []string
	revision, ordinal              uint64
}
