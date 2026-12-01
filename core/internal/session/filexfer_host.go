package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// maxFileSessions bounds concurrent file transfer connections per host.
// They do not count against the single remote desktop viewer.
const maxFileSessions = 4

// FormatSize renders a byte count like "12.3 MB".
func FormatSize(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	case n < 1<<30:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	}
}

// fileServer answers one file client. It only needs the encrypted
// connection, so it can serve a dedicated file session (serveFiles) or, in a
// later version, be fed from a remote desktop session's read loop.
type fileServer struct {
	conn    *Conn
	logf    func(format string, args ...interface{})
	remote  string
	allowed func() bool
	done    chan struct{}

	mu   sync.Mutex
	puts map[uint32]*hostPut
	gets map[uint32]*sendWindow
}

type hostPut struct {
	pw    *partWriter
	start int64
	began time.Time
}

func newFileServer(conn *Conn, remote string, allowed func() bool, logf func(string, ...interface{})) *fileServer {
	if logf == nil {
		logf = func(string, ...interface{}) {}
	}
	if allowed == nil {
		allowed = func() bool { return true }
	}
	return &fileServer{
		conn: conn, logf: logf, remote: remote, allowed: allowed,
		done: make(chan struct{}),
		puts: map[uint32]*hostPut{},
		gets: map[uint32]*sendWindow{},
	}
}

func (s *fileServer) reply(r fileResp) {
	b, err := json.Marshal(r)
	if err != nil {
		return
	}
	_ = s.conn.WriteMsg(MsgFileResp, b)
}

func (s *fileServer) fail(id uint32, op string, err error) {
	s.reply(fileResp{ID: id, Op: op, Err: FileErrText(err)})
}

func (s *fileServer) hello() {
	home, _ := os.UserHomeDir()
	s.reply(fileResp{ID: 0, Op: "hello", OK: true, Sep: PathSep, Home: home, OS: runtime.GOOS, Version: 1})
}

// run reads the client's messages until the connection ends.
func (s *fileServer) run() {
	defer s.close()
	for {
		typ, payload, err := s.conn.ReadMsg()
		if err != nil {
			if isUnexpectedClose(err) {
				s.logf("文件传输 %s：读取失败：%v", s.remote, err)
			}
			return
		}
		if !s.handle(typ, payload) {
			return
		}
	}
}

// handle processes one message; false ends the session.
func (s *fileServer) handle(typ byte, payload []byte) (keep bool) {
	defer func() {
		if r := recover(); r != nil {
			s.logf("文件传输 %s：内部错误：%v\n%s", s.remote, r, debug.Stack())
			keep = true
		}
	}()
	switch typ {
	case MsgPing:
		_ = s.conn.WriteMsg(MsgPong, payload)
	case MsgDisconnect:
		return false
	case MsgFileReq:
		var r fileReq
		if err := json.Unmarshal(payload, &r); err != nil {
			return true
		}
		s.request(r)
	case MsgFileData:
		id, off, data, ok := decodeFileData(payload)
		if ok {
			s.data(id, off, data)
		}
	case MsgFileAck:
		id, n, ok := decodeFileAck(payload)
		if ok {
			s.mu.Lock()
			w := s.gets[id]
			s.mu.Unlock()
			if w != nil {
				w.ack(n)
			}
		}
	}
	return true
}

func (s *fileServer) close() {
	select {
	case <-s.done:
		return
	default:
	}
	close(s.done)
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, p := range s.puts {
		p.pw.abort()
		s.logf("文件传输 %s：上传 %s 中断，已收到 %s（保留 .mxpyrd.part，可续传）", s.remote, p.pw.dest, FormatSize(p.pw.off))
		delete(s.puts, id)
	}
	for id, w := range s.gets {
		w.stop()
		delete(s.gets, id)
	}
}

func (s *fileServer) request(r fileReq) {
	if r.Op == "cancel" {
		s.cancel(r.ID)
		return
	}
	if !s.allowed() {
		s.reply(fileResp{ID: r.ID, Op: r.Op, Err: "对方设置为不允许控制，文件传输被拒绝"})
		return
	}
	switch r.Op {
	case "list":
		go func() {
			es, err := ListDir(r.Path)
			if err != nil {
				s.fail(r.ID, r.Op, err)
				return
			}
			s.reply(fileResp{ID: r.ID, Op: r.Op, OK: true, Entries: es})
		}()
	case "walk":
		go func() {
			es, err := WalkDir(r.Path)
			if err != nil {
				s.fail(r.ID, r.Op, err)
				return
			}
			s.reply(fileResp{ID: r.ID, Op: r.Op, OK: true, Entries: es})
		}()
	case "mkdir":
		p, err := cleanAbs(r.Path)
		if err == nil {
			err = os.MkdirAll(p, 0o755)
		}
		if err != nil {
			s.fail(r.ID, r.Op, err)
			return
		}
		s.logf("文件传输 %s：新建文件夹 %s", s.remote, p)
		s.reply(fileResp{ID: r.ID, Op: r.Op, OK: true})
	case "delete":
		go func() {
			p, err := cleanAbs(r.Path)
			if err == nil && isVolumeRoot(p) {
				err = errors.New("不能删除整个磁盘")
			}
			if err == nil {
				_, err = os.Lstat(p)
			}
			if err == nil {
				err = os.RemoveAll(p)
			}
			if err != nil {
				s.fail(r.ID, r.Op, err)
				return
			}
			_ = os.Remove(p + metaSuffix)
			s.logf("文件传输 %s：删除 %s", s.remote, p)
			s.reply(fileResp{ID: r.ID, Op: r.Op, OK: true})
		}()
	case "rename":
		p, err := cleanAbs(r.Path)
		var p2 string
		if err == nil {
			p2, err = cleanAbs(r.Path2)
		}
		if err == nil && !strings.EqualFold(p, p2) {
			if _, serr := os.Lstat(p2); serr == nil {
				err = os.ErrExist
			}
		}
		if err == nil {
			err = os.Rename(p, p2)
		}
		if err != nil {
			s.fail(r.ID, r.Op, err)
			return
		}
		s.logf("文件传输 %s：重命名 %s → %s", s.remote, p, filepath.Base(p2))
		s.reply(fileResp{ID: r.ID, Op: r.Op, OK: true})
	case "put":
		s.put(r)
	case "get":
		s.get(r)
	default:
		s.reply(fileResp{ID: r.ID, Op: r.Op, Err: "对方不支持该操作：" + r.Op})
	}
}

func (s *fileServer) cancel(id uint32) {
	s.mu.Lock()
	p := s.puts[id]
	delete(s.puts, id)
	w := s.gets[id]
	delete(s.gets, id)
	s.mu.Unlock()
	if p != nil {
		p.pw.abort()
		s.logf("文件传输 %s：上传 %s 已取消，已收到 %s（保留 .mxpyrd.part，可续传）", s.remote, p.pw.dest, FormatSize(p.pw.off))
	}
	if w != nil {
		w.stop()
	}
}

// put starts receiving an upload. It runs on the read loop so the data that
// follows always finds the transfer registered.
func (s *fileServer) put(r fileReq) {
	dest, err := cleanAbs(r.Path)
	if err != nil {
		s.fail(r.ID, r.Op, err)
		return
	}
	if r.Size < 0 {
		s.fail(r.ID, r.Op, errors.New("文件大小无效"))
		return
	}
	if st, serr := os.Stat(dest); serr == nil {
		if st.IsDir() {
			s.fail(r.ID, r.Op, errors.New("目标位置已有同名文件夹"))
			return
		}
		switch r.Mode {
		case ConflictOverwrite:
		case ConflictResume:
			if err := AdoptExisting(dest, r.Size, r.MTime); err != nil {
				s.fail(r.ID, r.Op, err)
				return
			}
		default:
			s.reply(fileResp{ID: r.ID, Op: r.Op, Conflict: true, ExistSize: st.Size(), ExistMTime: st.ModTime().UnixNano()})
			return
		}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		s.fail(r.ID, r.Op, err)
		return
	}
	pw, err := openPart(dest, r.Size, r.MTime)
	if err != nil {
		s.fail(r.ID, r.Op, err)
		return
	}
	if pw.off > 0 {
		s.logf("文件传输 %s：续传 %s，从 %s 处继续", s.remote, dest, FormatSize(pw.off))
	}
	s.mu.Lock()
	if old := s.puts[r.ID]; old != nil {
		old.pw.abort()
	}
	s.puts[r.ID] = &hostPut{pw: pw, start: pw.off, began: time.Now()}
	s.mu.Unlock()
	s.reply(fileResp{ID: r.ID, Op: r.Op, OK: true, Offset: pw.off, Size: r.Size, MTime: r.MTime})
	if pw.complete() {
		s.finishPut(r.ID)
	}
}

func (s *fileServer) data(id uint32, off int64, b []byte) {
	s.mu.Lock()
	p := s.puts[id]
	s.mu.Unlock()
	if p == nil {
		return // cancelled; late chunks are dropped
	}
	if err := p.pw.write(off, b); err != nil {
		s.mu.Lock()
		delete(s.puts, id)
		s.mu.Unlock()
		p.pw.abort()
		s.logf("文件传输 %s：写入 %s 失败：%s", s.remote, p.pw.dest, FileErrText(err))
		s.fail(id, "put", err)
		return
	}
	_ = s.conn.WriteMsg(MsgFileAck, encodeFileAck(id, p.pw.off))
	if p.pw.complete() {
		s.finishPut(id)
	}
}

func (s *fileServer) finishPut(id uint32) {
	s.mu.Lock()
	p := s.puts[id]
	delete(s.puts, id)
	s.mu.Unlock()
	if p == nil {
		return
	}
	if err := p.pw.finish(); err != nil {
		s.logf("文件传输 %s：保存 %s 失败：%s", s.remote, p.pw.dest, FileErrText(err))
		s.fail(id, "put", err)
		return
	}
	extra := ""
	if p.start > 0 {
		extra = fmt.Sprintf("，续传 %s", FormatSize(p.pw.size-p.start))
	}
	s.logf("文件传输 %s：收到上传 %s（%s%s，%s）", s.remote, p.pw.dest, FormatSize(p.pw.size), extra, time.Since(p.began).Round(time.Millisecond))
	s.reply(fileResp{ID: id, Op: "put", OK: true, Done: true, Size: p.pw.size})
}

// get streams a file to the client from the requested offset. An offset is
// only honoured when the file still has the size and mtime the client's
// part file belongs to; otherwise it starts at zero.
func (s *fileServer) get(r fileReq) {
	p, err := cleanAbs(r.Path)
	if err != nil {
		s.fail(r.ID, r.Op, err)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		s.fail(r.ID, r.Op, err)
		return
	}
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		_ = f.Close()
		if err == nil {
			err = errors.New("这是文件夹，不是文件")
		}
		s.fail(r.ID, r.Op, err)
		return
	}
	size, mtime := st.Size(), st.ModTime().UnixNano()
	off := r.Offset
	if off < 0 || off > size || size != r.Size || mtime != r.MTime {
		off = 0
	}
	w := newSendWindow(off)
	s.mu.Lock()
	if old := s.gets[r.ID]; old != nil {
		old.stop()
	}
	s.gets[r.ID] = w
	s.mu.Unlock()
	s.reply(fileResp{ID: r.ID, Op: r.Op, OK: true, Offset: off, Size: size, MTime: mtime})
	if off > 0 {
		s.logf("文件传输 %s：续传下载 %s，从 %s 处继续", s.remote, p, FormatSize(off))
	}
	go func() {
		defer f.Close()
		began := time.Now()
		sent, err := streamFile(f, off, size, w, s.done, func(o int64, b []byte) error {
			return s.conn.WriteMsg(MsgFileData, encodeFileData(r.ID, o, b))
		}, nil)
		if err == nil {
			err = w.waitAll(size, s.done)
		}
		s.mu.Lock()
		if s.gets[r.ID] == w {
			delete(s.gets, r.ID)
		}
		s.mu.Unlock()
		switch {
		case err == nil:
			s.logf("文件传输 %s：已发送 %s（%s，%s）", s.remote, p, FormatSize(size), time.Since(began).Round(time.Millisecond))
			s.reply(fileResp{ID: r.ID, Op: "get", OK: true, Done: true, Size: size})
		case errors.Is(err, errFileCancelled):
			s.logf("文件传输 %s：下载 %s 已取消（已发送 %s）", s.remote, p, FormatSize(sent))
		case errors.Is(err, ErrClosed):
			s.logf("文件传输 %s：下载 %s 中断（已发送 %s）", s.remote, p, FormatSize(sent))
		default:
			s.logf("文件传输 %s：发送 %s 失败：%v", s.remote, p, err)
			s.reply(fileResp{ID: r.ID, Op: "get", Err: err.Error()})
		}
	}()
}

// serveFiles runs a file-transfer-only session: no capture, no input.
func (h *Host) serveFiles(sc *Conn, remote string) {
	defer sc.Close()
	if !h.allow.Load() {
		h.logf("%s 请求文件传输：本机设置为不允许控制，已拒绝", remote)
		b, _ := json.Marshal(fileResp{ID: 0, Op: "hello", Err: "对方设置为不允许控制，文件传输被拒绝"})
		_ = sc.WriteMsg(MsgFileResp, b)
		time.Sleep(300 * time.Millisecond)
		return
	}
	h.mu.Lock()
	if h.files == nil {
		h.files = map[*Conn]struct{}{}
	}
	h.files[sc] = struct{}{}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.files, sc)
		h.mu.Unlock()
	}()

	h.logf("客户端 %s 已登录：文件传输（不传画面、不接受键鼠）", remote)
	fs := newFileServer(sc, remote, h.allow.Load, h.logf)
	fs.hello()
	fs.run()
	h.logf("文件传输 %s 已断开", remote)
}

func (h *Host) fileCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.files)
}
