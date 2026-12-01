//go:build !darwin || !arm64

package guard

// platformReadThreadQoS has no supported implementation outside darwin/arm64.
// Efficiency mode never becomes effective there, so no window asks for one.
func platformReadThreadQoS() (qosClass, error) { return 0, errQoSUnsupported }

func platformWriteThreadQoS(qosClass) error { return errQoSUnsupported }
