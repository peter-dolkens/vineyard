// Command vineyardd-launcher starts the Vineyard daemon from the Windows logon task without a console
// window. It is built as a GUI-subsystem program (-H windowsgui), so Task Scheduler gives it no
// console, and it starts the vineyardd.exe next to it with CREATE_NO_WINDOW: the daemon still gets a
// console, which the programs it runs (claude, git, schtasks) share, but that console has no window.
// Launching vineyardd.exe straight from the task would show one, since on Windows 11 a console
// started for it is handed to Windows Terminal regardless of the task's Hidden flag.
//
// The launcher waits for the daemon and exits with its code, so it is the process Task Scheduler
// tracks. `schtasks /End` kills only the launcher; the daemon watches it (service.WatchLauncher) and
// shuts down when it goes. vineyardd.exe embeds this program and writes it out on install.
package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

const createNoWindow = 0x08000000

func main() {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(1)
	}
	args := os.Args[1:]
	if len(args) == 0 {
		args = []string{"run"}
	}
	cmd := exec.Command(filepath.Join(filepath.Dir(exe), "vineyardd.exe"), args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			os.Exit(ee.ExitCode())
		}
		os.Exit(1)
	}
}
