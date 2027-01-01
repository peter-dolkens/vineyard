// Package protocol defines the newline-delimited JSON messages exchanged between daemons (peers) and
// between a daemon and a viewer (the VS Code extension or `vineyardd status`).
package protocol

import (
	"encoding/json"

	"github.com/peter-dolkens/vineyard/daemon/internal/model"
)

const Version = 1

// PeerAddr is everything known about how to reach one machine. Addr is the primary (the last address
// a dial succeeded on); Addrs holds up to 10 candidate host:port, most recently used or seen first,
// primary first of all. Daemons older than 0.3.21 send and read Addr only.
type PeerAddr struct {
	MachineID string   `json:"machineId"`
	Addr      string   `json:"addr"` // host:port
	Addrs     []string `json:"addrs,omitempty"`
	// Public are the machine's public mesh URLs (config.PublicMeshURL), dialled only after every
	// direct address and every relay has failed. Kept apart from Addrs so they never displace one.
	Public []string `json:"public,omitempty"`
	// Added is when someone last deliberately added this machine (Add Machine, an invite, peer add),
	// Unix ms. It beats any removal recorded before it; see Removal.
	Added int64 `json:"added,omitempty"`
}

// Removal records that a machine was removed from the fleet, and when (Unix ms). Removals travel in
// hellos and `removed` messages; the later of a removal and a deliberate add wins everywhere.
type Removal struct {
	MachineID string `json:"machineId"`
	At        int64  `json:"at"`
	// Keys are the removed machine's key fingerprints (config.KeyFingerprint) as the remover knew
	// them. They are revoked for good, and with them every certificate those keys signed.
	Keys []string `json:"keys,omitempty"`
}

// Vouch is a new certificate for a machine whose chain ran through one that was removed: another
// member signed its key again, so it stays in the fleet. Chain is PEM, leaf first. Vouches travel in
// hellos until the machine they are for presents a chain that is not revoked.
type Vouch struct {
	MachineID string `json:"machineId"`
	Chain     string `json:"chain"`
	At        int64  `json:"at"`
}

// Reissue replaces the fleet root (Rotate Fleet Key from 0.3.23). A new root signed Chains, a fresh
// certificate for each member's existing key, and was then thrown away; no private key travels.
// Signer (PEM chain, under the roots trusted before) is the rotating machine and Sig its signature
// (base64 ASN.1 ECDSA over ReissueDigest). Members accept it only from a signer whose key they already
// know for that machine. Older roots stay trusted until Until, then only Root is.
type Reissue struct {
	Root   string  `json:"root"`
	At     int64   `json:"at"`
	Until  int64   `json:"until"`
	Chains []Vouch `json:"chains"`
	// Bridge is the new root's key certified by the signer (then the signer's chain): members present
	// it behind their new certificate until Until, so machines still on the old root can verify them.
	Bridge string `json:"bridge"`
	Signer string `json:"signer"`
	Sig    string `json:"sig"`
}

type ReissueMsg struct {
	T       string  `json:"t"` // "reissue"
	Reissue Reissue `json:"reissue"`
}

// VouchMsg hands a machine its vouch ("vouch"), on a live link or to a connection refused for a
// revoked chain.
type VouchMsg struct {
	T     string `json:"t"` // "vouch"
	Vouch Vouch  `json:"vouch"`
}

// Removed tells connected peers about removals as they happen.
type Removed struct {
	T        string    `json:"t"` // "removed"
	Removals []Removal `json:"removals"`
}

// Envelope is decoded first to learn the message type.
type Envelope struct {
	T string `json:"t"`
}

type Hello struct {
	T         string `json:"t"`    // "hello"
	Role      string `json:"role"` // "peer" | "viewer"
	MachineID string `json:"machineId"`
	Name      string `json:"name,omitempty"`
	Version   string `json:"version,omitempty"`
	Protocol  int    `json:"protocol"`
	Listen    string `json:"listen,omitempty"`
	// Addrs lists every address the sender can be reached at (advertised name first, then LAN IPs),
	// so peers survive stale DNS and DHCP changes without anyone editing config.
	Addrs []string `json:"addrs,omitempty"`
	// Public are the sender's public mesh URLs, present while its web app serves the mesh behind a
	// public address. Members dial them last; see config/publicmesh.go.
	Public []string `json:"public,omitempty"`
	// SSHRoute is set when the sender reached the receiver through one of its SSH routes (ssh -W).
	// To the receiver the connection looks direct, from the route's host; it ranks the link as an SSH
	// one instead, so both ends keep the same link of two duplicates.
	SSHRoute string `json:"sshRoute,omitempty"`
	// Peers is every other member the sender knows and how to reach it, sent once per connection so
	// a machine that can reach any one member learns about all of them. It is never re-broadcast.
	Peers []PeerAddr `json:"peers,omitempty"`
	// Uplink marks a connection opened by a daemon that may keep it as its uplink (it cannot be
	// reached otherwise); the receiver allows it long silences.
	Uplink bool `json:"uplink,omitempty"`
	// Uplinks lists machines holding an uplink to the sender, so a watcher asks the sender first when
	// it needs a relay to one of them.
	Uplinks []string `json:"uplinks,omitempty"`
	// Removed is every removal the sender knows of, so removals reach the whole fleet.
	Removed []Removal `json:"removed,omitempty"`
	// Added is when the sender itself was last deliberately added (joined with an invite), so a
	// member still holding an older removal of it lets it back in.
	Added int64 `json:"added,omitempty"`
	// KeyAt is when the sender's fleet key was made (Unix ms, 0 = original); the side with the newer
	// key pushes it to the other in a rekey.
	KeyAt int64 `json:"keyAt,omitempty"`
	// RevokedKeys are every key fingerprint the sender knows to be revoked (removals); Vouches the
	// replacement certificates it carries for other machines. Both spread through hellos.
	RevokedKeys []string `json:"revokedKeys,omitempty"`
	Vouches     []Vouch  `json:"vouches,omitempty"`
	// Reissue is the newest re-issue still in its grace period, passed on to catch up stragglers.
	Reissue *Reissue `json:"reissue,omitempty"`
	// Caps are optional protocol features the sender understands (from 0.3.43): "snapd1" to receive
	// snapshots as snapf/snapd messages (package snapsync), "z1" for a compressed stream (wire.go).
	// A daemon uses a feature on a link only when both hellos list it; older daemons send none and
	// ignore the field, so they keep getting exactly what they always did.
	Caps []string `json:"caps,omitempty"`
}

// HasCap reports whether the hello lists capability c.
func (h Hello) HasCap(c string) bool {
	for _, x := range h.Caps {
		if x == c {
			return true
		}
	}
	return false
}

// KeySet is a fleet key and, during a rotation grace period, the certificates that bridge it to
// the previous key (see config/keys.go). PEM throughout.
type KeySet struct {
	Cert string `json:"cert"`
	Key  string `json:"key"`
	// Cross is the new key's certificate signed by the previous key, followed by any earlier cross
	// certificates when rotations overlap, so a machine on any key still in grace can verify it.
	Cross string `json:"cross,omitempty"`
	// Prev holds every earlier certificate still in grace.
	Prev      string `json:"prev,omitempty"`
	KeyAt     int64  `json:"keyAt"`
	PrevUntil int64  `json:"prevUntil,omitempty"`
	// Members are the machines that may be handed this key: those the rotating machine knew,
	// minus the ones it excluded. A machine claiming any other id never gets it pushed.
	Members []string `json:"members,omitempty"`
}

// Rekey passes a newer fleet key to a peer.
type Rekey struct {
	T    string `json:"t"` // "rekey"
	Keys KeySet `json:"keys"`
}

// RotateArgs asks the local daemon to rotate the fleet key (op "rotatekey", viewers only).
type RotateArgs struct {
	Exclude    []string `json:"exclude,omitempty"`
	GraceHours int      `json:"graceHours,omitempty"`
}

// DialbackArgs asks a member to try connecting to the sender at these addresses (op "dialback").
type DialbackArgs struct {
	Addrs []string `json:"addrs"`
	// Nonce goes back in the test connection's `probe` line, so the asker knows it was reached and
	// not some other machine on the same private address.
	Nonce string `json:"nonce,omitempty"`
}

// Probe opens the test connection of a dialback.
type Probe struct {
	T     string `json:"t"` // "probe"
	Nonce string `json:"nonce,omitempty"`
}

type DialbackResult struct {
	Reachable bool   `json:"reachable"`
	Error     string `json:"error,omitempty"`
}

type SnapshotMsg struct {
	T        string         `json:"t"` // "snapshot"
	Snapshot model.Snapshot `json:"snapshot"`
}

// SnapFull ("snapf") is one machine's whole snapshot in the wire shape of package snapsync, sent to
// links that advertised snapsync.Cap. Src is the machine it describes; Epoch and Seq name the state
// (Epoch changes every time the source daemon starts, Seq every time its snapshot changes) and Dig is
// the source's digest of it, which relays pass on unchanged. Meta carries the fleet entry's own
// fields on viewer links; peers leave it out.
type SnapFull struct {
	T     string          `json:"t"`
	Src   string          `json:"src"`
	Epoch string          `json:"ep"`
	Seq   uint64          `json:"seq"`
	Dig   string          `json:"dig"`
	State json.RawMessage `json:"state"`
	Meta  *EntryMeta      `json:"meta,omitempty"`
}

// SnapDelta ("snapd") takes the receiver from state Base (whose digest is BaseDig) to state Seq
// (digest Dig) of the same Epoch. Without a Patch it changes only Meta, and Seq equals Base.
type SnapDelta struct {
	T       string          `json:"t"`
	Src     string          `json:"src"`
	Epoch   string          `json:"ep"`
	Base    uint64          `json:"base"`
	BaseDig string          `json:"bdig"`
	Seq     uint64          `json:"seq"`
	Dig     string          `json:"dig"`
	Patch   json.RawMessage `json:"patch,omitempty"`
	Meta    *EntryMeta      `json:"meta,omitempty"`
}

// Resync ("resync") asks the far end for a full snapshot of Src: the receiver found its copy wrong
// or missing (Reason says how) and has thrown it away.
type Resync struct {
	T      string `json:"t"`
	Src    string `json:"src"`
	Reason string `json:"reason,omitempty"`
}

// EntryMeta is a FleetEntry without its snapshot.
type EntryMeta struct {
	Online     bool   `json:"online"`
	Via        string `json:"via"`
	LastSeen   int64  `json:"lastSeen"`
	ReceivedAt int64  `json:"receivedAt"`
}

// Sync is sent right after hello: everything the sender knows, so a fresh connection needs no history.
type Sync struct {
	T       string             `json:"t"` // "sync"
	Entries []model.FleetEntry `json:"entries"`
}

type Ping struct {
	T string `json:"t"` // "ping" | "pong"
}

type PeersMsg struct {
	T     string     `json:"t"` // "peers"
	Peers []PeerAddr `json:"peers"`
}

// Fleet is the viewer's full picture; Update is one entry that changed.
type Fleet struct {
	T       string             `json:"t"` // "fleet"
	Self    string             `json:"self"`
	Entries []model.FleetEntry `json:"entries"`
	Peers   []PeerStatus       `json:"peers"`
}

type Update struct {
	T     string           `json:"t"` // "update"
	Entry model.FleetEntry `json:"entry"`
}

type PeerStatus struct {
	MachineID string `json:"machineId"`
	Addr      string `json:"addr"`
	Connected bool   `json:"connected"`
	// Via is how the link runs: "direct", "relay:<machine id>" when another member relays it,
	// "ssh:<route>" through one of our SSH routes (mesh/sshroute.go), or "public:<host>" over the
	// machine's public address (config/publicmesh.go).
	Via string `json:"via,omitempty"`
	// LastError is why the last dial failed. While relayed it says why the direct path did not work.
	LastError string `json:"lastError,omitempty"`
	LastSeen  int64  `json:"lastSeen,omitempty"`
}

// Tunnel messages set up a one-hop relay. Each is the first line on a fresh fleet-TLS connection,
// except tunnel-callback, which travels on an existing link.
//
//	tunnel          requester -> relay   "splice me through to Target"
//	tunnel-in       relay -> target      "this connection carries a relayed peer; be its TLS server"
//	tunnel-callback relay -> target      "I cannot dial you: open a fresh connection to me for ID"
//	tunnel-accept   target -> relay      that fresh connection, naming ID
//
// After tunnel-ok the requester and the target run their own TLS handshake inside the spliced bytes,
// so the relay only ever copies ciphertext, and then the ordinary hello and serve loop.
type Tunnel struct {
	T      string `json:"t"`
	ID     string `json:"id"`
	Target string `json:"target,omitempty"`
	From   string `json:"from,omitempty"`
	Relay  string `json:"relay,omitempty"`
}

// TunnelResult is the relay's one reply to a tunnel request.
type TunnelResult struct {
	T     string `json:"t"` // "tunnel-ok" | "tunnel-fail"
	ID    string `json:"id"`
	Error string `json:"error,omitempty"`
}

type PeersUpdate struct {
	T     string       `json:"t"` // "peerstatus"
	Peers []PeerStatus `json:"peers"`
}

// Request/Response carry one-shot operations (fetch a transcript, force a probe) from a viewer to any
// machine; the local daemon relays to the target over its direct peer connection.
type Request struct {
	T      string          `json:"t"` // "req"
	ID     string          `json:"id"`
	Target string          `json:"target"` // machineId
	Op     string          `json:"op"`     // "transcript" | "probe" | "ping"
	Args   json.RawMessage `json:"args,omitempty"`
}

type Response struct {
	T     string          `json:"t"` // "res"
	ID    string          `json:"id"`
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error string          `json:"error,omitempty"`
}

type TranscriptArgs struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	Lines     int    `json:"lines,omitempty"`
	// Offset, when > 0, asks for only the complete lines written after this byte offset (as returned
	// in a previous TranscriptData.Offset). Lets a viewer stream a live transcript cheaply.
	Offset int64 `json:"offset,omitempty"`
	// Before, when > 0, asks instead for the Lines complete lines that end before this byte offset
	// (a previous TranscriptData.Start): older history, for a viewer scrolling back.
	Before int64 `json:"before,omitempty"`
	// HashTo, when > 0, asks for no entries but the SHA-256 of every entry before this byte offset
	// (TranscriptData.SHA256), to check a whole download. Older daemons ignore it.
	HashTo int64 `json:"hashTo,omitempty"`
}

type TranscriptData struct {
	Path    string            `json:"path"`
	Entries []json.RawMessage `json:"entries"`
	// Offset is the byte position just after the last complete line returned; pass it back to get
	// only newer lines. Size is the file size at read time.
	Offset int64 `json:"offset"`
	Size   int64 `json:"size"`
	// Start is the byte position of the first line returned; pass it back as Before to page further
	// back. 0 means the entries reach the start of the file. Older daemons leave it out.
	Start int64 `json:"start"`
	// Truncated is true when the file shrank or was replaced since the caller's offset (re-read), or
	// since the Before it gave (nothing is returned then: start over with a tail).
	Truncated bool `json:"truncated,omitempty"`
	// CRC is the CRC-32C of Entries, each followed by a newline (EntriesCRC); SHA256 answers HashTo
	// (EntriesSHA256 of the entries before it). Older daemons leave both out.
	CRC    string `json:"crc,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// Join is the only message an unauthenticated (no client certificate) connection may send, and only
// while the receiving daemon has an outstanding invite. Joined delivers fleet membership.
type Join struct {
	T         string `json:"t"` // "join"
	Token     string `json:"token"`
	MachineID string `json:"machineId"`
	Name      string `json:"name,omitempty"`
	Listen    string `json:"listen,omitempty"` // joiner's advertised host:port, if it can accept connections
	// PublicKey is the joiner's own key (PEM), which the inviter certifies. From 0.3.23 an invite
	// never hands out a private key.
	PublicKey string `json:"publicKey,omitempty"`
}

type Joined struct {
	T     string `json:"t"` // "joined"
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	Cert  string `json:"cert,omitempty"` // PEM: the fleet roots to trust
	Key   string `json:"key,omitempty"`  // PEM: only from inviters before 0.3.23
	// Chain is the joiner's new certificate chain (PEM, leaf first), signed by the inviter.
	Chain string     `json:"chain,omitempty"`
	Peers []PeerAddr `json:"peers,omitempty"`
	// Added is when the inviter admitted the joiner (Unix ms); the joiner puts it in its hellos.
	Added int64 `json:"added,omitempty"`
	// During a rotation grace period, the bridge certificates and the key's timing (see KeySet).
	Cross     string `json:"cross,omitempty"`
	Prev      string `json:"prev,omitempty"`
	KeyAt     int64  `json:"keyAt,omitempty"`
	PrevUntil int64  `json:"prevUntil,omitempty"`
}

// Invite is what gets encoded into the shareable code.
type Invite struct {
	V           int      `json:"v"`
	Addrs       []string `json:"a"` // inviter addresses to try, host:port
	Fingerprint string   `json:"f"` // base64url(SHA-256(cert DER))[:22] – pins the inviter
	Token       string   `json:"t"` // single-use secret
	Name        string   `json:"n"` // inviter display name
	MachineID   string   `json:"m"` // inviter machine id
}

const InvitePrefix = "vineyard:"

// SendArgs posts a message into a running session on the target machine.
type SendArgs struct {
	SessionID string `json:"sessionId"`
	Text      string `json:"text"`
	// Attachments ride along with the prompt: image blocks and inlined files for a managed session,
	// inlined text only over the cross-session inbox (images are refused there).
	Attachments []model.Attachment `json:"attachments,omitempty"`
	// Origin is set when another agent sent this through Vineyard's tools (see AgentOrigin).
	Origin *AgentOrigin `json:"origin,omitempty"`
}

// AgentOrigin names the agent behind a send or spawn made with Vineyard's agent tools: the machine
// and session it runs as, and how many agent-to-agent hops the message has made (1 when the sender
// was itself prompted by a person). The receiving daemon refuses it unless its own agentTools allow
// driving, bounds the hops when a limit is set, and marks the text as coming from an agent, not the user.
type AgentOrigin struct {
	Machine string `json:"machine"`
	Session string `json:"session,omitempty"`
	Hops    int    `json:"hops"`
}

// OriginArgs is the part of spawn's arguments that says another agent asked for it.
type OriginArgs struct {
	Origin *AgentOrigin `json:"origin,omitempty"`
}

// PutFileArgs sends a file to a machine in chunks ("putfile"), for a session there: it lands in
// ~/.vineyard/received/<session>/ and, on the last chunk, the session is told where. ID names the
// transfer (the sender's choice); every chunk carries the whole file's Name, Size and SHA256, and
// must continue exactly where the last one ended. Origin is set when an agent sent it.
type PutFileArgs struct {
	ID        string       `json:"id"`
	SessionID string       `json:"sessionId"`
	Name      string       `json:"name"`
	Size      int64        `json:"size"`
	SHA256    string       `json:"sha256"`
	Offset    int64        `json:"offset"`
	Data      string       `json:"data,omitempty"` // base64
	Done      bool         `json:"done,omitempty"`
	Note      string       `json:"note,omitempty"` // said to the session with the file's path
	Origin    *AgentOrigin `json:"origin,omitempty"`
	// CRC is the CRC-32C of this chunk's decoded data (ChunkCRC). Prefix, on a chunk that resumes an
	// interrupted transfer, is the SHA-256 of the Offset bytes before it. Both optional (checksum.go).
	CRC    string `json:"crc,omitempty"`
	Prefix string `json:"prefix,omitempty"`
}

// PutFileResult: Received is how many bytes are in so far; on the last chunk Path is where the file
// is on that machine, and Delivered whether the session was told (DeliverError why not).
type PutFileResult struct {
	Received     int64  `json:"received"`
	Path         string `json:"path,omitempty"`
	Delivered    bool   `json:"delivered,omitempty"`
	DeliverError string `json:"deliverError,omitempty"`
}

// AgentToolsArgs sets which Vineyard tools a machine gives its sessions ("agenttools"); At is when
// the setting was chosen, and a daemon keeps the later of two choices. HopLimit goes with it (0 is no
// limit); viewers from before hop limits leave it out.
type AgentToolsArgs struct {
	Tools    []string `json:"tools"`
	At       int64    `json:"at"`
	HopLimit *int     `json:"hopLimit,omitempty"`
}

// AgentReplyTag opens the message that delivers an agent's reply to the session that asked for it.
const AgentReplyTag = "<vineyard-agent-reply"

// HasCapArgs asks a machine whether it has these programs on its login shell's PATH ("hascap").
type HasCapArgs struct {
	Names []string `json:"names"`
}

// AgentPairArgs is the user's answer to two sessions messaging each other ("agentpair"): "stop"
// refuses their messages until "allow", "mute" stops mentioning them.
type AgentPairArgs struct {
	A      string `json:"a"`
	B      string `json:"b"`
	Action string `json:"action"`
}

// AgentHopsArgs asks how many agent-to-agent hops brought the latest message into a session
// ("agenthops"), so a message it sends on carries one more.
type AgentHopsArgs struct {
	SessionID string `json:"sessionId"`
}

// UpgradeArgs streams a new vineyardd binary to the target machine in base64 chunks. The first chunk
// (Offset 0) opens a staging file for SHA256; every chunk must continue exactly where the last one
// ended; Done on the final chunk verifies the hash and hands over to the new binary, which installs
// itself and restarts the service. A daemon accepts "upgrade" from a viewer (relayed by the viewer's
// local daemon) and from a peer: after a daemon is upgraded it pushes its own version to every peer
// that reports an older one, so the extension only ever has to update the daemon next to it.
//
// The same chunk stream under the "stage" op stores a binary for another platform (Platform set to
// "<os>-<arch>", Version equal to the receiving daemon's own) in that daemon's distribution store
// instead of installing it. A second sender starting at Offset 0 while an upload of the same digest is
// active is answered with an "already in progress" error; an upload idle for a minute is abandoned.
type UpgradeArgs struct {
	Version  string `json:"version"`            // version of the binary being sent
	SHA256   string `json:"sha256"`             // hex digest of the whole file
	Size     int64  `json:"size"`               // total bytes
	Offset   int64  `json:"offset"`             // byte offset of this chunk
	Data     string `json:"data,omitempty"`     // base64 chunk
	Done     bool   `json:"done,omitempty"`     // last chunk: verify and install (or store)
	Force    bool   `json:"force,omitempty"`    // install even if the version matches or is older than the running one
	Platform string `json:"platform,omitempty"` // "stage" only: "<os>-<arch>" of the binary
	// Signature is the release signature (package release) for this binary, sent with the final
	// chunk. Daemons from 0.3.23 refuse a binary without a valid one unless allowUnsignedUpgrades.
	Signature json.RawMessage `json:"signature,omitempty"`
	// CRC and Prefix as in PutFileArgs (checksum.go).
	CRC    string `json:"crc,omitempty"`
	Prefix string `json:"prefix,omitempty"`
}

type UpgradeResult struct {
	Received  int64  `json:"received"`            // bytes staged so far
	Installed bool   `json:"installed,omitempty"` // the new binary was verified and is taking over
	Stored    bool   `json:"stored,omitempty"`    // "stage": the binary is in the distribution store
	Version   string `json:"version,omitempty"`   // version reported by the staged binary
}

// DistResult answers "dist": which platforms this daemon can already upgrade (its own build plus the
// store), and which its known peers run that it has no binary for. The extension seeds Want.
type DistResult struct {
	Version string   `json:"version"`        // the daemon's own version, the only one it distributes
	Have    []string `json:"have"`           // "<os>-<arch>" available now
	Want    []string `json:"want,omitempty"` // "<os>-<arch>" of peers that Have does not cover
}

// ConfigureArgs changes a running managed session's model, effort or permission mode. A nil field is
// left alone; an empty string resets to Claude Code's default where that makes sense (model).
type ConfigureArgs struct {
	SessionID      string  `json:"sessionId"`
	Model          *string `json:"model,omitempty"`
	Effort         *string `json:"effort,omitempty"`
	PermissionMode *string `json:"permissionMode,omitempty"`
	// Remember makes it the choice new sessions in this workspace, and on this machine, start with.
	Remember bool `json:"remember,omitempty"`
}

// SessionsArgs lists past transcripts on the target machine (Cwd narrows to one workspace).
type SessionsArgs struct {
	Cwd   string `json:"cwd,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

// LoginArgs drives `claude auth login` on the target: "start" returns {id, url} for the viewer to open
// in its own browser, "code" delivers the pasted authorization code, "cancel" abandons the attempt.
type LoginArgs struct {
	Action  string `json:"action"`
	ID      string `json:"id,omitempty"`
	Code    string `json:"code,omitempty"`
	Console bool   `json:"console,omitempty"` // Anthropic Console (API billing) instead of a Claude subscription
}

// AccountsArgs drives the Claude account picker (experimental): "list" returns {accounts}; "switch"
// and "remove" take Key and return {accounts}; "add" signs in one more account of Type (only
// "subscription" for now) on top of the current one, which is saved first: Step "start" returns
// {id, url}, "code" delivers the pasted code and returns {message, accounts}, "cancel" abandons it.
type AccountsArgs struct {
	Action string `json:"action"`
	Key    string `json:"key,omitempty"`
	Type   string `json:"type,omitempty"`
	Step   string `json:"step,omitempty"`
	ID     string `json:"id,omitempty"`
	Code   string `json:"code,omitempty"`
}

// ClaudeUpdateArgs runs `claude update` on the target. "start" begins one (or joins the one running)
// and "wait" keeps waiting for it; either replies {done:false} after a while so the relay does not
// time out, and {done:true, message, output} once it has finished.
type ClaudeUpdateArgs struct {
	Action string `json:"action"`
}

// RenameArgs gives a session a custom title (what /rename does in Claude Code).
type RenameArgs struct {
	SessionID string `json:"sessionId"`
	Title     string `json:"title"`
	Path      string `json:"path,omitempty"` // transcript path, for sessions this daemon does not manage
	Cwd       string `json:"cwd,omitempty"`  // used to locate the transcript when Path is empty
}

// RemoveArgs deletes Claude Code's artifacts for one session or one workspace, so neither shows up
// in the fleet again. With SessionID (and Path, or Cwd to derive it) it is the one session: its
// transcript, the subagent transcripts beside it and its registry entry. With Cwd alone it is the
// whole project: every transcript Claude Code kept for that working directory. The workspace's own
// files are never touched, and a session still running is refused.
type RemoveArgs struct {
	SessionID string `json:"sessionId,omitempty"`
	Path      string `json:"path,omitempty"` // transcript path, for sessions this daemon does not manage
	Cwd       string `json:"cwd,omitempty"`  // used to locate the transcript when Path is empty
}

// StopTaskArgs stops one running background task of a managed session ("stoptask", Claude Code's
// stop_task control request): TaskID is the id of a backgrounded shell command as the Bash
// tool_result reported it, or a subagent's agent id (the <id> of subagents/agent-<id>.jsonl).
type StopTaskArgs struct {
	SessionID string `json:"sessionId"`
	TaskID    string `json:"taskId"`
}

// WebAppArgs turns the target's web app on (Listen, e.g. ":7735") or off (""), as the fleet's
// setting chosen at At (Unix ms) says; a daemon holding a later choice keeps its own ("webapp").
type WebAppArgs struct {
	Listen string `json:"listen"`
	At     int64  `json:"at"`
	// Public is the address the app is reached at from outside (config.WebAppPublic); "" clears it.
	// nil, from a VS Code that predates it, keeps the machine's own.
	Public *string `json:"public,omitempty"`
}

// WebRevokeArgs signs one paired web app device out, or all of them ("webrevoke").
type WebRevokeArgs struct {
	ID  string `json:"id,omitempty"`
	All bool   `json:"all,omitempty"`
}

// RespondArgs answers a managed session's pending control request.
type RespondArgs struct {
	SessionID string          `json:"sessionId"`
	RequestID string          `json:"requestId"`
	Response  json.RawMessage `json:"response"` // {"behavior":"allow","updatedInput":{...}} | {"behavior":"deny","message":"..."}
}
