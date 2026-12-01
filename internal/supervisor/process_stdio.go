package supervisor

import "os"

// Actual opened origins, retained with their original child on unresolved
// capture. These pointers never manufacture ownership from descriptor numbers.
type retainedHostStdio struct{ stdin, output *os.File }

func (s *retainedHostStdio) close() {
	if s == nil {
		return
	}
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	if s.output != nil && s.output != s.stdin {
		_ = s.output.Close()
	}
}
