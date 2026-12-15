// Package padrelay is the WebSocket relay behind the QR phone joystick: it pairs
// one phone ("pad") with one game page ("host") per room code and forwards the
// pad's XInput snapshots to the host and the host's rumble back to the phone.
//
// The browser side of this protocol lives in the game repository, in
// scripts/recomp/web/pad_protocol.mjs; the wire format is documented in both
// places and the two must stay in step:
//
//	pad  -> host:  {"t":"s","q":<seq 0..255>,"p":[buttons,lt,rt,lx,ly,rx,ry]}
//	               {"t":"ping","a":<ms>}   {"t":"pong","a":<ms>}
//	host -> pad:   {"t":"r","l":<0..255>,"r":<0..255>}   {"t":"bye","why":"..."}
//	               {"t":"ping","a":<ms>}   {"t":"pong","a":<ms>}
//	relay -> both: {"t":"room","role":"host"|"pad","room":"<CODE>"}
//	               {"t":"closed","reason":"..."}
//	relay -> host: {"t":"pad","ev":"joined"|"left","id":"<padID>"}
//
// The host is authoritative: it decides which player slot the pad gets and asks
// the relay to drop the pad with a "bye".
package padrelay

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"strings"
)

const (
	// CodeLen is the length of a room code, in characters.
	CodeLen = 6
	// CodeAlphabet avoids 0/O and 1/I/L so a code can be read off a screen.
	CodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	// MaxMessageBytes is the largest frame the relay accepts from either side.
	MaxMessageBytes = 1024
	// MaxInvalidMessages closes a connection that keeps sending nonsense.
	MaxInvalidMessages = 20
)

// PadState is one phone snapshot in XInput's own shape: buttons is a 16-bit
// mask, triggers are 0..255, thumbs are -32768..32767 with up positive.
type PadState struct {
	Buttons int `json:"buttons"`
	LT      int `json:"lt"`
	RT      int `json:"rt"`
	LX      int `json:"lx"`
	LY      int `json:"ly"`
	RX      int `json:"rx"`
	RY      int `json:"ry"`
}

// Kind is what a decoded message from an endpoint is.
type Kind string

const (
	// KindState is a phone snapshot ("s").
	KindState Kind = "state"
	// KindRumble is the game's rumble for the phone ("r").
	KindRumble Kind = "rumble"
	// KindBye tells the phone the host is done with it ("bye").
	KindBye Kind = "bye"
	// KindPing and KindPong are the two sides' keepalives.
	KindPing Kind = "ping"
	KindPong Kind = "pong"
)

// Message is a decoded frame; only the fields its Kind uses are set.
type Message struct {
	Kind   Kind
	Seq    int
	State  PadState
	Left   int
	Right  int
	Reason string
	At     float64
}

type wireState struct {
	T string `json:"t"`
	Q *int   `json:"q"`
	P []int  `json:"p"`
}

type wireRumble struct {
	T string `json:"t"`
	L *int   `json:"l"`
	R *int   `json:"r"`
}

type wireReason struct {
	T   string `json:"t"`
	Why string `json:"why"`
}

type wireKeepalive struct {
	T string   `json:"t"`
	A *float64 `json:"a"`
}

// NormalizeCode upper-cases a room code and drops anything that is not one of
// the alphabet's characters. It returns "" when the result is not a full code.
func NormalizeCode(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		if strings.ContainsRune(CodeAlphabet, r) {
			b.WriteRune(r)
		}
	}
	code := b.String()
	if len(code) != CodeLen {
		return ""
	}
	return code
}

// NewCode returns a fresh room code that is not in existing.
func NewCode(existing func(string) bool) string {
	buf := make([]byte, CodeLen)
	for attempt := 0; attempt < 64; attempt++ {
		if _, err := rand.Read(buf); err != nil {
			break
		}
		var b strings.Builder
		for i := 0; i < CodeLen; i++ {
			b.WriteByte(CodeAlphabet[int(buf[i])%len(CodeAlphabet)])
		}
		code := b.String()
		if existing == nil || !existing(code) {
			return code
		}
	}
	// rand.Read failing is not something a phone controller should die on.
	var b strings.Builder
	for i := 0; i < CodeLen; i++ {
		b.WriteByte(CodeAlphabet[i%len(CodeAlphabet)])
	}
	return b.String()
}

// NewToken returns the secret a host keeps for its room (hex, 48 characters).
func NewToken() string {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	const hex = "0123456789abcdef"
	var b strings.Builder
	for _, v := range buf {
		b.WriteByte(hex[v>>4])
		b.WriteByte(hex[v&0x0f])
	}
	return b.String()
}

// SameToken compares two host tokens without leaking where they differ.
func SameToken(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// NewPeerID returns an opaque id for a phone, so the host can tell two pads
// apart when one reconnects.
func NewPeerID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "pad"
	}
	const hex = "0123456789abcdef"
	var b strings.Builder
	for _, v := range buf {
		b.WriteByte(hex[v>>4])
		b.WriteByte(hex[v&0x0f])
	}
	return b.String()
}

// DecodePadMessage decodes a frame a phone sent. ok is false for anything that
// is not a valid pad message.
func DecodePadMessage(raw []byte) (msg Message, ok bool) {
	var head struct {
		T string `json:"t"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return Message{}, false
	}
	switch head.T {
	case "s":
		var m wireState
		if err := json.Unmarshal(raw, &m); err != nil {
			return Message{}, false
		}
		if len(m.P) != 7 {
			return Message{}, false
		}
		seq := 0
		if m.Q != nil {
			seq = *m.Q
		}
		if seq < 0 || seq > 255 {
			return Message{}, false
		}
		st := PadState{}
		for i, v := range m.P {
			switch i {
			case 0:
				if v < 0 || v > 0xffff {
					return Message{}, false
				}
				st.Buttons = v
			case 1, 2:
				if v < 0 || v > 255 {
					return Message{}, false
				}
				if i == 1 {
					st.LT = v
				} else {
					st.RT = v
				}
			default:
				if v < -32768 || v > 32767 {
					return Message{}, false
				}
				switch i {
				case 3:
					st.LX = v
				case 4:
					st.LY = v
				case 5:
					st.RX = v
				case 6:
					st.RY = v
				}
			}
		}
		return Message{Kind: KindState, Seq: seq, State: st}, true
	case "ping", "pong":
		var m wireKeepalive
		if err := json.Unmarshal(raw, &m); err != nil {
			return Message{}, false
		}
		at := 0.0
		if m.A != nil {
			at = *m.A
		}
		kind := KindPing
		if head.T == "pong" {
			kind = KindPong
		}
		return Message{Kind: kind, At: at}, true
	default:
		return Message{}, false
	}
}

// DecodeHostMessage decodes a frame the host sent. ok is false for anything
// that is not a valid host message.
func DecodeHostMessage(raw []byte) (msg Message, ok bool) {
	var head struct {
		T string `json:"t"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return Message{}, false
	}
	switch head.T {
	case "r":
		var m wireRumble
		if err := json.Unmarshal(raw, &m); err != nil {
			return Message{}, false
		}
		left, right := 0, 0
		if m.L != nil {
			left = *m.L
		}
		if m.R != nil {
			right = *m.R
		}
		if left < 0 || left > 255 || right < 0 || right > 255 {
			return Message{}, false
		}
		return Message{Kind: KindRumble, Left: left, Right: right}, true
	case "bye":
		var m wireReason
		if err := json.Unmarshal(raw, &m); err != nil {
			return Message{}, false
		}
		return Message{Kind: KindBye, Reason: m.Why}, true
	case "ping", "pong":
		var m wireKeepalive
		if err := json.Unmarshal(raw, &m); err != nil {
			return Message{}, false
		}
		at := 0.0
		if m.A != nil {
			at = *m.A
		}
		kind := KindPing
		if head.T == "pong" {
			kind = KindPong
		}
		return Message{Kind: kind, At: at}, true
	default:
		return Message{}, false
	}
}

// RoomMessage is the first frame a peer receives, naming its role and room.
func RoomMessage(role, room string) []byte {
	b, _ := json.Marshal(map[string]string{"t": "room", "role": role, "room": room})
	return b
}

// ClosedMessage tells a peer the room is gone.
func ClosedMessage(reason string) []byte {
	b, _ := json.Marshal(map[string]string{"t": "closed", "reason": reason})
	return b
}

// PadMessage tells the host a phone joined or left.
func PadMessage(event, id string) []byte {
	b, _ := json.Marshal(map[string]string{"t": "pad", "ev": event, "id": id})
	return b
}
