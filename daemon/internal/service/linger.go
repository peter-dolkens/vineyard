package service

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strings"
)

// A systemd user unit runs under the user's own systemd manager, and without linger that manager stops
// when the user's last login session ends, taking vineyardd with it until someone logs in again. Linger
// keeps the manager running from boot. Installs and upgrades run unattended, so printing advice was not
// enough: the installer turns linger on itself (polkit lets users do this for themselves on most
// distributions), and a daemon that finds it off says so in its log and its snapshot.

// loginctl runs loginctl with args and returns its combined output; tests replace it.
var loginctl = func(args ...string) (string, error) {
	out, err := exec.Command("loginctl", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// getenv reads the environment; tests replace it.
var getenv = os.Getenv

// lingerUser is the account whose linger setting matters: the one running this process.
func lingerUser() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return getenv("USER")
}

// lingerEnabled asks logind whether name lingers.
func lingerEnabled(name string) (bool, error) {
	out, err := loginctl("show-user", name, "-p", "Linger", "--value")
	if err != nil {
		if out != "" {
			return false, fmt.Errorf("%w: %s", err, out)
		}
		return false, err
	}
	return strings.TrimSpace(out) == "yes", nil
}

// ensureLinger turns linger on for name when it is off. It never fails the caller: the returned text is
// a line for the install output, empty when linger was already on, and a warning saying why when it
// could not be turned on.
func ensureLinger(name string) string {
	if name == "" {
		return "WARNING: could not tell which user this is, so linger was not checked; without it the daemon stops when your last login session ends. Run `loginctl enable-linger` as this user."
	}
	on, err := lingerEnabled(name)
	if err != nil {
		return fmt.Sprintf("WARNING: could not check linger for %s (loginctl show-user: %v); without it the daemon stops when your last login session ends. Run `loginctl enable-linger %s`.", name, err, name)
	}
	if on {
		return ""
	}
	if out, err := loginctl("enable-linger", name); err != nil {
		why := err.Error()
		if out != "" {
			why += ": " + out
		}
		return fmt.Sprintf("WARNING: linger is off for %s and `loginctl enable-linger %s` failed (%s). The daemon will stop whenever your last login session ends; have an administrator run `sudo loginctl enable-linger %s`.", name, name, why, name)
	}
	if on, err := lingerEnabled(name); err == nil && !on {
		return fmt.Sprintf("WARNING: `loginctl enable-linger %s` succeeded but linger still reads as off; the daemon may stop when your last login session ends.", name)
	}
	return "enabled linger for " + name + " so the daemon keeps running without a login session"
}

// systemdUserService reports whether this process was started by a systemd user manager: systemd sets
// INVOCATION_ID for every unit it starts and MANAGERPID to its own pid, which is 1 for the system
// manager.
func systemdUserService() bool {
	if getenv("INVOCATION_ID") == "" {
		return false
	}
	pid := getenv("MANAGERPID")
	return pid != "" && pid != "1"
}

// LingerWarning returns a warning when this daemon runs as a systemd user service on Linux and linger
// is off for its user, so the daemon will stop when the user's last login session ends. Otherwise "".
func LingerWarning() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	return lingerWarning(lingerUser())
}

func lingerWarning(name string) string {
	if !systemdUserService() || name == "" {
		return ""
	}
	on, err := lingerEnabled(name)
	if err != nil || on {
		return "" // logind unreachable: nothing we can say for certain
	}
	return fmt.Sprintf("linger is off for %s: this daemon runs under the user's systemd manager, which stops when the last login session ends and takes the daemon with it. Run `loginctl enable-linger %s` (or reinstall, which tries it).", name, name)
}
