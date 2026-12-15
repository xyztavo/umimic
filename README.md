# umimic 🤖

Go API for creating personalized chatbots using OpenRouter with message history and custom personalities.

## Stack

Go 1.24 • Chi Router • OpenRouter API • CORS

## Pricing

Uses OpenRouter with `gpt-4o-mini` by default:
- ~$0.75 per 1K messages
- ~$7.50 per 10K messages

Check other models at [openrouter.ai/docs/models](https://openrouter.ai/docs/models)

## Quick Start

```bash
git clone https://github.com/xyztavo/umimic.git
cd umimic
cp .env.example .env
```

Edit `.env`:
```env
OPENROUTER_API_KEY=your_key
PORT=3000
ALLOWED_ORIGINS=http://localhost:3000
```

Run:
```bash
go mod download
go run main.go
```

## API

**POST /api/message**
```json
{
  "message": "your message",
  "history": [
    { "role": "system", "content": "personality" },
    { "role": "user", "content": "previous msg" },
    { "role": "assistant", "content": "previous response" }
  ]
}
```

Response: `{ "reply": "bot response" }`

**GET /api/healthz** - Health check

## Pad relay (QR phone joystick) 🎮📱

The game page can show a QR code that turns a phone into a controller: the phone
page opens a WebSocket to this service and streams XInput snapshots, and the
game's rumble comes back the other way. One phone per room, one room per game.

```
GET /pad/ws/room/{CODE}?role=host&token=<secret>   the game page (opens the room)
GET /pad/ws/room/{CODE}?role=pad&pad=<id>          the phone (joins the room)
GET /pad/healthz                                   rooms, hosts, pads
```

`{CODE}` is 6 characters from `ABCDEFGHJKLMNPQRSTUVWXYZ23456789` (no 0/O, 1/I/L,
so it can be read off a screen). The host picks the code and keeps `token`; a
second host with a different token, a second phone, or a phone with no room is
refused with a plain HTTP status (403/404/409/503) before the socket is opened.

Wire format (text frames, at most 1 KiB):

```
pad  -> host   {"t":"s","q":<seq 0..255>,"p":[buttons,lt,rt,lx,ly,rx,ry]}
               {"t":"ping","a":<ms>}   {"t":"pong","a":<ms>}
host -> pad    {"t":"r","l":<0..255>,"r":<0..255>}   {"t":"bye","why":"..."}
               {"t":"ping","a":<ms>}   {"t":"pong","a":<ms>}
relay -> both  {"t":"room","role":"host"|"pad","room":"<CODE>"}
               {"t":"closed","reason":"..."}
relay -> host  {"t":"pad","ev":"joined"|"left","id":"<padID>"}
```

`buttons` is a 16-bit XInput mask, the triggers are 0..255, the thumbsticks are
-32768..32767 with up positive. The phone sends a snapshot when it changes
(60 Hz while a thumb moves) and a keepalive otherwise; the relay drops snapshots
above its rate limit, and a "bye" from the host hangs up on that phone without
ending the room. The browser half of this protocol lives in the game repository,
in `scripts/recomp/web/pad_protocol.mjs`; keep the two in step.

`PAD_RELAY_DISABLED=1` leaves the relay out of a deployment.
`ALLOWED_ORIGINS` also gates the WebSocket handshake (empty means any origin).

### Tests

```bash
go test ./padrelay/
```

## Deploy

### DisCloud
1. Create `discloud.config`:
1.1. Create subdomain which is the same as ID
```
ID=umimic
TYPE=site
MAIN=main.go
RAM=256
VERSION=latest
```
2. Connect GitHub at [discloud.app](https://discloud.app)
3. Add env vars: `OPENROUTER_API_KEY`, `PORT=8080`, `ALLOWED_ORIGINS`

## How It Works

Frontend → Backend (+ history) → OpenRouter → Response

Personalities are sent as first message with `role: "system"` in history.

## License

MIT License - see [LICENSE](LICENSE) file for details.

Made with ❤️ by ustav