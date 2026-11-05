// Package agent keeps a server connected to the hosted app. It only makes outbound HTTPS calls, its
// identity is a key made on the server, and it can only do what's in the closed action list.
package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/sys"
)

// Identity is the agent's enrollment.
type Identity struct {
	ID      string `json:"id"`
	Gateway string `json:"gateway"`
}

func keyPath(home string) string   { return filepath.Join(home, "secrets", "agent.key") }
func identPath(home string) string { return filepath.Join(home, "state", "agent.json") }

// LoadIdentity reads an enrollment.
func LoadIdentity(home string) (Identity, ed25519.PrivateKey, error) {
	b, err := os.ReadFile(identPath(home))
	if err != nil {
		return Identity{}, nil, fmt.Errorf("this server isn't connected: %w", err)
	}
	var id Identity
	if err := json.Unmarshal(b, &id); err != nil {
		return Identity{}, nil, err
	}
	raw, err := os.ReadFile(keyPath(home))
	if err != nil {
		return Identity{}, nil, err
	}
	if len(raw) != ed25519.PrivateKeySize {
		return Identity{}, nil, errors.New("agent key is the wrong size")
	}
	return id, ed25519.PrivateKey(raw), nil
}

// Client signs requests to the gateway.
type Client struct {
	Gateway string
	ID      string
	Key     ed25519.PrivateKey
	HTTP    *http.Client
	Now     func() time.Time
}

// StringToSign is what a signature covers. It's in protocol/README.md, and the gateway rebuilds it.
func StringToSign(method, pathQuery string, ts int64, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte(method + "\n" + pathQuery + "\n" + strconv.FormatInt(ts, 10) + "\n" + hex.EncodeToString(sum[:]))
}

func (c *Client) do(ctx context.Context, method, pathQuery string, body any, out any) error {
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.Gateway, "/")+pathQuery, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Key != nil {
		now := time.Now
		if c.Now != nil {
			now = c.Now
		}
		ts := now().Unix()
		req.Header.Set("X-Gantry-Agent", c.ID)
		req.Header.Set("X-Gantry-Timestamp", strconv.FormatInt(ts, 10))
		req.Header.Set("X-Gantry-Signature", base64.StdEncoding.EncodeToString(ed25519.Sign(c.Key, StringToSign(method, pathQuery, ts, raw))))
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		return &StatusError{Code: res.StatusCode, Body: string(b)}
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

// StatusError is a refusal from the gateway.
type StatusError struct {
	Code int
	Body string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("gateway answered %d: %s", e.Code, e.Body)
}

// EnrollRequest is POST /v1/enroll.
type EnrollRequest struct {
	Token         string `json:"token"`
	PublicKey     string `json:"public_key"`
	SealPublicKey string `json:"seal_public_key"`
	PublicIP      string `json:"public_ip,omitempty"`
	Hostname      string `json:"hostname"`
	OS            string `json:"os"`
	Arch          string `json:"arch"`
	Engine        string `json:"engine"`
}

// Enroll trades a one-time token for an agent ID. The private key is made here and stays here.
func Enroll(ctx context.Context, home, gateway, token, sealKey, publicIP, engineVersion string, hc *http.Client) (Identity, error) {
	u, err := url.Parse(gateway)
	if err != nil || (u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost"))) {
		return Identity{}, errors.New("the gateway must use HTTPS")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Identity{}, err
	}
	host, _ := os.Hostname()
	c := &Client{Gateway: gateway, HTTP: hc}
	var out struct {
		AgentID string `json:"agent_id"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/enroll", EnrollRequest{
		Token: token, PublicKey: base64.StdEncoding.EncodeToString(pub), SealPublicKey: sealKey, PublicIP: publicIP,
		Hostname: host, OS: runtime.GOOS, Arch: runtime.GOARCH, Engine: engineVersion,
	}, &out); err != nil {
		return Identity{}, err
	}
	if out.AgentID == "" {
		return Identity{}, errors.New("the gateway didn't return an agent ID")
	}
	if err := sys.WriteFile(keyPath(home), priv, 0o600); err != nil {
		return Identity{}, err
	}
	id := Identity{ID: out.AgentID, Gateway: gateway}
	b, _ := json.MarshalIndent(id, "", "  ")
	return id, sys.WriteFile(identPath(home), b, 0o644)
}

// Rotate replaces the key, signed by the old one, and only saves the new one once accepted.
func Rotate(ctx context.Context, home string, c *Client) error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	if err := c.do(ctx, http.MethodPost, "/v1/rotate", map[string]string{"public_key": base64.StdEncoding.EncodeToString(pub)}, nil); err != nil {
		return err
	}
	c.Key = priv
	return sys.WriteFile(keyPath(home), priv, 0o600)
}

// Disconnect forgets the enrollment. Fleetbase keeps running: every command works with no hosted app.
func Disconnect(home string) error {
	for _, p := range []string{keyPath(home), identPath(home)} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Spool keeps events on disk until the gateway has them, so a dropped connection or a restart loses
// nothing. Events get their own numbering, which carries across runs and restarts.
type Spool struct {
	mu   sync.Mutex
	path string
	last int64
}

// OpenSpool opens the spool and finds the highest number used.
func OpenSpool(home string) (*Spool, error) {
	s := &Spool{path: filepath.Join(home, "state", "events.jsonl")}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return nil, err
	}
	if b, err := os.ReadFile(s.path + ".seq"); err == nil {
		s.last, _ = strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	}
	evs, err := s.Pending(1 << 30)
	if err != nil {
		return nil, err
	}
	for _, e := range evs {
		if e.Seq > s.last {
			s.last = e.Seq
		}
	}
	return s, nil
}

// Emit makes the spool an events sink.
func (s *Spool) Emit(e events.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last++
	e.Seq = s.last
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
	_ = sys.WriteFile(s.path+".seq", []byte(strconv.FormatInt(s.last, 10)), 0o600)
}

// Pending returns the oldest unacknowledged events.
func (s *Spool) Pending(max int) ([]events.Event, error) {
	f, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []events.Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() && len(out) < max {
		var e events.Event
		// A line cut short by a power loss is skipped rather than blocking everything after it.
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			out = append(out, e)
		}
	}
	return out, sc.Err()
}

// Ack drops everything up to and including seq.
func (s *Spool) Ack(seq int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.Pending(1 << 30)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	for _, e := range all {
		if e.Seq > seq {
			b, err := json.Marshal(e)
			if err != nil {
				return err
			}
			buf.Write(append(b, '\n'))
		}
	}
	return sys.WriteFile(s.path, buf.Bytes(), 0o600)
}

// Flush sends pending events until none are left or the gateway refuses.
func (s *Spool) Flush(ctx context.Context, c *Client) error {
	for {
		batch, err := s.Pending(200)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		var ack struct {
			Acked int64 `json:"acked"`
		}
		if err := c.do(ctx, http.MethodPost, "/v1/events", map[string]any{"events": batch}, &ack); err != nil {
			return err
		}
		if ack.Acked < batch[0].Seq {
			return fmt.Errorf("gateway acknowledged %d, but %d is the next event", ack.Acked, batch[0].Seq)
		}
		if err := s.Ack(ack.Acked); err != nil {
			return err
		}
	}
}

// Command is one instruction from the hosted app.
type Command struct {
	ID     string          `json:"id"`
	Action string          `json:"action"`
	Params json.RawMessage `json:"params"`
}

// Poll asks for the next commands, waiting up to wait seconds.
func (c *Client) Poll(ctx context.Context, wait int) ([]Command, error) {
	q := url.Values{"wait": {strconv.Itoa(wait)}}
	var out struct {
		Commands []Command `json:"commands"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/commands?"+q.Encode(), nil, &out)
	return out.Commands, err
}

// Report sends a heartbeat or a full report.
func (c *Client) Report(ctx context.Context, kind string, body any) error {
	return c.do(ctx, http.MethodPost, "/v1/report", map[string]any{"kind": kind, "report": body}, nil)
}

// SendSupport uploads a bundle the customer agreed to send.
func (c *Client) SendSupport(ctx context.Context, items any) error {
	return c.do(ctx, http.MethodPost, "/v1/support", map[string]any{"items": items}, nil)
}
