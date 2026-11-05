package agent

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/engine"
	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/sys"
	"github.com/fleetbase/gantry/protocol"
)

func TestActionListMatchesTheContract(t *testing.T) {
	var doc struct {
		Actions map[string]any `json:"actions"`
	}
	if err := json.Unmarshal(protocol.ActionsJSON, &doc); err != nil {
		t.Fatal(err)
	}
	var fromFile []string
	for a := range doc.Actions {
		fromFile = append(fromFile, a)
	}
	got := append([]string{}, Actions...)
	sort.Strings(fromFile)
	sort.Strings(got)
	if len(fromFile) != len(got) {
		t.Fatalf("%v vs %v", fromFile, got)
	}
	for i := range got {
		if got[i] != fromFile[i] {
			t.Fatalf("%v vs %v", fromFile, got)
		}
	}
}

// noCommands fails the test if anything is run, proving a refused action did nothing.
type noCommands struct{ t *testing.T }

func (n noCommands) Run(_ context.Context, c sys.Cmd) (sys.Result, error) {
	n.t.Errorf("ran %s", c.String())
	return sys.Result{}, nil
}

func handler(t *testing.T) *Handler {
	t.Helper()
	home := t.TempDir()
	c := config.Defaults("fleet.example.com")
	if err := config.Save(home, c); err != nil {
		t.Fatal(err)
	}
	e := engine.New(home, events.New(""))
	e.Run = noCommands{t}
	return &Handler{Engine: e, Home: home}
}

func TestUnknownActionsAreRefusedWithNothingRun(t *testing.T) {
	h := handler(t)
	for _, a := range []string{"shell.exec", "exec", "docker.run", "file.write", "", "upgrade.start ", "UPGRADE.START"} {
		_, err := h.Handle(context.Background(), Command{ID: "c-" + a, Action: a, Params: json.RawMessage(`{"cmd":"rm -rf /"}`)})
		if !errors.Is(err, ErrUnknownAction) {
			t.Fatalf("%q: %v", a, err)
		}
	}
}

func TestUnsignedUpgradeIsRefused(t *testing.T) {
	h := handler(t)
	_, err := h.Handle(context.Background(), Command{ID: "1", Action: "upgrade.start", Params: json.RawMessage(`{"manifest":"schema: 1","signature":"AAAA"}`)})
	if failure.CodeOf(err) != failure.SignatureInvalid {
		t.Fatal(err)
	}
}

func TestRollbackAndRestoreNeedTheTypedConfirmation(t *testing.T) {
	h := handler(t)
	for _, c := range []Command{
		{ID: "1", Action: "upgrade.rollback", Params: json.RawMessage(`{"confirmation":"yes"}`)},
		{ID: "2", Action: "restore.start", Params: json.RawMessage(`{"backup_id":"20260101-000000","confirmation":""}`)},
		{ID: "3", Action: "support.send", Params: json.RawMessage(`{"confirmation":"ok"}`)},
	} {
		if _, err := h.Handle(context.Background(), c); failure.CodeOf(err) != failure.ConfirmationNeeded {
			t.Fatalf("%s: %v", c.Action, err)
		}
	}
}

func TestApplyConfigCantChangeTheAutomationSwitch(t *testing.T) {
	h := handler(t)
	c := config.Defaults("fleet.example.com")
	c.Agent.Automation = false
	raw, _ := json.Marshal(map[string]any{"config": yamlShapedConfig(c)})
	if _, err := h.Handle(context.Background(), Command{ID: "1", Action: "config.apply", Params: raw}); err != nil {
		t.Fatal(err)
	}
	got, err := config.Load(h.Home)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Agent.Automation {
		t.Fatal("the hosted app changed the server's own switch")
	}
}

func yamlShapedConfig(c config.Config) config.Config { return c }

func TestARepeatedCommandIDDoesNothing(t *testing.T) {
	h := handler(t)
	cmd := Command{ID: "same", Action: "agent.disconnect"}
	stops := 0
	h.Stop = func() { stops++ }
	if _, err := h.Handle(context.Background(), cmd); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Handle(context.Background(), cmd); !errors.Is(err, ErrDuplicate) {
		t.Fatal(err)
	}
	if stops != 1 {
		t.Fatalf("ran %d times", stops)
	}
}

func TestSpoolKeepsEventsUntilAcknowledged(t *testing.T) {
	home := t.TempDir()
	s, err := OpenSpool(home)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		s.Emit(events.Event{Kind: events.Log, Message: strconv.Itoa(i)})
	}
	// A restart.
	s, err = OpenSpool(home)
	if err != nil {
		t.Fatal(err)
	}
	all, _ := s.Pending(10)
	if len(all) != 3 || all[0].Seq != 1 || all[2].Seq != 3 {
		t.Fatalf("%+v", all)
	}
	if err := s.Ack(2); err != nil {
		t.Fatal(err)
	}
	all, _ = s.Pending(10)
	if len(all) != 1 || all[0].Seq != 3 {
		t.Fatalf("%+v", all)
	}
	s.Emit(events.Event{Kind: events.Log})
	all, _ = s.Pending(10)
	if all[len(all)-1].Seq != 4 {
		t.Fatalf("numbers must keep rising: %+v", all)
	}
	// Numbers don't reset once everything is acknowledged, or the gateway would see old numbers.
	if err := s.Ack(4); err != nil {
		t.Fatal(err)
	}
	s, _ = OpenSpool(home)
	s.Emit(events.Event{Kind: events.Log})
	all, _ = s.Pending(10)
	if all[0].Seq != 5 {
		t.Fatalf("%+v", all)
	}
}

// gateway verifies signatures the way the hosted one must.
type gateway struct {
	t      *testing.T
	pub    ed25519.PublicKey
	events []events.Event
	failN  int
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.URL.Path == "/v1/enroll" {
		var req EnrollRequest
		json.Unmarshal(body, &req)
		if req.Token != "one-time" {
			w.WriteHeader(403)
			return
		}
		raw, _ := base64.StdEncoding.DecodeString(req.PublicKey)
		g.pub = ed25519.PublicKey(raw)
		json.NewEncoder(w).Encode(map[string]string{"agent_id": "agent-1"})
		return
	}
	ts, _ := strconv.ParseInt(r.Header.Get("X-Gantry-Timestamp"), 10, 64)
	sig, _ := base64.StdEncoding.DecodeString(r.Header.Get("X-Gantry-Signature"))
	if !ed25519.Verify(g.pub, StringToSign(r.Method, r.URL.RequestURI(), ts, body), sig) {
		w.WriteHeader(401)
		return
	}
	switch r.URL.Path {
	case "/v1/events":
		if g.failN > 0 {
			g.failN--
			w.WriteHeader(503)
			return
		}
		var req struct {
			Events []events.Event `json:"events"`
		}
		json.Unmarshal(body, &req)
		g.events = append(g.events, req.Events...)
		json.NewEncoder(w).Encode(map[string]int64{"acked": req.Events[len(req.Events)-1].Seq})
	case "/v1/commands":
		json.NewEncoder(w).Encode(map[string]any{"commands": []Command{{ID: "c1", Action: "backup.list"}}})
	case "/v1/rotate":
		var req struct {
			PublicKey string `json:"public_key"`
		}
		json.Unmarshal(body, &req)
		raw, _ := base64.StdEncoding.DecodeString(req.PublicKey)
		g.pub = ed25519.PublicKey(raw)
	default:
		w.WriteHeader(404)
	}
}

func TestEnrollPollFlushRotate(t *testing.T) {
	g := &gateway{t: t}
	srv := httptest.NewServer(g)
	defer srv.Close()
	home := t.TempDir()
	ctx := context.Background()

	if _, err := Enroll(ctx, home, srv.URL, "wrong", "seal", "203.0.113.24", "1.0.0", srv.Client()); err == nil {
		t.Fatal("a bad token enrolled")
	}
	if _, err := os.Stat(keyPath(home)); err == nil {
		t.Fatal("kept a key for a refused enrollment")
	}
	id, err := Enroll(ctx, home, srv.URL, "one-time", "seal", "203.0.113.24", "1.0.0", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(keyPath(home)); st.Mode().Perm() != 0o600 {
		t.Fatal("agent key isn't private")
	}
	_, key, err := LoadIdentity(home)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{Gateway: srv.URL, ID: id.ID, Key: key, HTTP: srv.Client()}
	cmds, err := c.Poll(ctx, 1)
	if err != nil || len(cmds) != 1 || cmds[0].ID != "c1" {
		t.Fatal(cmds, err)
	}

	s, _ := OpenSpool(home)
	s.Emit(events.Event{Kind: events.Log, Message: "a", Time: time.Now()})
	g.failN = 1
	if err := s.Flush(ctx, c); err == nil {
		t.Fatal("expected the first flush to fail")
	}
	if p, _ := s.Pending(10); len(p) != 1 {
		t.Fatal("event lost when the gateway was down")
	}
	if err := s.Flush(ctx, c); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.Pending(10); len(p) != 0 || len(g.events) != 1 {
		t.Fatal(p, g.events)
	}

	if err := Rotate(ctx, home, c); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Poll(ctx, 1); err != nil {
		t.Fatal("the new key should work:", err)
	}
	if err := Disconnect(home); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "secrets", "agent.key")); err == nil {
		t.Fatal("key kept after disconnect")
	}
}

func TestEnrollRefusesPlainHTTP(t *testing.T) {
	if _, err := Enroll(context.Background(), t.TempDir(), "http://gateway.example.com", "t", "s", "", "1", http.DefaultClient); err == nil {
		t.Fatal("sent a token over plain HTTP")
	}
}

func TestAutomationOffRefusesEveryChangeFromTheHostedApp(t *testing.T) {
	h := handler(t)
	if err := h.Engine.SetAutomation(false); err != nil {
		t.Fatal(err)
	}
	for action := range changesThisServer {
		_, err := h.Handle(context.Background(), Command{ID: action, Action: action, Params: json.RawMessage(`{"confirmation":"fleet.example.com","config":{}}`)})
		if failure.CodeOf(err) != failure.AutomationOff {
			t.Fatalf("%s: %v", action, err)
		}
	}
}

// What the hosted app sends for a web install: packages/contracts' defaultConfig, as JSON.
const hostedConfig = `{"schema":1,"domain":{"console":"fleet.example.com","api":"api.fleet.example.com","tls":"auto"},"database":{"mode":"bundled"},"storage":{"mode":"local"},"email":{"mode":"none"},"maps":{"mode":"public"},"backups":{"every":"24h","at":"02:00","keep_days":14,"mode":"local"},"telemetry":{"enabled":false}}`

func TestAWebInstallsConfigIsValidAndAllowsUpgrades(t *testing.T) {
	var c config.Config
	if err := json.Unmarshal([]byte(hostedConfig), &c); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	c.Agent = config.Agent{Automation: true}
	if err := config.Save(home, c); err != nil {
		t.Fatalf("the engine refuses what the hosted app sends: %v", err)
	}
	got, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Agent.Automation || got.Domain.HTTPSPort != 443 {
		t.Fatalf("%+v", got)
	}
}

func TestEnrollRefusesAHostThatOnlyLooksLocal(t *testing.T) {
	if _, err := Enroll(context.Background(), t.TempDir(), "http://localhost.evil.example", "t", "s", "", "1", http.DefaultClient); err == nil {
		t.Fatal("sent a token over plain HTTP to another host")
	}
}
