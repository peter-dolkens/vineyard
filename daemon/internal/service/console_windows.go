//go:build windows

package service

import (
	"bytes"
	"embed"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/peter-dolkens/vineyard/daemon/internal/config"
)

const (
	processQueryLimitedInformation = 0x1000
	createNoWindow                 = 0x08000000
)

// The windowless launcher the logon task runs (cmd/vineyardd-launcher), built for this architecture
// by scripts/build-daemon.sh. Absent from a plain `go build`.
//
//go:embed launcher
var launcherFS embed.FS

var (
	kernel32                      = syscall.NewLazyDLL("kernel32.dll")
	procQueryFullProcessImageName = kernel32.NewProc("QueryFullProcessImageNameW")
	procGetConsoleProcessList     = kernel32.NewProc("GetConsoleProcessList")
)

// imageName is the executable file name of the process behind h ("" if it cannot be read).
func imageName(h syscall.Handle) string {
	buf := make([]uint16, syscall.MAX_LONG_PATH)
	n := uint32(len(buf))
	if r, _, _ := procQueryFullProcessImageName.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n))); r == 0 {
		return ""
	}
	return filepath.Base(syscall.UTF16ToString(buf[:n]))
}

// noWindow keeps a console tool (schtasks, taskkill, reg) from opening a window. The restart helper
// and the upgrade installer run detached, without a console, so each tool they start would otherwise
// get a new console, which Windows Terminal shows as a window.
func noWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow, HideWindow: true}
}

// launcherParent returns a handle to our parent process when it is vineyardd-launcher.exe.
func launcherParent() (syscall.Handle, bool) {
	h, err := syscall.OpenProcess(syscall.SYNCHRONIZE|processQueryLimitedInformation, false, uint32(os.Getppid()))
	if err != nil {
		return 0, false
	}
	if !strings.EqualFold(imageName(h), launcherName) {
		_ = syscall.CloseHandle(h)
		return 0, false
	}
	return h, true
}

// WatchLauncher calls onExit when the vineyardd-launcher.exe that started us goes away. The launcher
// is the logon task's own process, so `schtasks /End` kills it and not us; without this the daemon
// would be orphaned, keep its port and lock its binary. A daemon started any other way (a terminal,
// a debugger) is not tied to its parent.
func WatchLauncher(onExit func()) {
	h, ok := launcherParent()
	if !ok {
		return
	}
	go func() {
		_, _ = syscall.WaitForSingleObject(h, syscall.INFINITE)
		_ = syscall.CloseHandle(h)
		onExit()
	}()
}

// HandOffToLauncher restarts `vineyardd run` under the windowless launcher when it was started in a
// console of its own, and reports whether it did (the caller then exits). That is how a logon task
// from before the launcher starts the daemon, and such a task cannot always be updated: one
// registered from an elevated shell belongs to Administrators, which a normal token may not replace
// or change. Without this its console would stay open as a Windows Terminal window; with it the
// window only flashes. A `run` typed in a terminal shares that terminal's console and is left alone.
func HandOffToLauncher() bool {
	if h, ok := launcherParent(); ok {
		_ = syscall.CloseHandle(h)
		return false
	}
	var ids [4]uint32
	if n, _, _ := procGetConsoleProcessList.Call(uintptr(unsafe.Pointer(&ids[0])), uintptr(len(ids))); n != 1 {
		return false
	}
	self, err := os.Executable()
	if err != nil {
		return false
	}
	// The launcher starts the vineyardd.exe beside it, which must be us.
	if same, _ := sameFile(self, InstalledBinary()); !same {
		return false
	}
	l := filepath.Join(BinDir(), launcherName)
	if _, err := os.Stat(l); err != nil {
		return false
	}
	cmd := exec.Command(l, "run")
	cmd.Dir = config.Dir()
	detach(cmd)
	if cmd.Start() != nil {
		return false
	}
	_ = cmd.Process.Release()
	return true
}

// waitDaemonExit waits up to timeout for the daemon with this pid to exit, then kills it. The image
// name is checked first so a stale pid file never leads to killing an unrelated process.
func waitDaemonExit(pid int, timeout time.Duration) {
	if pid <= 0 || pid == os.Getpid() {
		return
	}
	h, err := syscall.OpenProcess(syscall.SYNCHRONIZE|syscall.PROCESS_TERMINATE|processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return // already gone
	}
	defer syscall.CloseHandle(h)
	if !strings.EqualFold(imageName(h), binName+".exe") {
		return
	}
	if ev, _ := syscall.WaitForSingleObject(h, uint32(timeout/time.Millisecond)); ev == syscall.WAIT_TIMEOUT {
		_ = syscall.TerminateProcess(h, 1)
		_, _ = syscall.WaitForSingleObject(h, 5000)
	}
}

// installLauncher writes the embedded launcher next to the installed daemon and returns its path, or
// "" when there is none to use (this build carries none and none was installed before). Callers have
// stopped the task, so the old launcher is not running; a failed replace keeps the old one, which
// works with any daemon since it only starts the vineyardd.exe beside it.
func installLauncher() string {
	dst := filepath.Join(BinDir(), launcherName)
	if b, err := launcherFS.ReadFile("launcher/" + launcherName); err == nil && len(b) > 0 {
		if cur, err := os.ReadFile(dst); err != nil || !bytes.Equal(cur, b) {
			tmp := dst + ".tmp"
			if os.WriteFile(tmp, b, 0o755) == nil {
				for i := 0; i < 20; i++ {
					if os.Rename(tmp, dst) == nil {
						break
					}
					time.Sleep(250 * time.Millisecond)
				}
				_ = os.Remove(tmp)
			}
		}
	}
	if _, err := os.Stat(dst); err != nil {
		return ""
	}
	return dst
}
