// Package service installs vineyardd as a per-user background service: launchd on macOS, a systemd
// user unit on Linux, and a logon scheduled task on Windows.
package service

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/peter-dolkens/vineyard/daemon/internal/config"
)

const (
	Label   = "net.dolkens.vineyardd"
	binName = "vineyardd"
	// launcherName is the windowless program the Windows logon task runs (cmd/vineyardd-launcher).
	launcherName = binName + "-launcher.exe"
)

func BinDir() string { return filepath.Join(config.Dir(), "bin") }

func InstalledBinary() string {
	name := binName
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(BinDir(), name)
}

func LogFile() string { return filepath.Join(config.Dir(), "vineyardd.log") }

// PIDFile holds the pid of the running `vineyardd run`, so a restart can wait for it to exit.
func PIDFile() string { return filepath.Join(config.Dir(), "vineyardd.pid") }

// WritePIDFile records this process as the running daemon; the returned func removes the file.
func WritePIDFile() func() {
	pid := os.Getpid()
	if os.WriteFile(PIDFile(), []byte(strconv.Itoa(pid)), 0o644) != nil {
		return func() {}
	}
	return func() {
		if readPID() == pid {
			_ = os.Remove(PIDFile())
		}
	}
}

func readPID() int {
	b, err := os.ReadFile(PIDFile())
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}

// UpgradeLogFile collects the output of self-installs started by an upgrade.
func UpgradeLogFile() string { return filepath.Join(config.Dir(), "upgrade.log") }

const stagedPrefix = binName + ".staged-"

// StagedBinary is where an incoming upgrade is written before it installs itself.
func StagedBinary(tag string) string {
	name := stagedPrefix + tag
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(BinDir(), name)
}

// DistDir holds binaries of this daemon's own version for the other platforms in the fleet, seeded by
// the extension, so the daemon can bring peers up to its version without any viewer relaying bytes.
func DistDir() string { return filepath.Join(config.Dir(), "dist") }

// PlatformFile is the bundled file name for a platform: vineyardd-<os>-<arch>[.exe].
func PlatformFile(goos, goarch string) string {
	name := binName + "-" + goos + "-" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

// DistBinary is where the stored build of version for goos/goarch lives.
func DistBinary(version, goos, goarch string) string {
	return filepath.Join(DistDir(), version, PlatformFile(goos, goarch))
}

// CleanDist drops stored builds of every version but keep: a daemon only ever distributes the version
// it is running, so anything else is dead weight left over from before an upgrade.
func CleanDist(keep string) {
	entries, err := os.ReadDir(DistDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.Name() != keep {
			_ = os.RemoveAll(filepath.Join(DistDir(), e.Name()))
		}
	}
}

// CleanStaged removes leftovers from earlier upgrades. Never touches the running executable (which,
// during the install step, is itself a staged file).
func CleanStaged() {
	self, _ := os.Executable()
	self, _ = filepath.EvalSymlinks(self)
	matches, _ := filepath.Glob(filepath.Join(BinDir(), stagedPrefix+"*"))
	for _, m := range matches {
		if same, _ := sameFile(m, self); same {
			continue
		}
		_ = os.Remove(m)
	}
}

// LaunchInstaller runs `<staged> install` detached from this process. The staged binary copies itself
// over the installed one and re-registers/restarts the service, which ends the calling daemon; it must
// therefore outlive us: its own session on Unix, a detached process on Windows, and its own transient
// unit under systemd (whose cgroup kill would otherwise take it down with the service).
func LaunchInstaller(staged string) error {
	logf, err := os.OpenFile(UpgradeLogFile(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	fmt.Fprintf(logf, "\n==== %s: installing %s\n", time.Now().Format(time.RFC3339), staged)
	var cmd *exec.Cmd
	if runtime.GOOS == "linux" && os.Getenv("INVOCATION_ID") != "" {
		if sr, err := exec.LookPath("systemd-run"); err == nil {
			cmd = exec.Command(sr, "--user", "--quiet", "--collect", "--setenv=VINEYARD_DIR="+config.Dir(),
				"-p", "StandardOutput=append:"+UpgradeLogFile(), "-p", "StandardError=append:"+UpgradeLogFile(), staged, "install")
		}
	}
	if cmd == nil {
		cmd = exec.Command(staged, "install")
		cmd.Stdout, cmd.Stderr = logf, logf
	}
	cmd.Dir = config.Dir()
	cmd.Env = append(os.Environ(), "VINEYARD_DIR="+config.Dir())
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start installer: %w", err)
	}
	return cmd.Process.Release()
}

// EnsureBinary copies the running executable into ~/.vineyard/bin unless it already runs from there.
func EnsureBinary() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	self, _ = filepath.EvalSymlinks(self)
	dst := InstalledBinary()
	if same, _ := sameFile(self, dst); same {
		return dst, nil
	}
	if err := os.MkdirAll(BinDir(), 0o755); err != nil {
		return "", err
	}
	// Never reuse a fixed temp name: the bootstrap flows upload the binary next to the destination and
	// run it from there, and truncating our own executable copies zero bytes.
	tmp := fmt.Sprintf("%s.tmp-%d", dst, os.Getpid())
	if same, _ := sameFile(self, tmp); same {
		return "", fmt.Errorf("refusing to overwrite the running executable %s", self)
	}
	in, err := os.Open(self)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return "", err
	}
	n, err := io.Copy(out, in)
	if err != nil {
		out.Close()
		os.Remove(tmp)
		return "", err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return "", err
	}
	if n < 1<<20 {
		os.Remove(tmp)
		return "", fmt.Errorf("copied only %d bytes of %s; refusing to install a truncated binary", n, self)
	}
	// On Windows a rename over a running exe fails. The daemon is stopped before install, but the
	// file can stay locked for a moment after its process is killed, so retry for a few seconds.
	var renameErr error
	for i := 0; i < 20; i++ {
		if runtime.GOOS == "windows" {
			_ = os.Remove(dst)
		}
		if renameErr = os.Rename(tmp, dst); renameErr == nil || runtime.GOOS != "windows" {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if renameErr != nil {
		return "", renameErr
	}
	// The release signature travels with the binary, so this daemon can pass it on to its peers
	// (release.SigPath). A binary without one leaves none behind: a stale signature never verifies.
	if sig, err := os.ReadFile(self + ".sig"); err == nil {
		if err := os.WriteFile(dst+".sig.tmp", sig, 0o644); err == nil {
			_ = os.Rename(dst+".sig.tmp", dst+".sig")
		}
	} else {
		_ = os.Remove(dst + ".sig")
	}
	return dst, nil
}

func sameFile(a, b string) (bool, error) {
	sa, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	sb, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(sa, sb), nil
}

func Install() (string, error) {
	if runtime.GOOS == "windows" {
		// A running exe cannot be replaced. Only kill by image name when we are not that image
		// ourselves (an in-place `vineyardd.exe install` would otherwise terminate here).
		stopTask()
		if self, err := os.Executable(); err == nil {
			if same, _ := sameFile(self, InstalledBinary()); !same {
				_ = run("taskkill", "/IM", binName+".exe", "/F")
			}
			// Started from the Run key rather than the task; it exits once its daemon has.
			_ = run("taskkill", "/IM", launcherName, "/F")
		}
	}
	bin, err := EnsureBinary()
	if err != nil {
		return "", fmt.Errorf("install binary: %w", err)
	}
	switch runtime.GOOS {
	case "darwin":
		return installLaunchd(bin)
	case "linux":
		return installSystemd(bin)
	case "windows":
		return installSchtasks(bin)
	}
	return "", fmt.Errorf("unsupported OS %s", runtime.GOOS)
}

func Uninstall() (string, error) {
	switch runtime.GOOS {
	case "darwin":
		plist := launchdPlistPath()
		_ = run("launchctl", "bootout", fmt.Sprintf("gui/%d/%s", os.Getuid(), Label))
		_ = os.Remove(plist)
		return "launchd agent removed", nil
	case "linux":
		_ = run("systemctl", "--user", "disable", "--now", "vineyardd.service")
		_ = os.Remove(systemdUnitPath())
		_ = run("systemctl", "--user", "daemon-reload")
		return "systemd user unit removed", nil
	case "windows":
		uninstallWindows()
		return "scheduled task / Run entry removed", nil
	}
	return "", fmt.Errorf("unsupported OS %s", runtime.GOOS)
}

// RestartSelf restarts the service from inside the running daemon (the web app's Restart). On
// Windows `schtasks /End` kills the task's process, which is this one, so the restart would stop
// halfway with the daemon down. There a detached `vineyardd restart` does the bounce instead, the same
// way an upgrade's installer outlives the daemon it replaces. launchd and systemd restart the service
// themselves, so a direct call is fine there.
func RestartSelf() error {
	if runtime.GOOS != "windows" {
		return Restart()
	}
	logf, err := os.OpenFile(UpgradeLogFile(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	fmt.Fprintf(logf, "\n==== %s: restart requested by the daemon\n", time.Now().Format(time.RFC3339))
	cmd := exec.Command(InstalledBinary(), "restart")
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.Dir = config.Dir()
	cmd.Env = append(os.Environ(), "VINEYARD_DIR="+config.Dir())
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start restart helper: %w", err)
	}
	return cmd.Process.Release()
}

// Restart bounces the service so a new binary or config takes effect.
func Restart() error {
	switch runtime.GOOS {
	case "darwin":
		return restartLaunchd()
	case "linux":
		return run("systemctl", "--user", "restart", "vineyardd.service")
	case "windows":
		return restartWindows()
	}
	return fmt.Errorf("unsupported OS %s", runtime.GOOS)
}

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	noWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ---- macOS ---------------------------------------------------------------------------------------

func launchdPlistPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
}

func installLaunchd(bin string) (string, error) {
	plist := launchdPlistPath()
	content := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key>
  <array><string>%s</string><string>run</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ProcessType</key><string>Background</string>
  <key>LowPriorityIO</key><true/>
  <key>StandardOutPath</key><string>%s</string>
  <key>StandardErrorPath</key><string>%s</string>
  <key>EnvironmentVariables</key>
  <dict><key>VINEYARD_DIR</key><string>%s</string></dict>
</dict>
</plist>
`, Label, bin, LogFile(), LogFile(), config.Dir())
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(plist, []byte(content), 0o644); err != nil {
		return "", err
	}
	target := fmt.Sprintf("gui/%d", os.Getuid())
	service := target + "/" + Label
	_ = run("launchctl", "bootout", service) // ignore: may not be loaded
	// bootout can return while launchd is still removing the old job (it waits for the daemon to stop).
	// A bootstrap in that window fails, `load -w` then only marks the job enabled, and launchd finishes
	// the removal: nothing is loaded and the daemon stays down until someone installs again.
	waitLaunchdGone(service, 20*time.Second)
	var err error
	for i := 0; i < 5; i++ {
		if err = run("launchctl", "bootstrap", target, plist); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		// Over SSH without a GUI session `bootstrap gui/…` can fail; the legacy verb usually still works.
		if err2 := run("launchctl", "load", "-w", plist); err2 != nil {
			return "", fmt.Errorf("%v (fallback: %v)", err, err2)
		}
	}
	_ = run("launchctl", "kickstart", "-k", service)
	if !launchdLoaded(service) {
		return "", fmt.Errorf("launchd agent %s did not load (bootstrap: %v)", Label, err)
	}
	return "launchd agent " + Label + " installed and started", nil
}

// launchdLoaded reports whether the agent is loaded, in the GUI domain or (over SSH) the caller's own.
func launchdLoaded(service string) bool {
	return run("launchctl", "print", service) == nil || run("launchctl", "list", Label) == nil
}

func waitLaunchdGone(service string, timeout time.Duration) {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		if run("launchctl", "print", service) != nil {
			return
		}
	}
}

// restartLaunchd bounces the agent, loading it again when it is not loaded at all (an install that
// failed halfway leaves it so, and kickstart cannot start a job launchd does not know).
func restartLaunchd() error {
	target := fmt.Sprintf("gui/%d", os.Getuid())
	err := run("launchctl", "kickstart", "-k", target+"/"+Label)
	if err == nil {
		return nil
	}
	plist := launchdPlistPath()
	if _, statErr := os.Stat(plist); statErr != nil {
		return err
	}
	if err2 := run("launchctl", "bootstrap", target, plist); err2 != nil {
		return fmt.Errorf("%v; bootstrap: %v", err, err2)
	}
	return nil
}

// ---- Linux ---------------------------------------------------------------------------------------

func systemdUnitPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "systemd", "user", "vineyardd.service")
}

func installSystemd(bin string) (string, error) {
	unit := systemdUnitPath()
	content := fmt.Sprintf(`[Unit]
Description=Vineyard agent daemon
After=network-online.target

[Service]
ExecStart=%s run
Restart=always
RestartSec=3
Nice=10
Environment=VINEYARD_DIR=%s

[Install]
WantedBy=default.target
`, bin, config.Dir())
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(unit, []byte(content), 0o644); err != nil {
		return "", err
	}
	if err := run("systemctl", "--user", "daemon-reload"); err != nil {
		return "", err
	}
	if err := run("systemctl", "--user", "enable", "--now", "vineyardd.service"); err != nil {
		return "", err
	}
	_ = run("systemctl", "--user", "restart", "vineyardd.service")
	note := "systemd user unit installed and started"
	if out, err := exec.Command("loginctl", "show-user", os.Getenv("USER"), "-p", "Linger", "--value").Output(); err == nil && strings.TrimSpace(string(out)) != "yes" {
		note += "\nNOTE: run `loginctl enable-linger` so the daemon starts at boot without a login session."
	}
	return note, nil
}

// ---- Windows -------------------------------------------------------------------------------------
//
// A logon task is the Windows equivalent of a launchd agent, but `schtasks /Create /SC ONLOGON` is
// refused for non-elevated users ("Access is denied"). Creating the task from XML with a logon trigger
// scoped to the current user works without elevation, so that is tried first; the plain command is
// kept for elevated shells, and the per-user Run registry key is the last resort.

const runKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`

func installSchtasks(bin string) (string, error) {
	stopTask()
	_ = run("schtasks", "/Delete", "/TN", "Vineyard", "/F")
	_ = run("reg", "delete", runKey, "/v", "Vineyard", "/f")
	command, args := launchCommand(bin)
	tr := fmt.Sprintf(`"%s" %s`, command, args)

	var errs []string
	if xmlPath, err := writeTaskXML(bin); err == nil {
		defer os.Remove(xmlPath)
		if err := run("schtasks", "/Create", "/F", "/TN", "Vineyard", "/XML", xmlPath); err == nil {
			if err := run("schtasks", "/Run", "/TN", "Vineyard"); err != nil {
				return "", err
			}
			return "scheduled task 'Vineyard' installed and started (logs: " + LogFile() + ")", nil
		} else {
			errs = append(errs, err.Error())
		}
	} else {
		errs = append(errs, err.Error())
	}
	// A task registered from an elevated shell belongs to Administrators: a normal token can neither
	// delete nor re-create it, but may still change it in place. Pointing its action at the launcher is
	// all an upgrade needs; the rest of its definition stays as it was.
	if hasTask() {
		if err := run("schtasks", "/Change", "/TN", "Vineyard", "/TR", tr); err == nil {
			if err := run("schtasks", "/Run", "/TN", "Vineyard"); err != nil {
				return "", err
			}
			return "scheduled task 'Vineyard' updated in place (it was registered elevated, so it cannot be replaced) and started (logs: " + LogFile() + ")", nil
		} else {
			errs = append(errs, err.Error())
		}
	}
	if err := run("schtasks", "/Create", "/F", "/SC", "ONLOGON", "/RL", "LIMITED", "/TN", "Vineyard", "/TR", tr); err == nil {
		if err := run("schtasks", "/Run", "/TN", "Vineyard"); err != nil {
			return "", err
		}
		return "scheduled task 'Vineyard' installed and started (logs: " + LogFile() + ")", nil
	} else {
		errs = append(errs, err.Error())
	}
	if hasTask() {
		// The task stays and keeps starting vineyardd.exe at logon, which hands over to the launcher
		// (HandOffToLauncher). A Run key as well would start a second daemon.
		if err := startHidden(bin); err != nil {
			return "", err
		}
		return "the existing scheduled task 'Vineyard' could not be replaced or changed (registered elevated?); it starts the daemon through the launcher. Started now (logs: " + LogFile() + "). Errors:\n  " + strings.Join(errs, "\n  "), nil
	}
	// No task scheduler access at all: start at logon from the Run key and launch it now.
	if err := run("reg", "add", runKey, "/v", "Vineyard", "/t", "REG_SZ", "/d", tr, "/f"); err != nil {
		errs = append(errs, err.Error())
		return "", fmt.Errorf("could not register a logon task or Run key:\n  %s", strings.Join(errs, "\n  "))
	}
	if err := startHidden(bin); err != nil {
		return "", err
	}
	return "registered in HKCU Run (task scheduler refused: " + strings.Join(errs, "; ") + ") and started (logs: " + LogFile() + ")", nil
}

// launchCommand is what the logon task (or Run key) executes to start the daemon: the windowless
// launcher when there is one, so no console window appears, else the daemon itself.
func launchCommand(bin string) (command, args string) {
	if l := installLauncher(); l != "" {
		return l, "run"
	}
	return bin, "run"
}

// startHidden launches the daemon detached, without a console window.
func startHidden(bin string) error {
	if l := installLauncher(); l != "" {
		cmd := exec.Command(l, "run")
		cmd.Dir = config.Dir()
		detach(cmd)
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}
	return run("powershell", "-NoProfile", "-Command", fmt.Sprintf(`Start-Process -WindowStyle Hidden -FilePath '%s' -ArgumentList 'run'`, strings.ReplaceAll(bin, "'", "''")))
}

func hasTask() bool { return run("schtasks", "/Query", "/TN", "Vineyard") == nil }

func restartWindows() error {
	if hasTask() {
		stopTask()
		return run("schtasks", "/Run", "/TN", "Vineyard")
	}
	_ = run("taskkill", "/IM", binName+".exe", "/F")
	waitDaemonExit(readPID(), 5*time.Second)
	return startHidden(InstalledBinary())
}

// stopTask ends the logon task and waits until the daemon it ran has exited. The task's process is
// the launcher, so `/End` kills only that; the daemon notices (WatchLauncher) and shuts down, and a
// start before it has let go of its port and binary would fail. A task from before the launcher runs
// the daemon itself, which `/End` kills directly (and which wrote no pid file to wait on). The task also allows a single instance
// (IgnoreNew), so a /Run while the old one is still marked running is silently dropped.
func stopTask() {
	pid := readPID()
	_ = run("schtasks", "/End", "/TN", "Vineyard")
	waitTaskStopped(10 * time.Second)
	// A daemon the task did not start itself (the Run key, or a hand-off from an old task) runs under
	// a launcher /End does not reach; ending that launcher makes the daemon shut down the same way.
	_ = run("taskkill", "/IM", launcherName, "/F")
	waitDaemonExit(pid, 10*time.Second)
}

// waitTaskStopped polls until the Vineyard task no longer reports Running, or the timeout passes.
func waitTaskStopped(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		cmd := exec.Command("schtasks", "/Query", "/TN", "Vineyard", "/FO", "CSV", "/NH")
		noWindow(cmd)
		out, err := cmd.Output()
		if err != nil || !taskRunning(string(out)) {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// taskRunning reads the Status column of `schtasks /Query /FO CSV /NH`.
func taskRunning(csv string) bool {
	for _, line := range strings.Split(csv, "\n") {
		f := strings.Split(strings.TrimSpace(line), `","`)
		if len(f) >= 3 && strings.Trim(f[len(f)-1], `"`) == "Running" {
			return true
		}
	}
	return false
}

func uninstallWindows() {
	stopTask()
	_ = run("schtasks", "/Delete", "/TN", "Vineyard", "/F")
	_ = run("reg", "delete", runKey, "/v", "Vineyard", "/f")
	_ = run("taskkill", "/IM", binName+".exe", "/F")
	_ = run("taskkill", "/IM", launcherName, "/F")
	_ = os.Remove(filepath.Join(BinDir(), launcherName))
}

// writeTaskXML writes a Task Scheduler definition (UTF-16LE, as schtasks expects) for a logon task
// that runs as the current user with least privilege, never times out, and restarts if it dies.
func writeTaskXML(bin string) (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	command, args := launchCommand(bin)
	xml := taskXML(command, args, u.Username)
	path := filepath.Join(config.Dir(), "vineyard-task.xml")
	if err := os.WriteFile(path, xml, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func taskXML(command, args, username string) []byte {
	esc := func(s string) string {
		return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
	}
	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>Vineyard agent daemon</Description></RegistrationInfo>
  <Triggers>
    <LogonTrigger><Enabled>true</Enabled><UserId>%s</UserId></LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author"><UserId>%s</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>true</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>true</Hidden>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>7</Priority>
    <RestartOnFailure><Interval>PT1M</Interval><Count>10</Count></RestartOnFailure>
  </Settings>
  <Actions Context="Author">
    <Exec><Command>%s</Command><Arguments>%s</Arguments></Exec>
  </Actions>
</Task>
`, esc(username), esc(username), esc(command), esc(args))
	// UTF-16LE with BOM.
	runes := utf16.Encode([]rune(body))
	out := make([]byte, 0, 2*len(runes)+2)
	out = append(out, 0xFF, 0xFE)
	for _, r := range runes {
		out = append(out, byte(r), byte(r>>8))
	}
	return out
}
