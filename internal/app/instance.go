package app

import (
	"errors"
	"fmt"
	"io"
	"os"

	"sluice/internal/platform"
)

func supervisorTestMode() bool { return os.Getenv("ROUTER_TEST_INSTANCE") == "1" }

func acquireUserInstance(stderr io.Writer) (func() error, error) {
	if supervisorTestMode() {
		return func() error { return nil }, nil
	}
	release, err := platform.AcquireUserLock()
	if err == nil {
		return release, nil
	}
	var pe *platform.Error
	if errors.As(err, &pe) && pe.Code == platform.CodeLocked {
		message := "已有一个 Core 在运行"
		if i, e := platform.ReadInstance(); e == nil && i.PID > 0 && canonicalDataAddr(i.ControlAddr) {
			message += fmt.Sprintf("（pid %d，控制地址 %s）", i.PID, i.ControlAddr)
		}
		fmt.Fprintln(stderr, message+"；用 GUI 或 `sluice stop` 管理它")
	} else {
		fmt.Fprintln(stderr, "sluice: user instance lock unavailable")
	}
	return nil, err
}
