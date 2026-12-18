package service

import (
	"errors"
	"strings"
	"testing"
)

// fakeLogind stands in for loginctl: linger is the current setting, enableErr what enable-linger
// returns (nil turns linger on), showErr what show-user returns.
type fakeLogind struct {
	linger    bool
	showErr   error
	enableErr error
	enableOut string
	calls     []string
}

func (f *fakeLogind) install(t *testing.T) {
	t.Helper()
	prev := loginctl
	loginctl = func(args ...string) (string, error) {
		f.calls = append(f.calls, strings.Join(args, " "))
		switch args[0] {
		case "show-user":
			if f.showErr != nil {
				return "Failed to connect to bus", f.showErr
			}
			if f.linger {
				return "yes", nil
			}
			return "no", nil
		case "enable-linger":
			if f.enableErr != nil {
				return f.enableOut, f.enableErr
			}
			f.linger = true
			return "", nil
		}
		t.Fatalf("unexpected loginctl %v", args)
		return "", nil
	}
	t.Cleanup(func() { loginctl = prev })
}

func fakeEnv(t *testing.T, env map[string]string) {
	t.Helper()
	prev := getenv
	getenv = func(k string) string { return env[k] }
	t.Cleanup(func() { getenv = prev })
}

func TestEnsureLingerAlreadyOn(t *testing.T) {
	f := &fakeLogind{linger: true}
	f.install(t)
	if got := ensureLinger("peter"); got != "" {
		t.Fatalf("want no note, got %q", got)
	}
	if len(f.calls) != 1 || f.calls[0] != "show-user peter -p Linger --value" {
		t.Fatalf("calls = %q", f.calls)
	}
}

func TestEnsureLingerEnables(t *testing.T) {
	f := &fakeLogind{}
	f.install(t)
	got := ensureLinger("peter")
	if !strings.HasPrefix(got, "enabled linger for peter") {
		t.Fatalf("note = %q", got)
	}
	if !f.linger {
		t.Fatal("linger was not enabled")
	}
	want := []string{"show-user peter -p Linger --value", "enable-linger peter", "show-user peter -p Linger --value"}
	if strings.Join(f.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}
}

func TestEnsureLingerEnableFailsKeepsGoing(t *testing.T) {
	f := &fakeLogind{enableErr: errors.New("exit status 1"), enableOut: "Could not enable linger: Access denied"}
	f.install(t)
	got := ensureLinger("peter")
	for _, want := range []string{"WARNING", "enable-linger peter", "Access denied", "sudo loginctl enable-linger peter"} {
		if !strings.Contains(got, want) {
			t.Fatalf("note %q lacks %q", got, want)
		}
	}
}

func TestEnsureLingerCannotCheck(t *testing.T) {
	f := &fakeLogind{showErr: errors.New("exit status 1")}
	f.install(t)
	got := ensureLinger("peter")
	if !strings.Contains(got, "WARNING") || !strings.Contains(got, "could not check linger") {
		t.Fatalf("note = %q", got)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "enable-linger") {
			t.Fatal("tried to enable linger without knowing its state")
		}
	}
}

func TestEnsureLingerNoUser(t *testing.T) {
	f := &fakeLogind{}
	f.install(t)
	if got := ensureLinger(""); !strings.Contains(got, "WARNING") {
		t.Fatalf("note = %q", got)
	}
	if len(f.calls) != 0 {
		t.Fatalf("calls = %q", f.calls)
	}
}

func TestLingerWarning(t *testing.T) {
	userUnit := map[string]string{"INVOCATION_ID": "abc", "MANAGERPID": "1234"}
	for _, tc := range []struct {
		name   string
		env    map[string]string
		linger bool
		showEr error
		warn   bool
	}{
		{"user service without linger", userUnit, false, nil, true},
		{"user service with linger", userUnit, true, nil, false},
		{"logind unreachable", userUnit, false, errors.New("exit status 1"), false},
		{"not under systemd", map[string]string{}, false, nil, false},
		{"system service", map[string]string{"INVOCATION_ID": "abc", "MANAGERPID": "1"}, false, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeEnv(t, tc.env)
			f := &fakeLogind{linger: tc.linger, showErr: tc.showEr}
			f.install(t)
			got := lingerWarning("peter")
			if (got != "") != tc.warn {
				t.Fatalf("warning = %q, want warning: %v", got, tc.warn)
			}
			if tc.warn && !strings.Contains(got, "loginctl enable-linger peter") {
				t.Fatalf("warning %q does not say how to fix it", got)
			}
			for _, c := range f.calls {
				if strings.HasPrefix(c, "enable-linger") {
					t.Fatal("the startup check must not change anything")
				}
			}
		})
	}
}
