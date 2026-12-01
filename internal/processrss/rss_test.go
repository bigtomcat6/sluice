package processrss

import (
	"os"
	"runtime"
	"testing"
)

func TestReadCurrentProcessResidentBytes(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("no local RSS reader on this platform")
	}
	bytes, ok := Read(os.Getpid())
	if !ok || bytes <= 0 {
		t.Fatalf("current process RSS = %d, ok=%v", bytes, ok)
	}
}

func TestReadRejectsInvalidPID(t *testing.T) {
	for _, pid := range []int{0, -1} {
		if bytes, ok := Read(pid); ok || bytes != 0 {
			t.Fatalf("invalid pid %d returned %d, ok=%v", pid, bytes, ok)
		}
	}
}
