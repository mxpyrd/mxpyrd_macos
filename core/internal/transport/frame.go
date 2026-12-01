// Package transport carries a mxpyrd session across the public internet.
//
// A small coordination server (cmd/mxpyrd-relay) pairs a host and a viewer
// that share a room name and pairing token. The two ends then exchange ICE
// credentials and candidates through the server and try to punch a direct
// UDP path (KCP gives it reliable, ordered delivery). When the hole cannot be
// punched, the very same server connection is switched into a raw byte pipe
// and the session runs through the server instead.
//
// The server never sees the access password: the session layer above still
// performs its own password handshake and AES-256-GCM encryption end to end,
// whichever path carries the bytes.
package transport

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Frame types exchanged with the coordination server.
const (
	tRegister   = "register"   // host -> server: keep me reachable under key
	tRegistered = "registered" // server -> host
	tIncoming   = "incoming"   // server -> host: a viewer wants session sid
	tAccept     = "accept"     // host -> server (new conn): I take session sid
	tConnect    = "connect"    // viewer -> server: connect me to key
	tPaired     = "paired"     // server -> both: signalling channel is live
	tError      = "error"      // server -> any
	tPing       = "ping"
	tPong       = "pong"

	// Forwarded verbatim between the two ends once paired.
	tOffer    = "offer"     // ICE ufrag/pwd + wanted mode
	tAnswer   = "answer"    // ICE ufrag/pwd
	tCand     = "cand"      // one ICE candidate
	tP2POK    = "p2p-ok"    // viewer: direct path verified, signalling done
	tRelay    = "relay"     // viewer: switch this connection to relay
	tRelayAck = "relay-ack" // host: switched, raw bytes follow
	tNoP2P    = "no-p2p"    // host: refuses direct connections

	// v2 (ID server + relay split). Old servers answer these with an error,
	// old clients never send them.
	tRequestID = "request-id" // device -> ID server: give me (or confirm) my ID
	tAssigned  = "id"         // ID server -> device: Room is your ID
	tRelayTo   = "relay-to"   // ID server -> both ends: continue on relay Addr with Tok
	tJoin      = "join"       // end -> relay: I am side Mode ("v"/"h") of Tok
	tStatus    = "status"     // anyone -> relay: load (N sessions of Max)
)

const maxFrame = 64 << 10

type frame struct {
	T     string `json:"t"`
	Key   string `json:"key,omitempty"`
	SID   string `json:"sid,omitempty"`
	Mode  string `json:"mode,omitempty"`
	Ufrag string `json:"ufrag,omitempty"`
	Pwd   string `json:"pwd,omitempty"`
	Cand  string `json:"cand,omitempty"`
	Msg   string `json:"msg,omitempty"`
	Ver   int    `json:"ver,omitempty"`
	ID    string `json:"id,omitempty"` // register: listener instance id

	// v2 fields.
	Room string `json:"room,omitempty"` // request-id: wanted ID; id/register: the ID
	Pub  string `json:"pub,omitempty"`  // device public key (Ed25519, hex)
	TS   int64  `json:"ts,omitempty"`   // signature time (unix seconds)
	Sig  string `json:"sig,omitempty"`  // device signature (hex)
	Addr string `json:"addr,omitempty"` // relay-to: relay address
	Tok  string `json:"tok,omitempty"`  // relay-to / join: relay ticket
	N    int    `json:"n,omitempty"`    // status: active relayed sessions
	Max  int    `json:"max,omitempty"`  // status: session cap, 0 = unlimited

	// v3 access key (mxpy_rd_server [server] access_key): HMAC proof that
	// the client knows the server's key, see access.go. Old servers ignore
	// it.
	Acc string `json:"acc,omitempty"`
}

// protoVersion 2 understands relay-to (relay on another server) and device
// keys. The server only redirects a session when both ends report >= 2.
const protoVersion = 2

func writeFrame(w io.Writer, f frame) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if len(b) > maxFrame {
		return errors.New("frame too large")
	}
	buf := make([]byte, 4+len(b))
	binary.BigEndian.PutUint32(buf, uint32(len(b)))
	copy(buf[4:], b)
	_, err = w.Write(buf)
	return err
}

func readFrame(r *bufio.Reader) (frame, error) {
	var f frame
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return f, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > maxFrame {
		return f, fmt.Errorf("bad frame length %d", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return f, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("bad frame: %w", err)
	}
	return f, nil
}
