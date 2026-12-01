package app

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func openResidueFile(root *os.File, name string) (*os.File, error) {
	objectName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(root.Fd()),
		ObjectName:    objectName,
		// Reject reparsing in any component, including directory junctions.
		Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var handle windows.Handle
	if err := windows.NtCreateFile(&handle, windows.FILE_GENERIC_READ, &attrs,
		&windows.IO_STATUS_BLOCK{}, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT,
		0, 0); err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), name), nil
}
