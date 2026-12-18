package mesh

import (
	"encoding/json"
	"testing"

	"github.com/peter-dolkens/vineyard/daemon/internal/model"
	"github.com/peter-dolkens/vineyard/daemon/internal/protocol"
)

type fakeWebApp struct {
	listen, public string
	mesh           string // the mesh URL Status reports while "running"
	sets           int
}

func (f *fakeWebApp) Set(listen string, _ []string, public string) error {
	f.listen, f.public = listen, public
	f.sets++
	return nil
}
func (f *fakeWebApp) Status() model.WebAppStatus {
	return model.WebAppStatus{Listen: f.listen, Public: f.public, Mesh: f.mesh}
}
func (f *fakeWebApp) Pair() (json.RawMessage, error)    { return json.RawMessage(`{"code":"X"}`), nil }
func (f *fakeWebApp) Devices() (json.RawMessage, error) { return json.RawMessage(`{}`), nil }
func (f *fakeWebApp) Revoke(string, bool) error         { return nil }

func webappReq(listen string, at int64) protocol.Request {
	b, _ := json.Marshal(protocol.WebAppArgs{Listen: listen, At: at})
	return protocol.Request{Op: "webapp", Args: b}
}

// Two VS Code windows with different settings must not flip a machine's web app back and forth:
// the choice made later wins, and an older one is answered with the current state.
func TestWebAppLaterChoiceWins(t *testing.T) {
	n := newTestNode(t, "atelier")
	w := &fakeWebApp{}
	n.opts.WebApp = w
	if _, err := n.handleLocal(webappReq(":7735", 200)); err != nil {
		t.Fatal(err)
	}
	if w.listen != ":7735" || n.cfg.WebApp != ":7735" || n.cfg.WebAppAt != 200 {
		t.Fatalf("not applied: %+v %q %d", w, n.cfg.WebApp, n.cfg.WebAppAt)
	}
	raw, err := n.handleLocal(webappReq("", 100)) // an older choice
	if err != nil {
		t.Fatal(err)
	}
	var st model.WebAppStatus
	_ = json.Unmarshal(raw, &st)
	if w.listen != ":7735" || w.sets != 1 || st.Listen != ":7735" || st.At != 200 {
		t.Fatalf("older choice applied: %+v, answered %+v", w, st)
	}
	if _, err := n.handleLocal(webappReq("", 300)); err != nil {
		t.Fatal(err)
	}
	if w.listen != "" || n.cfg.WebAppAt != 300 {
		t.Fatalf("newer off not applied: %+v", w)
	}
	n.opts.WebApp = nil
	if _, err := n.handleLocal(webappReq(":7735", 400)); err == nil {
		t.Fatal("a daemon without a web app accepted webapp")
	}
}

// The public address travels with the web app choice: set, kept when an older VS Code says nothing
// about it, cleared by an explicit "", and refused when it is not an address.
func TestWebAppPublicAddress(t *testing.T) {
	n := newTestNode(t, "falcon")
	w := &fakeWebApp{}
	n.opts.WebApp = w
	send := func(listen string, public *string, at int64) error {
		b, _ := json.Marshal(protocol.WebAppArgs{Listen: listen, At: at, Public: public})
		_, err := n.handleLocal(protocol.Request{Op: "webapp", Args: b})
		return err
	}
	pub := "vineyard.example.com"
	if err := send(":7735", &pub, 100); err != nil {
		t.Fatal(err)
	}
	if w.public != pub || n.cfg.WebAppPublic != pub {
		t.Fatalf("public not applied: %+v %q", w, n.cfg.WebAppPublic)
	}
	if err := send(":7736", nil, 200); err != nil { // a VS Code that predates the public address
		t.Fatal(err)
	}
	if w.public != pub || w.listen != ":7736" {
		t.Fatalf("public lost to an older client: %+v", w)
	}
	bad := "ftp://nope"
	if err := send(":7735", &bad, 300); err == nil || n.cfg.WebAppAt != 200 {
		t.Fatalf("bad address accepted (err %v, at %d)", err, n.cfg.WebAppAt)
	}
	empty := ""
	if err := send(":7735", &empty, 400); err != nil || w.public != "" || n.cfg.WebAppPublic != "" {
		t.Fatalf("public not cleared: %v %+v", err, w)
	}
}
