package claude

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
)

// resumableModes are the permission modes a resume may put a session back into. bypassPermissions is
// not one: it is confirmed per session, by the user, each time.
var resumableModes = map[string]bool{"default": true, "acceptEdits": true, "plan": true, "auto": true, "dontAsk": true}

// lastModeWindows are how much of a transcript's end to search, growing while nothing is found.
var lastModeWindows = []int64{1 << 20, 8 << 20, 64 << 20}

// LastPermissionMode is the permission mode a session was last in, from its transcript, or "" when
// there is none a resume may restore. Claude Code brings back a resumed session's model and effort
// but not its mode (seen with 2.1.358): without a flag it starts in the settings' default.
func LastPermissionMode(claudeDir, cwd, sid string) string {
	path := TranscriptPath(claudeDir, cwd, sid)
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	for _, w := range lastModeWindows {
		from := max(0, st.Size()-w)
		buf := make([]byte, st.Size()-from)
		n, err := f.ReadAt(buf, from)
		if err != nil && err != io.EOF {
			return ""
		}
		buf = buf[:n]
		if from > 0 { // the first line is cut off, unless the window happens to start on one
			i := bytes.IndexByte(buf, '\n')
			buf = buf[i+1:]
		}
		if mode := lastModeIn(buf); mode != "" {
			if resumableModes[mode] {
				return mode
			}
			return ""
		}
		if from == 0 {
			break
		}
	}
	return ""
}

// lastModeIn returns the last top-level permissionMode of the JSON lines in buf. Tool calls can carry
// a field of that name deeper down, so a line that mentions it is decoded rather than pattern-matched.
func lastModeIn(buf []byte) string {
	for len(buf) > 0 {
		buf = bytes.TrimRight(buf, "\n")
		i := bytes.LastIndexByte(buf, '\n')
		line := buf[i+1:]
		buf = buf[:i+1]
		if !bytes.Contains(line, []byte(`"permissionMode"`)) {
			continue
		}
		var e struct {
			PermissionMode string `json:"permissionMode"`
			IsSidechain    bool   `json:"isSidechain"`
		}
		if json.Unmarshal(line, &e) == nil && e.PermissionMode != "" && !e.IsSidechain {
			return e.PermissionMode
		}
	}
	return ""
}

// TranscriptPath finds a session's transcript: under the folder it was started in, or else under any
// project. "" when there is none.
func TranscriptPath(claudeDir, cwd, sid string) string {
	if sid == "" || sid != filepath.Base(sid) {
		return ""
	}
	p := filepath.Join(claudeDir, "projects", EncodeProjectDir(cwd), sid+".jsonl")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	dirs, _ := os.ReadDir(filepath.Join(claudeDir, "projects"))
	for _, d := range dirs {
		p := filepath.Join(claudeDir, "projects", d.Name(), sid+".jsonl")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// Summary describes one session by its transcript; ok is false when it has none.
func Summary(claudeDir, cwd, sid string) (s SessionSummary, ok bool) {
	path := TranscriptPath(claudeDir, cwd, sid)
	if path == "" {
		return s, false
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() == 0 {
		return s, false
	}
	s = SessionSummary{SessionID: sid, Path: path, Mtime: st.ModTime().UnixMilli(), Size: st.Size(), Cwd: cwd}
	summarize(&s)
	return s, true
}
