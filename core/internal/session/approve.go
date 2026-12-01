package session

import (
	"bufio"
	"crypto/hmac"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"time"
)

// Connection approval (v1.18, like RustDesk's "accept / dismiss" prompt).
//
// When the host requires it, after the password check the host sends
// statusPending instead of statusOK. The viewer answers with its ViewerInfo
//
//	[length u16][JSON][HMAC-SHA256(master, "mxpyrd-viewer-info" | JSON)]
//
// and waits up to ApproveTimeout (plus slack) for the final status. The host
// shows the prompt meanwhile and answers statusOK (then the normal server
// proof), statusRejected or statusApproveTimeout. A viewer that hangs up
// while waiting cancels the prompt.

// ViewerInfo is what the host's user sees about who is connecting.
type ViewerInfo struct {
	ID   string `json:"id,omitempty"`   // the viewer's own 9-digit ID, when it has one
	Name string `json:"name,omitempty"` // the viewer's computer name
}

// ApproveResult is the host user's answer.
type ApproveResult int

const (
	ApproveAccept ApproveResult = iota
	ApproveReject
	ApproveTimedOut
)

// ApproveRequest is handed to HostOptions.Approve.
type ApproveRequest struct {
	Remote   string // network address the connection came from
	Viewer   ViewerInfo
	Files    bool      // a file transfer connection rather than a desktop
	Deadline time.Time // the prompt must be gone by then
	// Cancel is closed when the viewer hung up or the time ran out; the
	// prompt should close itself.
	Cancel <-chan struct{}
	// Audio is the 「允许传声音」 default (v1.19); the prompt shows it as a
	// check box and reports the user's choice with SetAudio before
	// answering ApproveAccept.
	Audio    bool
	SetAudio func(allow bool)
}

type approveFunc func(files bool, info ViewerInfo, cancel <-chan struct{}) ApproveResult

const maxViewerInfo = 1024

// approveTimeout is ApproveTimeout; tests shorten it.
var approveTimeout = ApproveTimeout

// errViewerGone is returned when the viewer hung up during the prompt.
var errViewerGone = errors.New("对方在等待接受时取消了连接")

func viewerInfoMAC(master, body []byte) []byte {
	return authProof(master, "mxpyrd-viewer-info", body, nil)
}

func serverApprove(raw net.Conn, r *bufio.Reader, master []byte, files bool, approve approveFunc) error {
	if _, err := raw.Write([]byte{statusPending}); err != nil {
		return err
	}
	_ = raw.SetDeadline(time.Now().Add(handshakeTimeout))
	var lb [2]byte
	if _, err := io.ReadFull(r, lb[:]); err != nil {
		return err
	}
	n := int(binary.BigEndian.Uint16(lb[:]))
	if n > maxViewerInfo {
		return ErrProtocol
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return err
	}
	mac := make([]byte, 32)
	if _, err := io.ReadFull(r, mac); err != nil {
		return err
	}
	if !hmac.Equal(mac, viewerInfoMAC(master, body)) {
		return ErrProtocol
	}
	var info ViewerInfo
	if n > 0 {
		_ = json.Unmarshal(body, &info)
	}
	if len(info.ID) > 32 {
		info.ID = info.ID[:32]
	}
	if len([]rune(info.Name)) > 64 {
		info.Name = string([]rune(info.Name)[:64])
	}

	// Notice a viewer that gives up while the prompt is open: it sends
	// nothing until the final status, so a read that returns means it left.
	_ = raw.SetDeadline(time.Now().Add(approveTimeout + 15*time.Second))
	cancel := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		if _, err := r.Peek(1); err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return
			}
			select {
			case <-cancel:
			default:
				close(cancel)
			}
		}
	}()
	res := approve(files, info, cancel)
	// Stop the watcher before anything else reads from r.
	_ = raw.SetReadDeadline(time.Now())
	<-watchDone
	_ = raw.SetDeadline(time.Now().Add(handshakeTimeout))
	select {
	case <-cancel:
		return errViewerGone
	default:
	}
	switch res {
	case ApproveAccept:
		return nil
	case ApproveReject:
		_, _ = raw.Write([]byte{statusRejected})
		return ErrRejected
	default:
		_, _ = raw.Write([]byte{statusApproveTimeout})
		return ErrApproveTimeout
	}
}

func clientWaitApproval(raw net.Conn, r *bufio.Reader, master []byte, info *ViewerInfo, onWait func()) (byte, error) {
	var v ViewerInfo
	if info != nil {
		v = *info
	}
	body, _ := json.Marshal(v)
	msg := make([]byte, 2, 2+len(body)+32)
	binary.BigEndian.PutUint16(msg, uint16(len(body)))
	msg = append(msg, body...)
	msg = append(msg, viewerInfoMAC(master, body)...)
	if _, err := raw.Write(msg); err != nil {
		return 0, err
	}
	_ = raw.SetDeadline(time.Now().Add(approveTimeout + 15*time.Second))
	if onWait != nil {
		onWait()
	}
	status, err := r.ReadByte()
	if err != nil {
		return 0, err
	}
	_ = raw.SetDeadline(time.Now().Add(handshakeTimeout))
	return status, nil
}

// runApprove asks the host's user, enforcing ApproveTimeout even when the
// prompt does not answer, and closes cancel for the prompt when time is up.
func (h *Host) runApprove(remote string, audioChoice *atomic.Int32) approveFunc {
	return func(files bool, info ViewerInfo, viewerGone <-chan struct{}) ApproveResult {
		cancel := make(chan struct{})
		result := make(chan ApproveResult, 1)
		req := ApproveRequest{Remote: remote, Viewer: info, Files: files,
			Deadline: time.Now().Add(approveTimeout), Cancel: cancel,
			Audio: h.allowAudio.Load() && h.opts.Audio != nil}
		if h.opts.Audio != nil && !files {
			req.SetAudio = func(allow bool) {
				if allow {
					audioChoice.Store(1)
				} else {
					audioChoice.Store(2)
				}
			}
		}
		go func() { result <- h.opts.Approve(req) }()
		t := time.NewTimer(approveTimeout)
		defer t.Stop()
		select {
		case r := <-result:
			close(cancel)
			return r
		case <-t.C:
			close(cancel)
			return ApproveTimedOut
		case <-viewerGone:
			close(cancel)
			return ApproveReject
		}
	}
}

// describeViewer is "ID 123 456 789（PC-NAME）" or the address.
func describeViewer(info ViewerInfo, remote string) string {
	s := ""
	if info.ID != "" {
		s = "ID " + info.ID
	}
	if info.Name != "" {
		if s != "" {
			s += "（" + info.Name + "）"
		} else {
			s = info.Name
		}
	}
	if s == "" {
		return remote
	}
	return s + " · " + remote
}
