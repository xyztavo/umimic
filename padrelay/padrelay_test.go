package padrelay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A tiny harness: an httptest server with the relay mounted the way main.go
// mounts it, plus helpers to open a host or a pad socket.
type harness struct {
	t     *testing.T
	relay *Relay
	srv   *httptest.Server
}

func newHarness(t *testing.T, cfg Config) *harness {
	t.Helper()
	cfg.Logger = nil
	relay := NewRelay(cfg)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/pad/ws/room/") {
			relay.Handler()(w, r)
			return
		}
		if r.URL.Path == "/pad/healthz" {
			relay.Healthz(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(func() {
		srv.Close()
		relay.Close()
	})
	return &harness{t: t, relay: relay, srv: srv}
}

func (h *harness) url(code, query string) string {
	return "ws" + strings.TrimPrefix(h.srv.URL, "http") + "/pad/ws/room/" + code + "?" + query
}

func (h *harness) dial(code, query string) (*websocket.Conn, *http.Response, error) {
	h.t.Helper()
	return websocket.DefaultDialer.Dial(h.url(code, query), nil)
}

func (h *harness) dialOK(code, query string) *websocket.Conn {
	h.t.Helper()
	conn, resp, err := h.dial(code, query)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		h.t.Fatalf("dial %s?%s failed: %v (status %d)", code, query, err, status)
	}
	h.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func (h *harness) expectStatus(code, query string, want int) {
	h.t.Helper()
	conn, resp, err := h.dial(code, query)
	if err == nil {
		_ = conn.Close()
		h.t.Fatalf("dial %s?%s unexpectedly succeeded", code, query)
	}
	if resp == nil {
		h.t.Fatalf("dial %s?%s failed without a response: %v", code, query, err)
	}
	if resp.StatusCode != want {
		h.t.Fatalf("dial %s?%s: status %d, want %d", code, query, resp.StatusCode, want)
	}
}

func readFrame(t *testing.T, conn *websocket.Conn, within time.Duration) map[string]any {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(within))
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("frame is not JSON (%q): %v", string(data), err)
	}
	return m
}

// readRaw returns the next frame's bytes, for tests that care about the exact
// text a peer receives.
func readRaw(t *testing.T, conn *websocket.Conn, within time.Duration) string {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(within))
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(data)
}

// readUntil reads frames until `want` shows up (a flood can leave a backlog) or
// the deadline passes.
func readUntil(conn *websocket.Conn, want string, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		_, data, err := conn.ReadMessage()
		if err != nil {
			return false
		}
		if string(data) == want {
			return true
		}
	}
	return false
}

// waitClosed asserts the socket closes (or stops delivering) within `within`.
func waitClosed(t *testing.T, conn *websocket.Conn, within time.Duration) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(within))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

func TestHostAndPadPairAndForward(t *testing.T) {
	h := newHarness(t, Config{})
	host := h.dialOK("AB3K9P", "role=host&token=deadbeef")
	if got := readFrame(t, host, time.Second); got["t"] != "room" || got["role"] != "host" {
		t.Fatalf("host's first frame = %v", got)
	}

	pad := h.dialOK("AB3K9P", "role=pad&pad=phone-1")
	if got := readFrame(t, pad, time.Second); got["t"] != "room" || got["role"] != "pad" || got["room"] != "AB3K9P" {
		t.Fatalf("pad's first frame = %v", got)
	}
	if got := readFrame(t, host, time.Second); got["t"] != "pad" || got["ev"] != "joined" || got["id"] != "phone-1" {
		t.Fatalf("host was not told the pad joined: %v", got)
	}

	// pad -> host, verbatim
	state := `{"t":"s","q":7,"p":[4096,0,255,32767,-32768,0,120]}`
	if err := pad.WriteMessage(websocket.TextMessage, []byte(state)); err != nil {
		t.Fatalf("pad write: %v", err)
	}
	if got := readRaw(t, host, time.Second); got != state {
		t.Fatalf("host got %q, want %q", got, state)
	}

	// host -> pad, verbatim
	rumble := `{"t":"r","l":200,"r":0}`
	if err := host.WriteMessage(websocket.TextMessage, []byte(rumble)); err != nil {
		t.Fatalf("host write: %v", err)
	}
	if got := readRaw(t, pad, time.Second); got != rumble {
		t.Fatalf("pad got %q, want %q", got, rumble)
	}

	// the host hangs up on the phone: the pad is told and closed, the room lives on
	bye := `{"t":"bye","why":"replaced"}`
	if err := host.WriteMessage(websocket.TextMessage, []byte(bye)); err != nil {
		t.Fatalf("host write: %v", err)
	}
	if got := readRaw(t, pad, time.Second); got != bye {
		t.Fatalf("pad got %q, want %q", got, bye)
	}
	waitClosed(t, pad, time.Second)
	if stats := h.relay.Stats(); stats.Rooms != 1 || stats.Pads != 0 || stats.Hosts != 1 {
		t.Fatalf("stats after bye = %+v", stats)
	}
}

func TestHostLeavingClosesThePad(t *testing.T) {
	h := newHarness(t, Config{})
	host := h.dialOK("ZZZZZZ", "role=host&token=t1")
	readFrame(t, host, time.Second)
	pad := h.dialOK("ZZZZZZ", "role=pad")
	readFrame(t, pad, time.Second)
	readFrame(t, host, time.Second) // joined

	_ = host.Close()

	closed := readFrame(t, pad, 2*time.Second)
	if closed["t"] != "closed" || closed["reason"] != "host-left" {
		t.Fatalf("pad's close frame = %v", closed)
	}
	waitClosed(t, pad, 2*time.Second)
	if stats := h.relay.Stats(); stats.Rooms != 0 {
		t.Fatalf("the room outlived its host: %+v", stats)
	}
}

func TestRefusals(t *testing.T) {
	h := newHarness(t, Config{})
	h.expectStatus("AB3K9P", "role=pad", http.StatusNotFound)   // no such room
	h.expectStatus("AB3K9P", "role=host", http.StatusForbidden) // no token
	h.expectStatus("SHORT", "role=host&token=t", http.StatusBadRequest)
	h.expectStatus("AB3K9P", "role=referee&token=t", http.StatusBadRequest)

	host := h.dialOK("AB3K9P", "role=host&token=secret")
	readFrame(t, host, time.Second)
	h.expectStatus("AB3K9P", "role=host&token=other", http.StatusForbidden)
	h.expectStatus("AB3K9P", "role=host&token=secret", http.StatusConflict)

	pad := h.dialOK("AB3K9P", "role=pad&pad=a")
	readFrame(t, pad, time.Second)
	readFrame(t, host, time.Second)
	h.expectStatus("AB3K9P", "role=pad&pad=b", http.StatusConflict)
}

func TestJunkIsNotForwardedAndEventuallyClosed(t *testing.T) {
	h := newHarness(t, Config{})
	host := h.dialOK("QQQQQQ", "role=host&token=t")
	readFrame(t, host, time.Second)
	pad := h.dialOK("QQQQQQ", "role=pad")
	readFrame(t, pad, time.Second)
	readFrame(t, host, time.Second)

	junk := []string{
		`not json`,
		`{"t":"s","q":0,"p":[1,2,3]}`,
		`{"t":"r","l":1,"r":1}`,
		`{"t":"s","q":900,"p":[0,0,0,0,0,0,0]}`,
		`{"t":"s","q":0,"p":[0,0,0,0,0,0,99999]}`,
	}
	for _, frame := range junk {
		if err := pad.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
			t.Fatalf("pad write: %v", err)
		}
	}
	// A good frame right after the junk still arrives: the pad is not dead yet.
	good := `{"t":"s","q":1,"p":[1,0,0,0,0,0,0]}`
	if err := pad.WriteMessage(websocket.TextMessage, []byte(good)); err != nil {
		t.Fatalf("pad write: %v", err)
	}
	if got := readRaw(t, host, time.Second); got != good {
		t.Fatalf("host got %q, want the frame after the junk (%q)", got, good)
	}

	// Past MaxInvalidMessages the relay gives up on the sender.
	for i := 0; i < MaxInvalidMessages; i++ {
		if err := pad.WriteMessage(websocket.TextMessage, []byte(`{"t":"nope"}`)); err != nil {
			break
		}
	}
	waitClosed(t, pad, 2*time.Second)
	if got := readFrame(t, host, time.Second); got["t"] != "pad" || got["ev"] != "left" {
		t.Fatalf("host was not told the pad left: %v", got)
	}
}

func TestRateLimitKeepsTheRoomAlive(t *testing.T) {
	h := newHarness(t, Config{RatePerSecond: 20, RateBurst: 10})
	host := h.dialOK("RRRRRR", "role=host&token=t")
	readFrame(t, host, time.Second)
	pad := h.dialOK("RRRRRR", "role=pad")
	readFrame(t, pad, time.Second)
	readFrame(t, host, time.Second)

	for i := 0; i < 400; i++ {
		frame := `{"t":"s","q":` + itoa(i&0xff) + `,"p":[0,0,0,0,0,0,0]}`
		if err := pad.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
			t.Fatalf("pad write %d: %v", i, err)
		}
	}
	// The relay is still there for both peers, and a frame sent after the flood
	// still arrives (the host may have a backlog of earlier snapshots first).
	if stats := h.relay.Stats(); stats.Rooms != 1 || stats.Pads != 1 {
		t.Fatalf("stats after a flood = %+v", stats)
	}
	// The bucket refills at RatePerSecond, so give it a moment: a phone sending
	// 60 Hz is nowhere near the default limit, and the flood is what the limit is
	// there for.
	time.Sleep(250 * time.Millisecond)
	frame := `{"t":"s","q":9,"p":[16,0,0,0,0,0,0]}`
	if err := pad.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
		t.Fatalf("pad write after the flood: %v", err)
	}
	if !readUntil(host, frame, 3*time.Second) {
		t.Fatal("the frame sent after the flood never reached the host")
	}
}

func TestHealthzAndStats(t *testing.T) {
	h := newHarness(t, Config{})
	host := h.dialOK("HHHHHH", "role=host&token=t")
	readFrame(t, host, time.Second)
	pad := h.dialOK("HHHHHH", "role=pad")
	readFrame(t, pad, time.Second)

	res, err := http.Get(h.srv.URL + "/pad/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	defer res.Body.Close()
	var body struct {
		Status string `json:"status"`
		Relay  Stats  `json:"relay"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatalf("healthz body: %v", err)
	}
	if body.Status != "ok" || body.Relay.Rooms != 1 || body.Relay.Pads != 1 || body.Relay.Hosts != 1 {
		t.Fatalf("healthz = %+v", body)
	}
}

func TestOriginRule(t *testing.T) {
	h := newHarness(t, Config{AllowedOrigins: []string{"https://tboi.example"}})
	// gorilla sends no Origin header by default, which the relay allows (a native
	// client, or a driver); the browser case is checked through the header.
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/pad/ws/room/AB3K9P?role=pad", nil)
	req.Header.Set("Origin", "https://evil.example")
	if h.relay.originAllowed(req) {
		t.Fatal("an origin outside the list was allowed")
	}
	req.Header.Set("Origin", "https://tboi.example")
	if !h.relay.originAllowed(req) {
		t.Fatal("a listed origin was refused")
	}
	open := newHarness(t, Config{})
	req.Header.Set("Origin", "https://evil.example")
	if !open.relay.originAllowed(req) {
		t.Fatal("with no list configured every origin should be allowed")
	}
}

func TestProtocolHelpers(t *testing.T) {
	if got := NormalizeCode("ab3-k9p"); got != "AB3K9P" {
		t.Fatalf("NormalizeCode = %q", got)
	}
	if got := NormalizeCode("AB3K9"); got != "" {
		t.Fatalf("a short code must be refused, got %q", got)
	}
	if got := NormalizeCode("AB3K9O"); got != "" {
		t.Fatalf("0/O must not be in the alphabet, got %q", got)
	}
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		code := NewCode(func(c string) bool { return seen[c] })
		if NormalizeCode(code) != code {
			t.Fatalf("NewCode produced %q", code)
		}
		if seen[code] {
			t.Fatalf("NewCode repeated %q", code)
		}
		seen[code] = true
	}
	if !SameToken("abc", "abc") || SameToken("abc", "abd") || SameToken("abc", "ab") {
		t.Fatal("SameToken is wrong")
	}

	msg, ok := DecodePadMessage([]byte(`{"t":"s","q":3,"p":[1,2,3,4,5,6,7]}`))
	if !ok || msg.Kind != KindState || msg.Seq != 3 || msg.State.Buttons != 1 || msg.State.RY != 7 {
		t.Fatalf("DecodePadMessage = %+v ok=%v", msg, ok)
	}
	for _, bad := range []string{
		``, `[]`, `{"t":"x"}`, `{"t":"s"}`, `{"t":"s","q":0,"p":[0,0,0,0,0,0]}`,
		`{"t":"s","q":256,"p":[0,0,0,0,0,0,0]}`, `{"t":"s","q":0,"p":[0,0,0,0,0,0,-32769]}`,
		`{"t":"r","l":1,"r":1}`, `{"t":"bye"}`,
	} {
		if _, ok := DecodePadMessage([]byte(bad)); ok {
			t.Fatalf("DecodePadMessage accepted %q", bad)
		}
	}
	hmsg, ok := DecodeHostMessage([]byte(`{"t":"r","l":255,"r":0}`))
	if !ok || hmsg.Kind != KindRumble || hmsg.Left != 255 {
		t.Fatalf("DecodeHostMessage = %+v ok=%v", hmsg, ok)
	}
	hmsg, ok = DecodeHostMessage([]byte(`{"t":"bye","why":"bye"}`))
	if !ok || hmsg.Kind != KindBye || hmsg.Reason != "bye" {
		t.Fatalf("DecodeHostMessage bye = %+v ok=%v", hmsg, ok)
	}
	for _, bad := range []string{`{"t":"s","q":0,"p":[0,0,0,0,0,0,0]}`, `{"t":"r","l":256,"r":0}`, `{"t":"r","l":-1,"r":0}`} {
		if _, ok := DecodeHostMessage([]byte(bad)); ok {
			t.Fatalf("DecodeHostMessage accepted %q", bad)
		}
	}
}

// itoa keeps the test file free of a strconv import for one call site.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [4]byte
	i := len(b)
	for n > 0 && i > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
