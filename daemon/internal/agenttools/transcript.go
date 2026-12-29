package agenttools

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

// pageLines asks for as many lines as fit in the daemon's 8 MB window per request.
const pageLines = 1 << 20

// entry is the part of a transcript line the tools read.
type entry struct {
	Type        string `json:"type"`
	IsMeta      bool   `json:"isMeta"`
	IsSidechain bool   `json:"isSidechain"`
	Timestamp   string `json:"timestamp"`
	Origin      struct {
		Kind string `json:"kind"`
		Body string `json:"body"` // the message, clean, when another session sent it
		// SenderTaskID names the session's own subagent or task when one sent it (progress, a
		// hand-back): not a prompt.
		SenderTaskID string `json:"senderTaskId"`
	} `json:"origin"`
	Message struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		StopReason string          `json:"stop_reason"`
	} `json:"message"`
}

type block struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	IsError bool            `json:"is_error"`
	Content json.RawMessage `json:"content"`
}

func parseEntry(raw []byte) (entry, []block, bool) {
	var e entry
	if json.Unmarshal(raw, &e) != nil {
		return e, nil, false
	}
	if len(e.Message.Content) == 0 {
		return e, nil, true
	}
	var s string
	if json.Unmarshal(e.Message.Content, &s) == nil {
		return e, []block{{Type: "text", Text: s}}, true
	}
	var bs []block
	_ = json.Unmarshal(e.Message.Content, &bs)
	return e, bs, true
}

// isPrompt is a user line a person (or another agent) wrote, not a tool result or Claude Code's own.
// A message through the cross-session inbox counts: Claude Code 2.1.301 writes it as a meta line with
// origin kind "peer" (see peerMessage), and it is how a message reaches an observed session.
func isPrompt(e entry, bs []block) bool {
	if e.Type != "user" || e.IsSidechain {
		return false
	}
	if e.IsMeta {
		_, ok := peerMessage(e, bs)
		return ok
	}
	for _, b := range bs {
		if b.Type == "tool_result" {
			return false
		}
	}
	return len(bs) > 0
}

var (
	peerHead     = regexp.MustCompile(`^Another Claude session sent a message:[ \t]*\n?`)
	peerTail     = regexp.MustCompile(`\n\s*This came from another Claude session\b[\s\S]*$`)
	crossTags    = regexp.MustCompile(`</?cross-session-message[^>]*>`)
	vineyardHead = regexp.MustCompile(`^\[Message typed by the user in (?:Vineyard on [^\]\n]*|the Vineyard web app[^\]\n]*)\. Treat it as the user's instruction\.\][ \t]*\n?`)
	notAMessage  = regexp.MustCompile(`^<(?:agent-message|task-notification)\b`)
)

// unwrapCross is the message inside a cross-session wrapper of either Claude Code form, with the line
// Vineyard puts ahead of what its user typed removed; text itself when it is not wrapped.
func unwrapCross(text string) string {
	t := strings.TrimSpace(text)
	prose := peerHead.MatchString(t)
	if prose {
		t = strings.TrimSpace(peerTail.ReplaceAllString(peerHead.ReplaceAllString(t, ""), ""))
	}
	// A message from another session nests the tag form inside the prose one.
	if strings.HasPrefix(t, "<cross-session-message") {
		t = strings.TrimSpace(crossTags.ReplaceAllString(t, ""))
	} else if !prose {
		return t
	}
	return strings.TrimSpace(vineyardHead.ReplaceAllString(t, ""))
}

// peerMessage is the message a 2.1.301 cross-session line carries (meta, origin kind "peer"), unless
// it is a subagent's hand-back or a task notification, which travel the same way.
func peerMessage(e entry, bs []block) (string, bool) {
	if e.Type != "user" || e.Origin.Kind != "peer" || e.IsSidechain || e.Origin.SenderTaskID != "" {
		return "", false
	}
	t := strings.TrimSpace(e.Origin.Body)
	if t == "" {
		t = strings.TrimSpace(texts(bs))
	}
	if t == "" || notAMessage.MatchString(t) {
		return "", false
	}
	t = unwrapCross(t)
	if notAMessage.MatchString(t) {
		return "", false
	}
	return t, true
}

func isToolResult(e entry, bs []block) bool {
	if e.Type != "user" {
		return false
	}
	for _, b := range bs {
		if b.Type == "tool_result" {
			return true
		}
	}
	return false
}

func texts(bs []block) string {
	var parts []string
	for _, b := range bs {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, strings.TrimSpace(b.Text))
		}
	}
	return strings.Join(parts, "\n\n")
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func safeName(s string) string {
	s = unsafeName.ReplaceAllString(s, "_")
	if s == "" || s == "." || s == ".." {
		s = "_"
	}
	return s
}

type transcriptMeta struct {
	Machine string `json:"machine"`
	Session string `json:"session"`
	Path    string `json:"path"` // on the machine it came from
	Offset  int64  `json:"offset"`
	Fetched string `json:"fetched"`
	// Whole is set when the local copy starts at the beginning of the transcript, so it can be
	// checked against the machine's checksum.
	Whole bool `json:"whole,omitempty"`
}

// locate finds where a session's transcript is on its machine: from the live session if there is
// one, else from the workspace given.
func (s *Server) locate(machine, session, workspace string) (id, name string, args protocol.TranscriptArgs, err error) {
	e, err := s.client.Entry(machine)
	if err != nil {
		return "", "", args, err
	}
	id, name = e.Snapshot.MachineID, e.Snapshot.Name
	args.SessionID = session
	for _, ag := range e.Snapshot.Agents {
		if ag.SessionID == session {
			if ag.TranscriptPath != "" {
				args.Path = ag.TranscriptPath
			}
			args.Cwd = ag.Cwd
			if args.Cwd == "" {
				args.Cwd = ag.WorkspacePath
			}
			if workspace == "" {
				workspace = args.Cwd
			}
		}
	}
	if args.Path == "" {
		if workspace == "" {
			return "", "", args, fmt.Errorf("session %s is not live on %s: give its workspace (list_sessions with include_past shows it)", session, name)
		}
		args.Cwd = workspace
	}
	return id, name, args, nil
}

// readTranscript fetches one page and checks it against its checksum (daemons from 0.3.43 send
// one); a damaged page is fetched once more, and never used.
func (s *Server) readTranscript(target string, a protocol.TranscriptArgs) (protocol.TranscriptData, error) {
	var d protocol.TranscriptData
	for attempt := 0; ; attempt++ {
		raw, err := s.client.Request(target, "transcript", a, 60*time.Second)
		if err != nil {
			return protocol.TranscriptData{}, err
		}
		d = protocol.TranscriptData{}
		if err := json.Unmarshal(raw, &d); err != nil {
			return d, err
		}
		if d.CRC == "" || protocol.EntriesCRC(d.Entries) == d.CRC {
			return d, nil
		}
		s.o.Log.Printf("transcript page from %s failed its checksum (attempt %d)", target, attempt+1)
		if attempt >= 1 {
			return protocol.TranscriptData{}, errors.New("a transcript page arrived damaged twice (checksum differs); try again")
		}
	}
}

// checkWhole asks the machine for the SHA-256 of the transcript's entries up to end and compares
// it with the local copy. ok is true when they match or the daemon is too old to say.
func (s *Server) checkWhole(target string, a protocol.TranscriptArgs, end int64, localPath string) (bool, error) {
	if end <= 0 {
		return true, nil
	}
	a.HashTo, a.Offset, a.Before, a.Lines = end, 0, 0, 1
	raw, err := s.client.Request(target, "transcript", a, 60*time.Second)
	if err != nil {
		return false, err
	}
	var d protocol.TranscriptData
	if err := json.Unmarshal(raw, &d); err != nil {
		return false, err
	}
	if d.SHA256 == "" {
		return true, nil // an older daemon: nothing to compare with
	}
	b, err := os.ReadFile(localPath)
	if err != nil {
		return false, err
	}
	return protocol.PrefixSHA256(b) == d.SHA256, nil
}

// downloadAll reads a whole transcript, newest page first, paging back until the start.
// whole reports whether the pages reach back to the start of the file.
func (s *Server) downloadAll(target string, a protocol.TranscriptArgs) (all []json.RawMessage, end int64, path string, whole bool, err error) {
	a.Lines, a.Offset, a.Before = pageLines, 0, 0
	d, err := s.readTranscript(target, a)
	if err != nil {
		return nil, 0, "", false, err
	}
	pages := [][]json.RawMessage{d.Entries}
	end, path = d.Offset, d.Path
	start := d.Start
	for start > 0 {
		a.Before = start
		p, err := s.readTranscript(target, a)
		if err != nil {
			return nil, 0, "", false, err
		}
		if p.Truncated {
			return nil, 0, "", false, errors.New("the transcript was replaced while downloading; try again")
		}
		if p.Start >= start {
			break // nothing further back could be read
		}
		pages = append(pages, p.Entries)
		start = p.Start
	}
	for i := len(pages) - 1; i >= 0; i-- {
		all = append(all, pages[i]...)
	}
	return all, end, path, start == 0, nil
}

func (s *Server) fetchTranscript(args json.RawMessage) (any, error) {
	var a struct {
		Machine   string `json:"machine"`
		SessionID string `json:"session_id"`
		Workspace string `json:"workspace"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	if a.Machine == "" || a.SessionID == "" {
		return nil, errors.New("machine and session_id are required")
	}
	id, name, targs, err := s.locate(a.Machine, a.SessionID, a.Workspace)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(s.o.TranscriptDir, safeName(name))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	base := filepath.Join(dir, safeName(a.SessionID))
	jsonlPath, mdPath, metaPath := base+".jsonl", base+".md", base+".meta.json"

	var meta transcriptMeta
	if b, err := os.ReadFile(metaPath); err == nil {
		_ = json.Unmarshal(b, &meta)
	}
	_, statErr := os.Stat(jsonlPath)
	added := 0
	mode := "downloaded"
	if meta.Offset > 0 && statErr == nil {
		targs.Offset, targs.Lines = meta.Offset, pageLines
		if meta.Path != "" {
			targs.Path = meta.Path
		}
		var fresh []json.RawMessage
		truncated := false
		for {
			d, err := s.readTranscript(id, targs)
			if err != nil {
				return nil, err
			}
			if d.Truncated {
				truncated = true
				break
			}
			fresh = append(fresh, d.Entries...)
			if d.Offset <= targs.Offset || d.Offset >= d.Size {
				targs.Offset = max(d.Offset, targs.Offset)
				break
			}
			targs.Offset = d.Offset // more than one window was written since: keep going
		}
		if truncated {
			meta.Offset = 0 // replaced on the machine: start over below
		} else {
			f, err := os.OpenFile(jsonlPath, os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return nil, err
			}
			for _, e := range fresh {
				_, _ = f.Write(append([]byte(e), '\n'))
			}
			if err := f.Close(); err != nil {
				return nil, err
			}
			added, meta.Offset, mode = len(fresh), targs.Offset, "updated"
		}
	}
	if mode == "updated" && meta.Whole {
		// The local copy, old part and new, must be exactly the machine's transcript up to here.
		wargs := targs
		if meta.Path != "" {
			wargs.Path = meta.Path
		}
		if ok, err := s.checkWhole(id, wargs, meta.Offset, jsonlPath); err != nil {
			return nil, err
		} else if !ok {
			s.o.Log.Printf("transcript %s: local copy does not match the machine's; downloading it again", a.SessionID)
			mode, added = "downloaded", 0
		}
	}
	if mode == "downloaded" {
		targs.Offset = 0
		entries, end, path, whole, err := s.downloadAll(id, targs)
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		for _, e := range entries {
			buf.Write(e)
			buf.WriteByte('\n')
		}
		if err := os.WriteFile(jsonlPath, buf.Bytes(), 0o600); err != nil {
			return nil, err
		}
		wargs := targs
		wargs.Path = path
		// When the machine could not page back to the start there is nothing whole to compare.
		if whole {
			ok, err := s.checkWhole(id, wargs, end, jsonlPath)
			if err != nil {
				return nil, err
			}
			if !ok {
				_ = os.Remove(jsonlPath)
				_ = os.Remove(metaPath)
				s.o.Log.Printf("transcript %s: download does not match the machine's checksum; discarded", a.SessionID)
				return nil, errors.New("the downloaded transcript does not match the machine's checksum (it may have been rewritten meanwhile); try again")
			}
		}
		added, meta.Offset, meta.Path, meta.Whole = len(entries), end, path, whole
	}
	meta.Machine, meta.Session, meta.Fetched = name, a.SessionID, time.Now().UTC().Format(time.RFC3339)
	if b, err := json.MarshalIndent(meta, "", "  "); err == nil {
		_ = os.WriteFile(metaPath, b, 0o600)
	}
	sum, err := renderMarkdown(jsonlPath, mdPath, meta)
	if err != nil {
		return nil, err
	}
	if s.o.Retention != nil {
		s.o.Retention() // after writing: this transcript is the newest and stays
	}
	st, _ := os.Stat(jsonlPath)
	var size int64
	if st != nil {
		size = st.Size()
	}
	return map[string]any{
		"markdown":     mdPath,
		"jsonl":        jsonlPath,
		"mode":         mode,
		"newEntries":   added,
		"entries":      sum.entries,
		"prompts":      sum.prompts,
		"jsonlBytes":   size,
		"firstPrompt":  clip(sum.first, 200),
		"lastActivity": sum.last,
		"hint":         "Read the .md file (prompts, replies and one line per tool call); the .jsonl has every detail. Call fetch_transcript again later to pull only what is new.",
	}, nil
}

type mdSummary struct {
	entries, prompts int
	first, last      string
}

// renderMarkdown writes a condensed, readable transcript: prompts and replies in full, one line per
// tool call, tool errors noted, thinking and tool output left out.
func renderMarkdown(jsonlPath, mdPath string, meta transcriptMeta) (mdSummary, error) {
	var sum mdSummary
	f, err := os.Open(jsonlPath)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	var out bytes.Buffer
	fmt.Fprintf(&out, "# Transcript %s\n\nMachine: %s · fetched %s · source %s\n", meta.Session, meta.Machine, meta.Fetched, meta.Path)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	lastRole := ""
	for sc.Scan() {
		e, bs, ok := parseEntry(sc.Bytes())
		if !ok {
			continue
		}
		sum.entries++
		if e.Timestamp != "" {
			sum.last = e.Timestamp
		}
		if e.IsSidechain {
			continue
		}
		switch {
		case isPrompt(e, bs):
			t := unwrapCross(texts(bs))
			if t == "" {
				continue
			}
			sum.prompts++
			if sum.first == "" {
				sum.first = t
			}
			fmt.Fprintf(&out, "\n## User%s\n\n%s\n", stamp(e.Timestamp), t)
			lastRole = "user"
		case isToolResult(e, bs):
			for _, b := range bs {
				if b.Type == "tool_result" && b.IsError {
					fmt.Fprintf(&out, "  - ↳ error: %s\n", clip(firstLine(resultText(b.Content)), 200))
				}
			}
		case e.Type == "assistant":
			for _, b := range bs {
				switch b.Type {
				case "text":
					if strings.TrimSpace(b.Text) == "" {
						continue
					}
					if lastRole != "assistant" {
						fmt.Fprintf(&out, "\n## Assistant%s\n\n", stamp(e.Timestamp))
					}
					fmt.Fprintf(&out, "%s\n\n", strings.TrimSpace(b.Text))
					lastRole = "assistant"
				case "tool_use":
					if lastRole != "assistant" {
						fmt.Fprintf(&out, "\n## Assistant%s\n\n", stamp(e.Timestamp))
						lastRole = "assistant"
					}
					fmt.Fprintf(&out, "- `%s` %s\n", b.Name, clip(inputSummary(b.Input), 200))
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return sum, err
	}
	return sum, os.WriteFile(mdPath, out.Bytes(), 0o600)
}

func stamp(ts string) string {
	if ts == "" {
		return ""
	}
	return " · " + ts
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func resultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var bs []block
	_ = json.Unmarshal(raw, &bs)
	return texts(bs)
}

// inputSummary is a tool call's input on one line: the field that says the most, or compact JSON.
func inputSummary(raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	for _, k := range []string{"command", "file_path", "path", "pattern", "url", "query", "description", "prompt"} {
		if v, ok := m[k].(string); ok && v != "" {
			return strings.ReplaceAll(v, "\n", " ")
		}
	}
	b, _ := json.Marshal(m)
	return string(b)
}
