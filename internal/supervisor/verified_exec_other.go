//go:build !darwin

package supervisor

// verifiedExecSupported is false everywhere outside Darwin: those platforms
// keep the pre-existing refusal instead of gaining an unproven pathname launch.
const verifiedExecSupported = false

// runVerifiedTool refuses the built-in init/migrate effect on platforms without
// the Darwin suspended-exec proof. The refusal is a visible failed tool result.
func (s *Server) runVerifiedTool(ToolSpec) error { return ErrProcessNotVerified }
