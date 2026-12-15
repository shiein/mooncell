//go:build !linux

package browserworker

import (
	"fmt"
	"runtime"
)

// VerifyNoExternalDebugListener requires Linux /proc for a reliable process-tree/socket
// correlation. Non-Linux is only a development convenience and reports unsupported.
func VerifyNoExternalDebugListener(_ int) error {
	return fmt.Errorf("外部调试监听检查需要 Linux /proc（当前系统 %s）", runtime.GOOS)
}
