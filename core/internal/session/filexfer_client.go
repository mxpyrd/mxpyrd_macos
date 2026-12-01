package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrFileUnsupported is returned when the host closes the connection on
// the file transfer magic: it runs a version before v1.17.0.
var ErrFileUnsupported = errors.New("对方版本过旧，不支持文件传输（需要 v1.17.0 或更新）")

// ConflictError reports that the destination file already exists. Size and
// MTime describe the existing file; CanResume is true when it is shorter
// than the source, so ConflictResume can append to it.
type ConflictError struct {
	Size      int64
	MTime     int64
	CanResume bool
}

func (e *ConflictError) Error() string { return "目标位置已有同名文件" }

// FileClientOptions configures a file transfer connection. Callbacks run on
// background goroutines.
type FileClientOptions struct {
	Logf    func(format string, args ...interface{})
	OnClose func(err error)
	// Viewer identifies this side when the host asks its user to accept.
	Viewer ViewerInfo
	// OnWaitApproval runs when the host is waiting for its user to accept.
	OnWaitApproval func()
}

// FileHello describes the host's file system.
type FileHello struct {
	Sep  string // path separator, "\\" on Windows
	Home string // the host user's home folder
	OS   string
}

// FileClient is the viewer side of a file transfer session.
type FileClient struct {
	conn  *Conn
	opts  FileClientOptions
	hello FileHello

	mu      sync.Mutex
	nextID  uint32
	pending map[uint32]chan fileResp
	recvs   map[uint32]*clientRecv
	sends   map[uint32]*sendWindow

	done     chan struct{}
	closeOne sync.Once
	closeErr atomic.Value
	lastRecv atomic.Int64
}

type clientRecv struct {
	mu       sync.Mutex
	dest     string
	pw       *partWriter
	result   chan error
	progress func(int64)
	finished bool
}

// DialFiles authenticates over raw (LAN TCP, P2P or relay stream) in file
// transfer mode and waits for the host's hello. The client owns raw
// afterwards.
func DialFiles(raw net.Conn, password string, opts FileClientOptions) (*FileClient, error) {
	sc, err := clientHandshake(raw, password, fileMagic, &opts.Viewer, opts.OnWaitApproval)
	if err != nil {
		_ = raw.Close()
		if errors.Is(err, errHelloRejected) {
			return nil, ErrFileUnsupported
		}
		return nil, err
	}
	_ = sc.SetReadDeadline(time.Now().Add(handshakeTimeout))
	typ, payload, err := sc.ReadMsg()
	if err != nil {
		_ = sc.Close()
		return nil, normalizeErr(err)
	}
	var h fileResp
	if typ != MsgFileResp || json.Unmarshal(payload, &h) != nil || h.Op != "hello" {
		_ = sc.Close()
		return nil, ErrProtocol
	}
	if h.Err != "" {
		_ = sc.Close()
		return nil, errors.New(h.Err)
	}
	sep := h.Sep
	if sep != "/" && sep != "\\" {
		sep = "\\"
	}
	c := &FileClient{
		conn:    sc,
		opts:    opts,
		hello:   FileHello{Sep: sep, Home: h.Home, OS: h.OS},
		pending: map[uint32]chan fileResp{},
		recvs:   map[uint32]*clientRecv{},
		sends:   map[uint32]*sendWindow{},
		done:    make(chan struct{}),
	}
	c.lastRecv.Store(time.Now().UnixNano())
	go c.readLoop()
	go c.pingLoop()
	return c, nil
}

// Hello returns what the host said about its file system.
func (c *FileClient) Hello() FileHello { return c.hello }

// Done is closed when the connection ends.
func (c *FileClient) Done() <-chan struct{} { return c.done }

func (c *FileClient) logf(format string, args ...interface{}) {
	if c.opts.Logf != nil {
		c.opts.Logf(format, args...)
	}
}

func (c *FileClient) err() error {
	if v, ok := c.closeErr.Load().(error); ok && v != nil {
		return v
	}
	return ErrClosed
}

func (c *FileClient) readLoop() {
	defer func() {
		if r := recover(); r != nil {
			c.fail(fmt.Errorf("内部错误: %v", r))
		}
	}()
	for {
		typ, payload, err := c.conn.ReadMsg()
		if err != nil {
			c.fail(err)
			return
		}
		c.lastRecv.Store(time.Now().UnixNano())
		switch typ {
		case MsgFileResp:
			var r fileResp
			if json.Unmarshal(payload, &r) != nil {
				continue
			}
			c.onResp(r)
		case MsgFileData:
			id, off, data, ok := decodeFileData(payload)
			if !ok {
				continue
			}
			c.mu.Lock()
			rx := c.recvs[id]
			c.mu.Unlock()
			if rx != nil {
				c.onData(id, rx, off, data)
			}
		case MsgFileAck:
			id, n, ok := decodeFileAck(payload)
			if !ok {
				continue
			}
			c.mu.Lock()
			w := c.sends[id]
			c.mu.Unlock()
			if w != nil {
				w.ack(n)
			}
		case MsgNotice:
			if len(payload) > 0 {
				c.logf("%s", string(payload))
			}
		}
	}
}

func (c *FileClient) onResp(r fileResp) {
	c.mu.Lock()
	rx := c.recvs[r.ID]
	ch := c.pending[r.ID]
	c.mu.Unlock()
	if rx != nil {
		c.onRecvResp(r.ID, rx, r)
		return
	}
	if ch != nil {
		select {
		case ch <- r:
		default:
		}
	}
}

func (c *FileClient) onRecvResp(id uint32, rx *clientRecv, r fileResp) {
	rx.mu.Lock()
	defer rx.mu.Unlock()
	if rx.finished {
		return
	}
	finish := func(err error) {
		rx.finished = true
		if rx.pw != nil {
			if err == nil {
				err = rx.pw.finish()
			} else {
				rx.pw.abort()
			}
		}
		rx.result <- err
	}
	switch {
	case r.Err != "":
		finish(errors.New(r.Err))
	case r.Done:
		if rx.pw == nil || !rx.pw.complete() {
			finish(errors.New("收到的数据不完整"))
			return
		}
		finish(nil)
	case r.OK:
		if rx.pw != nil {
			return
		}
		pw, err := openPart(rx.dest, r.Size, r.MTime)
		if err != nil {
			finish(err)
			c.sendCancel(id)
			return
		}
		rx.pw = pw
		if pw.off != r.Offset {
			if r.Offset != 0 {
				finish(errors.New("续传位置不一致"))
				c.sendCancel(id)
				return
			}
			if err := pw.restart(); err != nil {
				finish(err)
				c.sendCancel(id)
				return
			}
		}
		if rx.progress != nil {
			rx.progress(pw.off)
		}
	}
}

func (c *FileClient) onData(id uint32, rx *clientRecv, off int64, data []byte) {
	rx.mu.Lock()
	defer rx.mu.Unlock()
	if rx.finished || rx.pw == nil {
		return
	}
	if err := rx.pw.write(off, data); err != nil {
		rx.finished = true
		rx.pw.abort()
		rx.result <- fmt.Errorf("写入本机文件失败：%s", FileErrText(err))
		c.sendCancel(id)
		return
	}
	if rx.progress != nil {
		rx.progress(rx.pw.off)
	}
	_ = c.conn.WriteMsg(MsgFileAck, encodeFileAck(id, rx.pw.off))
}

func (c *FileClient) pingLoop() {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			if time.Since(time.Unix(0, c.lastRecv.Load())) > 20*time.Second {
				c.fail(ErrTimeout)
				return
			}
			var b [8]byte
			go func() { _ = c.conn.WriteMsg(MsgPing, b[:]) }()
		}
	}
}

// ErrConnLost is what transfers report when the file connection dies; the
// underlying network error goes to the log.
var ErrConnLost = errors.New("对方已断开或网络中断")

func (c *FileClient) fail(err error) {
	c.closeOne.Do(func() {
		norm := normalizeErr(err)
		if norm == nil {
			norm = ErrClosed
		}
		c.logf("文件传输连接断开：%v", norm)
		if norm != ErrTimeout && norm != ErrProtocol {
			norm = ErrConnLost
		}
		c.closeErr.Store(norm)
		_ = c.conn.Close()
		close(c.done)
		c.abortAll(norm)
		if c.opts.OnClose != nil {
			c.opts.OnClose(norm)
		}
	})
}

// Close ends the session without calling OnClose.
func (c *FileClient) Close() {
	c.closeOne.Do(func() {
		c.closeErr.Store(ErrClosed)
		close(c.done)
		c.abortAll(ErrClosed)
		go func() {
			sent := make(chan struct{})
			go func() {
				_ = c.conn.WriteMsg(MsgDisconnect, nil)
				close(sent)
			}()
			select {
			case <-sent:
			case <-time.After(time.Second):
			}
			_ = c.conn.Close()
		}()
	})
}

func (c *FileClient) abortAll(err error) {
	c.mu.Lock()
	recvs := c.recvs
	sends := c.sends
	c.recvs = map[uint32]*clientRecv{}
	c.sends = map[uint32]*sendWindow{}
	c.mu.Unlock()
	for _, rx := range recvs {
		rx.mu.Lock()
		if !rx.finished {
			rx.finished = true
			if rx.pw != nil {
				rx.pw.abort()
			}
			rx.result <- err
		}
		rx.mu.Unlock()
	}
	for _, w := range sends {
		w.stop()
	}
}

func (c *FileClient) newID() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	if c.nextID == 0 {
		c.nextID = 1
	}
	return c.nextID
}

func (c *FileClient) send(r fileReq) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := c.conn.WriteMsg(MsgFileReq, b); err != nil {
		c.fail(err)
		return c.err()
	}
	return nil
}

func (c *FileClient) sendCancel(id uint32) {
	go func() { _ = c.send(fileReq{ID: id, Op: "cancel"}) }()
}

func (c *FileClient) register(id uint32) chan fileResp {
	ch := make(chan fileResp, 4)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	return ch
}

func (c *FileClient) unregister(id uint32) {
	c.mu.Lock()
	delete(c.pending, id)
	delete(c.sends, id)
	delete(c.recvs, id)
	c.mu.Unlock()
}

func (c *FileClient) wait(ctx context.Context, ch chan fileResp, timeout time.Duration) (fileResp, error) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case r := <-ch:
		return r, nil
	case <-c.done:
		return fileResp{}, c.err()
	case <-ctx.Done():
		return fileResp{}, errFileCancelled
	case <-t.C:
		return fileResp{}, errors.New("等待对方响应超时")
	}
}

func (c *FileClient) call(r fileReq, timeout time.Duration) (fileResp, error) {
	r.ID = c.newID()
	ch := c.register(r.ID)
	defer c.unregister(r.ID)
	if err := c.send(r); err != nil {
		return fileResp{}, err
	}
	resp, err := c.wait(context.Background(), ch, timeout)
	if err != nil {
		return resp, err
	}
	if resp.Err != "" {
		return resp, errors.New(resp.Err)
	}
	return resp, nil
}

// List lists a remote folder; "" lists the drives.
func (c *FileClient) List(path string) ([]FileEntry, error) {
	r, err := c.call(fileReq{Op: "list", Path: path}, 60*time.Second)
	return r.Entries, err
}

// Walk lists a remote folder recursively (names relative to it, with the
// host's separator).
func (c *FileClient) Walk(path string) ([]FileEntry, error) {
	r, err := c.call(fileReq{Op: "walk", Path: path}, 5*time.Minute)
	return r.Entries, err
}

// Mkdir creates a remote folder (and its parents).
func (c *FileClient) Mkdir(path string) error {
	_, err := c.call(fileReq{Op: "mkdir", Path: path}, 30*time.Second)
	return err
}

// Delete removes a remote file or a whole folder.
func (c *FileClient) Delete(path string) error {
	_, err := c.call(fileReq{Op: "delete", Path: path}, 10*time.Minute)
	return err
}

// Rename renames (moves) a remote item; both paths are full paths.
func (c *FileClient) Rename(from, to string) error {
	_, err := c.call(fileReq{Op: "rename", Path: from, Path2: to}, 30*time.Second)
	return err
}

// Upload sends the local file to the remote path. progress gets the number
// of bytes of the file that are on the remote side (a resume starts above
// zero). With ConflictAsk an existing remote file returns *ConflictError.
func (c *FileClient) Upload(ctx context.Context, local, remote, mode string, progress func(done int64)) error {
	f, err := os.Open(local)
	if err != nil {
		return fmt.Errorf("打开本机文件失败：%s", FileErrText(err))
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.IsDir() {
		return errors.New("这是文件夹，不是文件")
	}
	size, mtime := st.Size(), st.ModTime().UnixNano()

	id := c.newID()
	ch := c.register(id)
	w := newSendWindow(0)
	c.mu.Lock()
	c.sends[id] = w
	c.mu.Unlock()
	defer c.unregister(id)

	if err := c.send(fileReq{ID: id, Op: "put", Path: remote, Size: size, MTime: mtime, Mode: mode}); err != nil {
		return err
	}
	resp, err := c.wait(ctx, ch, 60*time.Second)
	if err != nil {
		if errors.Is(err, errFileCancelled) {
			c.sendCancel(id)
		}
		return err
	}
	if resp.Conflict {
		return &ConflictError{Size: resp.ExistSize, MTime: resp.ExistMTime, CanResume: resp.ExistSize < size}
	}
	if resp.Err != "" {
		return errors.New(resp.Err)
	}
	w.ack(resp.Offset)
	if progress != nil {
		progress(resp.Offset)
	}

	// Everything the host says from now on (an error, or the final "done"
	// after the rename) is collected here; an error stops the stream.
	final := make(chan error, 1)
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case r := <-ch:
			if r.Err != "" {
				w.stop()
				final <- errors.New(r.Err)
				return
			}
			final <- nil
		case <-ctx.Done():
			w.stop()
			c.sendCancel(id)
			final <- errFileCancelled
		case <-c.done:
			final <- c.err()
		case <-stopWatch:
		}
	}()

	_, err = streamFile(f, resp.Offset, size, w, c.done, func(off int64, b []byte) error {
		if werr := c.conn.WriteMsg(MsgFileData, encodeFileData(id, off, b)); werr != nil {
			c.fail(werr)
			return ErrClosed
		}
		return nil
	}, progress)
	if err != nil {
		if errors.Is(err, errFileCancelled) {
			select {
			case ferr := <-final:
				if ferr != nil {
					return ferr
				}
			case <-time.After(time.Second):
			}
			return errFileCancelled
		}
		if errors.Is(err, ErrClosed) {
			return c.err()
		}
		return err
	}
	select {
	case ferr := <-final:
		return ferr
	case <-time.After(2 * time.Minute):
		return errors.New("等待对方保存文件超时")
	}
}

// Download fetches the remote file (whose size and mtime come from a
// listing) into local, resuming a matching part file. With ConflictAsk an
// existing local file returns *ConflictError.
func (c *FileClient) Download(ctx context.Context, remote string, size, mtime int64, local, mode string, progress func(done int64)) error {
	if st, err := os.Stat(local); err == nil {
		if st.IsDir() {
			return errors.New("本机已有同名文件夹")
		}
		switch mode {
		case ConflictOverwrite:
		case ConflictResume:
			if err := AdoptExisting(local, size, mtime); err != nil {
				return err
			}
		default:
			return &ConflictError{Size: st.Size(), MTime: st.ModTime().UnixNano(), CanResume: st.Size() < size}
		}
	}
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		return fmt.Errorf("创建本机文件夹失败：%s", FileErrText(err))
	}
	off := ProbePart(local, size, mtime)
	id := c.newID()
	rx := &clientRecv{dest: local, result: make(chan error, 1), progress: progress}
	c.mu.Lock()
	c.recvs[id] = rx
	c.mu.Unlock()
	defer c.unregister(id)
	if err := c.send(fileReq{ID: id, Op: "get", Path: remote, Offset: off, Size: size, MTime: mtime}); err != nil {
		return err
	}
	select {
	case err := <-rx.result:
		return err
	case <-ctx.Done():
		c.sendCancel(id)
		c.mu.Lock()
		delete(c.recvs, id)
		c.mu.Unlock()
		rx.mu.Lock()
		if !rx.finished {
			rx.finished = true
			if rx.pw != nil {
				rx.pw.abort()
			}
		}
		rx.mu.Unlock()
		return errFileCancelled
	case <-c.done:
		select {
		case err := <-rx.result:
			if err != nil {
				return err
			}
			return nil
		default:
		}
		return c.err()
	}
}

// IsCancelled reports whether err is a user cancellation.
func IsCancelled(err error) bool { return errors.Is(err, errFileCancelled) }

// JoinPath appends name to dir using sep; dir "" is the drive list, so the
// name (a drive root) is the path itself.
func JoinPath(dir, name, sep string) string {
	if dir == "" {
		return name
	}
	if strings.HasSuffix(dir, sep) {
		return dir + name
	}
	return dir + sep + name
}

// ParentPath returns the folder above p; above a drive root is "" (the
// drive list).
func ParentPath(p, sep string) string {
	if p == "" {
		return ""
	}
	t := strings.TrimRight(p, sep)
	if t == "" {
		return ""
	}
	i := strings.LastIndex(t, sep)
	if i < 0 {
		return ""
	}
	if i == 0 {
		return sep
	}
	parent := t[:i]
	if sep == "\\" && len(parent) == 2 && parent[1] == ':' {
		return parent + sep
	}
	return parent
}

// SplitRel splits a relative path that uses sep into its parts.
func SplitRel(rel, sep string) []string {
	var out []string
	for _, p := range strings.Split(rel, sep) {
		if p != "" && p != "." && p != ".." {
			out = append(out, p)
		}
	}
	return out
}
