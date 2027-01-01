package mesh

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/peter-dolkens/vineyard/daemon/internal/config"
	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

// Agents may talk for as long as the work takes, so a long exchange nobody is watching is shown to the
// user instead of cut short. Each daemon counts the agent messages its sessions receive, per pair of
// sessions and since a person last prompted either of them here. From exchangeNotice on, the pair is in
// the snapshot, where viewers offer to stop or mute it. The count is reported in doublings only (30,
// 60, 120, ...), so a long exchange adds next to nothing to the mesh.

const (
	exchangeNotice = 30
	// exchangeQuiet is how long a pair may be silent before its next message starts a new exchange.
	exchangeQuiet = 24 * time.Hour
	// exchangeMute is how long a muted pair stays muted. A stopped one stays stopped until allowed.
	exchangeMute = 30 * 24 * time.Hour
)

type exchange struct {
	count       int
	since, last time.Time
}

// pairKey is two sessions in a fixed order, so both directions of an exchange are one. A session
// starting others is paired with "".
func pairKey(a, b string) [2]string {
	if a > b {
		a, b = b, a
	}
	return [2]string{a, b}
}

// noteExchange counts an agent's message delivered to a session here.
func (n *Node) noteExchange(from, to string, now time.Time) {
	if from == "" || to == "" {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.exchanges == nil {
		n.exchanges = map[[2]string]*exchange{}
	}
	for k, x := range n.exchanges {
		if now.Sub(x.last) > exchangeQuiet {
			delete(n.exchanges, k)
		}
	}
	k := pairKey(from, to)
	x := n.exchanges[k]
	if x == nil {
		x = &exchange{since: now}
		n.exchanges[k] = x
	}
	x.count++
	x.last = now
}

// personPrompted starts a session's hops and exchanges afresh: a person has just had a say in it.
func (n *Node) personPrompted(sessionID string) {
	n.noteAgentHops(sessionID, 0)
	n.mu.Lock()
	defer n.mu.Unlock()
	for k := range n.exchanges {
		if k[0] == sessionID || k[1] == sessionID {
			delete(n.exchanges, k)
		}
	}
}

// exchangeLevel is the last doubling of exchangeNotice a count has reached, 0 below it.
func exchangeLevel(count int) int {
	if count < exchangeNotice {
		return 0
	}
	level := exchangeNotice
	for level*2 <= count {
		level *= 2
	}
	return level
}

// checkPair refuses a message between two sessions the user has stopped.
func (n *Node) checkPair(from, to string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	k := pairKey(from, to)
	if from != "" && slices.ContainsFunc(n.cfg.AgentPairs, func(p config.AgentPair) bool {
		return p.A == k[0] && p.B == k[1] && p.State == model.ExchangeStopped
	}) {
		return errors.New("refused: the user has stopped messages between these two sessions; do not retry or pass them on another way, tell your user if you still need this")
	}
	return nil
}

// handleAgentPair is the user's answer to an exchange ("agentpair").
func (n *Node) handleAgentPair(a protocol.AgentPairArgs) (json.RawMessage, error) {
	if a.A == a.B {
		return nil, errors.New("two different sessions are required")
	}
	state, ok := map[string]string{"stop": model.ExchangeStopped, "mute": model.ExchangeMuted, "allow": ""}[a.Action]
	if !ok {
		return nil, fmt.Errorf("unknown action %q", a.Action)
	}
	k := pairKey(a.A, a.B)
	now := time.Now()
	n.mu.Lock()
	n.cfg.AgentPairs = slices.DeleteFunc(slices.Clone(n.cfg.AgentPairs), func(p config.AgentPair) bool {
		return (p.A == k[0] && p.B == k[1]) || muteOver(p, now)
	})
	if state != "" {
		n.cfg.AgentPairs = append(n.cfg.AgentPairs, config.AgentPair{A: k[0], B: k[1], State: state, At: now.UnixMilli()})
	} else {
		delete(n.exchanges, k)
		for r := range n.agentRates {
			if pairKey(r[1], r[2]) == k {
				delete(n.agentRates, r)
			}
		}
	}
	n.mu.Unlock()
	if err := n.saveConfig(); err != nil {
		return nil, err
	}
	n.logf("agent messages between %q and %q: %s", k[0], k[1], a.Action)
	n.kickCollector()
	return json.RawMessage(`{"ok":true}`), nil
}

func muteOver(p config.AgentPair, now time.Time) bool {
	return p.State == model.ExchangeMuted && now.Sub(time.UnixMilli(p.At)) > exchangeMute
}

// exchangesReport is the snapshot's exchanges: long ones with a session still running here, pairs
// paused for a runaway rate, and those the user stopped or muted.
func (n *Node) exchangesReport(agents []model.Agent, now time.Time) []model.AgentExchange {
	alive := map[string]bool{}
	for _, a := range agents {
		if a.Alive {
			alive[a.SessionID] = true
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	out := map[[2]string]*model.AgentExchange{}
	get := func(k [2]string) *model.AgentExchange {
		if out[k] == nil {
			out[k] = &model.AgentExchange{A: k[0], B: k[1]}
		}
		return out[k]
	}
	for k, x := range n.exchanges {
		if level := exchangeLevel(x.count); level > 0 && (alive[k[0]] || alive[k[1]]) {
			e := get(k)
			e.Messages, e.Since = level, x.since.UnixMilli()
		}
	}
	for k, r := range n.agentRates {
		if k[1] != "" && now.Before(r.pausedUntil) {
			e := get(pairKey(k[1], k[2]))
			e.State, e.Until = model.ExchangePaused, max(e.Until, r.pausedUntil.UnixMilli())
		}
	}
	for _, p := range n.cfg.AgentPairs {
		if !muteOver(p, now) {
			e := get([2]string{p.A, p.B})
			if p.State == model.ExchangeMuted && e.State == model.ExchangePaused {
				continue // muting hides a long exchange, not a fault
			}
			e.State, e.Until = p.State, 0
		}
	}
	list := make([]model.AgentExchange, 0, len(out))
	for _, e := range out {
		list = append(list, *e)
	}
	slices.SortFunc(list, func(x, y model.AgentExchange) int { return strings.Compare(x.A+" "+x.B, y.A+" "+y.B) })
	return list
}
