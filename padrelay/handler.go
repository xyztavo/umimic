package padrelay

import (
	"encoding/json"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// Handler returns the HTTP handler for one room endpoint. Mount it so the room
// code is the last path segment:
//
//	r.Get("/pad/ws/room/{code}", relay.Handler())
//
// The query decides the role: ?role=host&token=<secret> for the game page,
// ?role=pad&pad=<id> for the phone.
func (r *Relay) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		code := NormalizeCode(path.Base(req.URL.Path))
		if code == "" {
			http.Error(w, "invalid room code", http.StatusBadRequest)
			return
		}
		q := req.URL.Query()
		role := q.Get("role")
		if role != "host" && role != "pad" {
			http.Error(w, "role must be host or pad", http.StatusBadRequest)
			return
		}
		if !r.originAllowed(req) {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}

		// Reserve the slot before the upgrade, so a refusal is a plain HTTP
		// error the page can show instead of a socket that closes at once.
		rm, status, reason := r.reserve(code, q.Get("token"), role == "host")
		if status != 0 {
			http.Error(w, reason, status)
			return
		}

		conn, err := r.upgrader().Upgrade(w, req, nil)
		if err != nil {
			r.unreserve(rm, role)
			return
		}
		conn.SetReadLimit(MaxMessageBytes)

		id := q.Get("pad")
		if role == "pad" && (id == "" || len(id) > 64) {
			id = NewPeerID()
		}
		p := newPeer(r, conn, role, id)
		p.room = rm
		if !r.attach(rm, p) {
			// The slot was taken between the reservation and the upgrade.
			p.shutdown("room busy", websocket.ClosePolicyViolation)
			return
		}
		r.serve(p)
	}
}

// reserve takes the room slot for a role and returns the live room, or a
// status to refuse the request with.
func (r *Relay) reserve(code, token string, host bool) (*room, int, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rm := r.rooms[code]
	if host {
		if token == "" || len(token) > 128 {
			return nil, 403, "token required"
		}
		if rm == nil {
			if len(r.rooms) >= r.cfg.MaxRooms {
				return nil, 503, "relay full"
			}
			rm = &room{code: code, token: token, createdAt: time.Now(), touchedAt: time.Now()}
			r.rooms[code] = rm
			return rm, 0, ""
		}
		if !SameToken(rm.token, token) {
			return nil, 403, "room code taken"
		}
		if rm.host != nil {
			return nil, 409, "host already connected"
		}
		return rm, 0, ""
	}
	if rm == nil || rm.host == nil {
		return nil, 404, "no such room"
	}
	if rm.pad != nil {
		return nil, 409, "room busy"
	}
	return rm, 0, ""
}

// attach binds a peer to the room slot it reserved.
func (r *Relay) attach(rm *room, p *peer) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	live := r.rooms[rm.code]
	if live == nil {
		return false
	}
	if p.role == "host" {
		if live.host != nil {
			return false
		}
		live.host = p
	} else {
		if live.pad != nil {
			return false
		}
		live.pad = p
	}
	live.touchedAt = time.Now()
	p.room = live
	return true
}

// unreserve gives back a reservation whose upgrade never happened.
func (r *Relay) unreserve(rm *room, role string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	live := r.rooms[rm.code]
	if live == nil {
		return
	}
	if role == "host" && live.host == nil && live.pad == nil {
		delete(r.rooms, rm.code)
	}
}

func (r *Relay) originAllowed(req *http.Request) bool {
	allowed := r.cfg.AllowedOrigins
	if len(allowed) == 0 {
		return true
	}
	for _, a := range allowed {
		if a == "*" {
			return true
		}
	}
	origin := req.Header.Get("Origin")
	if origin == "" {
		return true // a native client or a local driver
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	for _, a := range allowed {
		if strings.EqualFold(a, origin) {
			return true
		}
		if au, err := url.Parse(a); err == nil && strings.EqualFold(au.Host, u.Host) {
			return true
		}
	}
	return false
}

// upgrader is the WebSocket handshake. CheckOrigin runs the same rule as
// originAllowed, so the browser is refused before a socket exists.
func (r *Relay) upgrader() *websocket.Upgrader {
	return &websocket.Upgrader{
		ReadBufferSize:  2048,
		WriteBufferSize: 2048,
		CheckOrigin:     func(req *http.Request) bool { return r.originAllowed(req) },
	}
}

// serve runs one connection: a writer goroutine, a heartbeat and the read loop.
func (r *Relay) serve(p *peer) {
	defer p.shutdown("done", websocket.CloseNormalClosure)
	defer r.release(p.room, p)

	p.sendControl(RoomMessage(p.role, p.room.code))
	if p.role == "pad" {
		if host := r.hostOf(p.room); host != nil {
			host.sendControl(PadMessage("joined", p.id))
		}
	}

	go p.writeLoop()
	go p.heartbeat()

	p.conn.SetReadDeadline(time.Now().Add(r.cfg.Heartbeat * 2))
	p.conn.SetPongHandler(func(string) error {
		return p.conn.SetReadDeadline(time.Now().Add(r.cfg.Heartbeat * 2))
	})

	for {
		typ, data, err := p.conn.ReadMessage()
		if err != nil {
			return
		}
		if typ != websocket.TextMessage {
			if !p.noteInvalid() {
				return
			}
			continue
		}
		if !p.allow() {
			continue // a burst above the rate limit: snapshots are superseded anyway
		}
		if !r.forward(p, data) {
			if !p.noteInvalid() {
				return
			}
			continue
		}
		r.touch(p.room)
	}
}

// forward moves one frame to the other side of the room.
func (r *Relay) forward(p *peer, data []byte) bool {
	if p.role == "pad" {
		msg, ok := DecodePadMessage(data)
		if !ok {
			return false
		}
		host := r.hostOf(p.room)
		if host == nil {
			return true
		}
		switch msg.Kind {
		case KindState:
			host.sendState(data)
		default:
			host.sendControl(data)
		}
		return true
	}
	msg, ok := DecodeHostMessage(data)
	if !ok {
		return false
	}
	pad := r.padOf(p.room)
	if pad == nil {
		return true
	}
	switch msg.Kind {
	case KindRumble:
		pad.sendState(data)
	case KindBye:
		pad.sendControl(data)
		// The host is done with this phone: drop it, but keep the room.
		r.mu.Lock()
		if p.room.pad == pad {
			p.room.pad = nil
		}
		r.mu.Unlock()
		pad.hangUp("bye", websocket.CloseNormalClosure)
	default:
		pad.sendControl(data)
	}
	return true
}

// writeLoop is the only writer of data frames.
func (p *peer) writeLoop() {
	for {
		select {
		case <-p.done:
			return
		case frame := <-p.send:
			_ = p.conn.SetWriteDeadline(time.Now().Add(DefaultWriteTimeout))
			if frame.close != nil {
				p.shutdown(frame.close.reason, frame.close.status)
				return
			}
			if len(frame.data) == 0 {
				continue
			}
			if err := p.conn.WriteMessage(websocket.TextMessage, frame.data); err != nil {
				p.shutdown("write", websocket.CloseInternalServerErr)
				return
			}
		}
	}
}

// heartbeat keeps the connection alive through proxies (DisCloud's included)
// and notices a phone that walked out of Wi-Fi range. A missed pong is caught
// by the read deadline the pong handler refreshes.
func (p *peer) heartbeat() {
	ticker := time.NewTicker(p.relay.cfg.Heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-ticker.C:
			deadline := time.Now().Add(DefaultControlTimeout)
			if err := p.conn.WriteControl(websocket.PingMessage, nil, deadline); err != nil {
				p.shutdown("timeout", websocket.ClosePolicyViolation)
				return
			}
		}
	}
}

// Healthz answers the relay's health check.
func (r *Relay) Healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "relay": r.Stats()})
}
