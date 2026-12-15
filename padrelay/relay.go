package padrelay

import (
	"log/slog"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Defaults for a relay that is left alone.
const (
	DefaultMaxRooms       = 2000
	DefaultIdleTimeout    = 30 * time.Minute
	DefaultHeartbeat      = 20 * time.Second
	DefaultRatePerSecond  = 120
	DefaultRateBurst      = 90
	DefaultWriteTimeout   = 5 * time.Second
	DefaultControlTimeout = 2 * time.Second
	DefaultPadSendQueue   = 64
	DefaultHostSendQueue  = 64
)

// Config configures a Relay. The zero value is usable: every field falls back
// to its Default* above.
type Config struct {
	// AllowedOrigins is the list of page origins allowed to open a socket.
	// Empty (or a single "*") allows every origin.
	AllowedOrigins []string
	MaxRooms       int
	IdleTimeout    time.Duration
	Heartbeat      time.Duration
	RatePerSecond  int
	RateBurst      int
	Logger         *slog.Logger
}

func (c Config) withDefaults() Config {
	out := c
	if out.MaxRooms <= 0 {
		out.MaxRooms = DefaultMaxRooms
	}
	if out.IdleTimeout <= 0 {
		out.IdleTimeout = DefaultIdleTimeout
	}
	if out.Heartbeat <= 0 {
		out.Heartbeat = DefaultHeartbeat
	}
	if out.RatePerSecond <= 0 {
		out.RatePerSecond = DefaultRatePerSecond
	}
	if out.RateBurst <= 0 {
		out.RateBurst = DefaultRateBurst
	}
	if out.Logger == nil {
		out.Logger = slog.Default()
	}
	return out
}

// Relay owns every room and pairs phones with game pages.
type Relay struct {
	cfg Config

	mu    sync.Mutex
	rooms map[string]*room
	stop  chan struct{}
	once  sync.Once
}

type room struct {
	code      string
	token     string
	host      *peer
	pad       *peer
	createdAt time.Time
	touchedAt time.Time
}

// Stats is what the health endpoint reports.
type Stats struct {
	Rooms    int `json:"rooms"`
	Hosts    int `json:"hosts"`
	Pads     int `json:"pads"`
	MaxRooms int `json:"maxRooms"`
}

// NewRelay builds a relay and starts its idle-room janitor.
func NewRelay(cfg Config) *Relay {
	c := cfg.withDefaults()
	r := &Relay{cfg: c, rooms: make(map[string]*room), stop: make(chan struct{})}
	go r.janitor()
	return r
}

// Close stops the janitor and drops every room.
func (r *Relay) Close() {
	r.once.Do(func() { close(r.stop) })
	r.mu.Lock()
	rooms := make([]*room, 0, len(r.rooms))
	for _, rm := range r.rooms {
		rooms = append(rooms, rm)
	}
	r.rooms = make(map[string]*room)
	r.mu.Unlock()
	for _, rm := range rooms {
		if rm.pad != nil {
			rm.pad.shutdown("relay-closed", websocket.CloseGoingAway)
		}
		if rm.host != nil {
			rm.host.shutdown("relay-closed", websocket.CloseGoingAway)
		}
	}
}

// Stats reports how many rooms and peers are live.
func (r *Relay) Stats() Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := Stats{Rooms: len(r.rooms), MaxRooms: r.cfg.MaxRooms}
	for _, rm := range r.rooms {
		if rm.host != nil {
			s.Hosts++
		}
		if rm.pad != nil {
			s.Pads++
		}
	}
	return s
}

// Codes reports the live room codes (used by tests and the health endpoint).
func (r *Relay) Codes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.rooms))
	for code := range r.rooms {
		out = append(out, code)
	}
	return out
}

// release detaches a peer. A host leaving ends the room, and the phone in it is
// told why; a phone leaving just tells the host.
func (r *Relay) release(rm *room, p *peer) {
	r.mu.Lock()
	if rm.pad == p {
		rm.pad = nil
	}
	if rm.host == p {
		rm.host = nil
	}
	hostGone := rm.host == nil
	if hostGone {
		delete(r.rooms, rm.code)
	}
	other := rm.pad
	if p.role == "pad" {
		other = rm.host
	}
	rm.touchedAt = time.Now()
	r.mu.Unlock()

	if hostGone && p.role == "host" && other != nil {
		other.sendControl(ClosedMessage("host-left"))
		other.hangUp("host-left", websocket.CloseNormalClosure)
		return
	}
	if p.role == "pad" && other != nil {
		other.sendControl(PadMessage("left", p.id))
	}
}

// padOf returns the phone in a room, if any.
func (r *Relay) padOf(rm *room) *peer {
	r.mu.Lock()
	defer r.mu.Unlock()
	return rm.pad
}

// hostOf returns the host of a room, if any.
func (r *Relay) hostOf(rm *room) *peer {
	r.mu.Lock()
	defer r.mu.Unlock()
	return rm.host
}

func (r *Relay) touch(rm *room) {
	r.mu.Lock()
	rm.touchedAt = time.Now()
	r.mu.Unlock()
}

// janitor drops rooms whose host has been gone for IdleTimeout, so a relay that
// is left running does not accumulate dead codes.
func (r *Relay) janitor() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			cutoff := time.Now().Add(-r.cfg.IdleTimeout)
			r.mu.Lock()
			var dead []*room
			for code, rm := range r.rooms {
				if rm.host == nil && rm.touchedAt.Before(cutoff) {
					delete(r.rooms, code)
					dead = append(dead, rm)
				}
			}
			r.mu.Unlock()
			for _, rm := range dead {
				if rm.pad != nil {
					rm.pad.sendControl(ClosedMessage("idle"))
					rm.pad.hangUp("idle", websocket.CloseNormalClosure)
				}
				r.cfg.Logger.Info("padrelay: dropped idle room", "room", rm.code)
			}
		}
	}
}

// peer is one WebSocket endpoint: the game page (host) or the phone (pad).
type peer struct {
	relay *Relay
	conn  *websocket.Conn
	role  string
	id    string
	room  *room

	send      chan outFrame
	done      chan struct{}
	closeOnce sync.Once

	mu      sync.Mutex
	invalid int
	tokens  float64
	lastRef time.Time
}

// outFrame is one thing to put on the wire. A frame with close set is the
// last one: the writer sends the close frame after it, so a "closed" or "bye"
// message never loses a race with the close that follows it.
type outFrame struct {
	data  []byte
	close *closeSpec
}

type closeSpec struct {
	reason string
	status int
}

func newPeer(r *Relay, conn *websocket.Conn, role, id string) *peer {
	queue := DefaultHostSendQueue
	if role == "pad" {
		queue = DefaultPadSendQueue
	}
	return &peer{
		relay:   r,
		conn:    conn,
		role:    role,
		id:      id,
		send:    make(chan outFrame, queue),
		done:    make(chan struct{}),
		tokens:  float64(r.cfg.RateBurst),
		lastRef: time.Now(),
	}
}

// sendState queues a frame that a later one supersedes: when the queue is full
// the oldest snapshot is dropped, never the newest.
func (p *peer) sendState(b []byte) {
	frame := outFrame{data: b}
	select {
	case p.send <- frame:
	default:
		select {
		case <-p.send:
		default:
		}
		select {
		case p.send <- frame:
		case <-p.done:
		}
	}
}

// sendControl queues a frame that must not be dropped (room, closed, pad, bye).
func (p *peer) sendControl(b []byte) {
	select {
	case p.send <- outFrame{data: b}:
	case <-p.done:
	default:
		// A peer that cannot take a control frame is not worth keeping.
		p.shutdown("slow", websocket.ClosePolicyViolation)
	}
}

// hangUp asks the writer to send one last frame (already queued) and then close
// the socket, so the reason reaches the phone before the connection ends.
func (p *peer) hangUp(reason string, status int) {
	spec := &closeSpec{reason: reason, status: status}
	select {
	case p.send <- outFrame{close: spec}:
	case <-p.done:
		return
	default:
		p.shutdown(reason, status)
	}
}

// allow is a small token bucket: the phone sends at most 60 snapshots a second,
// and a hostile client is not allowed much more.
func (p *peer) allow() bool {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tokens += now.Sub(p.lastRef).Seconds() * float64(p.relay.cfg.RatePerSecond)
	p.lastRef = now
	if p.tokens > float64(p.relay.cfg.RateBurst) {
		p.tokens = float64(p.relay.cfg.RateBurst)
	}
	if p.tokens < 1 {
		return false
	}
	p.tokens--
	return true
}

// noteInvalid counts a frame the protocol does not accept and closes the
// connection once a client keeps sending them.
func (p *peer) noteInvalid() bool {
	p.mu.Lock()
	p.invalid++
	n := p.invalid
	p.mu.Unlock()
	if n >= MaxInvalidMessages {
		p.shutdown("protocol", websocket.ClosePolicyViolation)
		return false
	}
	return true
}

// shutdown closes the peer once, with the given status. The close frame is
// best effort: the socket is going away either way.
func (p *peer) shutdown(reason string, status int) {
	p.closeOnce.Do(func() {
		close(p.done)
		deadline := time.Now().Add(DefaultControlTimeout)
		_ = p.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(status, reason), deadline)
		_ = p.conn.Close()
	})
}
