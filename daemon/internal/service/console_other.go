//go:build !windows

package service

import (
	"os/exec"
	"time"
)

// WatchLauncher is Windows only; see console_windows.go.
func WatchLauncher(onExit func()) {}

// HandOffToLauncher is Windows only; see console_windows.go.
func HandOffToLauncher() bool { return false }

func waitDaemonExit(pid int, timeout time.Duration) {}

func installLauncher() string { return "" }

func noWindow(cmd *exec.Cmd) {}
