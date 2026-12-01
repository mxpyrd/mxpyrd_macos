package session

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// File transfer (v1.17.0).
//
// A file session is opened with fileMagic instead of protocolMagic: the same
// password handshake and AES-256-GCM channel, but the host starts no screen
// capture and accepts no input on it. Control messages are JSON
// (MsgFileReq / MsgFileResp, matched by request id); file data travels in
// binary MsgFileData chunks that the receiver acknowledges with MsgFileAck,
// so the sender never has more than fileWindow bytes in flight.
//
// The receiving side always writes to "<name>.mxpyrd.part" next to the target
// and keeps the source's size and modification time in "<name>.mxpyrd.meta".
// When a transfer of the same source (same size and mtime) starts again, the
// receiver reports the length of the part file as the offset and the sender
// continues from there; on completion the part file gets the source's mtime
// and is renamed to the final name. The handlers do not depend on the
// remote desktop session, so they can be mounted on one later.
const (
	// Viewer -> host: one JSON fileReq.
	MsgFileReq byte = 0x40
	// Host -> viewer: one JSON fileResp. Id 0 with op "hello" opens the
	// session.
	MsgFileResp byte = 0x41
	// Either way: file data, see encodeFileData.
	MsgFileData byte = 0x42
	// Either way: bytes of a transfer written so far, see encodeFileAck.
	MsgFileAck byte = 0x43
)

const (
	fileChunk  = 128 << 10
	fileWindow = 32 * fileChunk // 4 MB unacknowledged at most
	// fileWalkLimit caps a recursive listing so its reply stays far below
	// maxMessageSize.
	fileWalkLimit = 20000
	partSuffix    = ".mxpyrd.part"
	metaSuffix    = ".mxpyrd.meta"
	// fileAckTimeout fails a transfer whose receiver stopped acknowledging.
	fileAckTimeout = 30 * time.Second
)

// Conflict handling for a file that already exists at the destination.
const (
	ConflictAsk       = ""          // report ErrFileExists
	ConflictOverwrite = "overwrite" // replace it
	ConflictResume    = "resume"    // treat it as a partial copy and append
)

// FileEntry is one item of a directory listing. Name is relative to the
// listed directory (for a recursive walk it may contain the host's
// separator). MTime is in Unix nanoseconds.
type FileEntry struct {
	Name  string `json:"n"`
	Dir   bool   `json:"d,omitempty"`
	Size  int64  `json:"s,omitempty"`
	MTime int64  `json:"t,omitempty"`
	// Drive marks a volume root in the top level listing (path "").
	Drive bool `json:"v,omitempty"`
}

type fileReq struct {
	ID     uint32 `json:"id"`
	Op     string `json:"op"`
	Path   string `json:"p,omitempty"`
	Path2  string `json:"p2,omitempty"`
	Size   int64  `json:"s,omitempty"`
	MTime  int64  `json:"t,omitempty"`
	Offset int64  `json:"o,omitempty"`
	Mode   string `json:"m,omitempty"`
}

type fileResp struct {
	ID      uint32      `json:"id"`
	Op      string      `json:"op,omitempty"`
	OK      bool        `json:"ok,omitempty"`
	Err     string      `json:"err,omitempty"`
	Entries []FileEntry `json:"e,omitempty"`
	Offset  int64       `json:"o,omitempty"`
	Size    int64       `json:"s,omitempty"`
	MTime   int64       `json:"t,omitempty"`
	Done    bool        `json:"done,omitempty"`

	// Conflict: the target exists (ConflictAsk); its size and mtime.
	Conflict   bool  `json:"c,omitempty"`
	ExistSize  int64 `json:"es,omitempty"`
	ExistMTime int64 `json:"et,omitempty"`

	// Hello only.
	Sep     string `json:"sep,omitempty"`
	Home    string `json:"home,omitempty"`
	OS      string `json:"os,omitempty"`
	Version int    `json:"v,omitempty"`
}

func encodeFileData(id uint32, off int64, data []byte) []byte {
	buf := make([]byte, 12+len(data))
	binary.BigEndian.PutUint32(buf[0:], id)
	binary.BigEndian.PutUint64(buf[4:], uint64(off))
	copy(buf[12:], data)
	return buf
}

func decodeFileData(p []byte) (uint32, int64, []byte, bool) {
	if len(p) < 12 {
		return 0, 0, nil, false
	}
	return binary.BigEndian.Uint32(p), int64(binary.BigEndian.Uint64(p[4:])), p[12:], true
}

func encodeFileAck(id uint32, n int64) []byte {
	buf := make([]byte, 12)
	binary.BigEndian.PutUint32(buf[0:], id)
	binary.BigEndian.PutUint64(buf[4:], uint64(n))
	return buf
}

func decodeFileAck(p []byte) (uint32, int64, bool) {
	if len(p) < 12 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint32(p), int64(binary.BigEndian.Uint64(p[4:])), true
}

// FileErrText turns a file system error into a short Chinese message.
func FileErrText(err error) string {
	if err == nil {
		return ""
	}
	var pe *fs.PathError
	var le *os.LinkError
	inner := err
	if errors.As(err, &pe) {
		inner = pe.Err
	} else if errors.As(err, &le) {
		inner = le.Err
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "文件或文件夹不存在"
	case errors.Is(err, fs.ErrPermission):
		return "拒绝访问（没有权限）"
	case errors.Is(err, fs.ErrExist):
		return "已存在同名文件或文件夹"
	}
	if errno, ok := inner.(syscall.Errno); ok {
		switch errno {
		case 32, 33: // ERROR_SHARING_VIOLATION, ERROR_LOCK_VIOLATION
			return "文件正被其他程序占用"
		case 112: // ERROR_DISK_FULL
			return "磁盘空间不足"
		case 21: // ERROR_NOT_READY
			return "设备未就绪"
		case 145: // ERROR_DIR_NOT_EMPTY
			return "文件夹不为空"
		}
	}
	return inner.Error()
}

// cleanAbs validates a path sent by the peer: it must be absolute.
func cleanAbs(p string) (string, error) {
	if p == "" || strings.ContainsRune(p, 0) {
		return "", errors.New("路径无效")
	}
	c := filepath.Clean(p)
	if !filepath.IsAbs(c) {
		return "", fmt.Errorf("路径无效：%s", p)
	}
	return c, nil
}

// isVolumeRoot reports whether p is "C:\" or "/".
func isVolumeRoot(p string) bool {
	return filepath.Dir(p) == p
}

// ListDir lists one directory, folders first, then by name. The empty path
// lists the volume roots (drives on Windows, "/" elsewhere).
func ListDir(path string) ([]FileEntry, error) {
	if path == "" {
		return listRoots(), nil
	}
	p, err := cleanAbs(path)
	if err != nil {
		return nil, err
	}
	des, err := os.ReadDir(p)
	if err != nil && len(des) == 0 {
		return nil, err
	}
	out := make([]FileEntry, 0, len(des))
	for _, de := range des {
		name := de.Name()
		if strings.HasSuffix(name, metaSuffix) {
			continue
		}
		e := FileEntry{Name: name, Dir: de.IsDir()}
		if info, err := de.Info(); err == nil {
			e.MTime = info.ModTime().UnixNano()
			if !e.Dir {
				e.Size = info.Size()
			}
		}
		out = append(out, e)
	}
	SortEntries(out)
	return out, nil
}

// SortEntries orders folders first, then names case-insensitively.
func SortEntries(es []FileEntry) {
	sort.SliceStable(es, func(i, j int) bool {
		if es[i].Dir != es[j].Dir {
			return es[i].Dir
		}
		return strings.ToLower(es[i].Name) < strings.ToLower(es[j].Name)
	})
}

// WalkDir lists every file and folder below root, with names relative to
// root using the local separator. Folders come before their contents.
// Unreadable subfolders are skipped.
func WalkDir(root string) ([]FileEntry, error) {
	p, err := cleanAbs(root)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, errors.New("不是文件夹")
	}
	var out []FileEntry
	err = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == p {
				return err
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if path == p {
			return nil
		}
		if strings.HasSuffix(path, metaSuffix) || strings.HasSuffix(path, partSuffix) {
			return nil
		}
		if len(out) >= fileWalkLimit {
			return fmt.Errorf("文件夹内项目超过 %d 个，请分批传输", fileWalkLimit)
		}
		rel, rerr := filepath.Rel(p, path)
		if rerr != nil {
			return nil
		}
		e := FileEntry{Name: rel, Dir: d.IsDir()}
		if info, ierr := d.Info(); ierr == nil {
			e.MTime = info.ModTime().UnixNano()
			if !e.Dir {
				e.Size = info.Size()
			}
		}
		out = append(out, e)
		return nil
	})
	return out, err
}

// partMeta is the sidecar of a part file: the source it belongs to.
type partMeta struct {
	Size  int64 `json:"size"`
	MTime int64 `json:"mtime"`
}

func readMeta(path string) (partMeta, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return partMeta{}, false
	}
	var m partMeta
	if json.Unmarshal(b, &m) != nil {
		return partMeta{}, false
	}
	return m, true
}

func writeMeta(path string, m partMeta) error {
	b, _ := json.Marshal(m)
	return os.WriteFile(path, b, 0o644)
}

// ProbePart returns how much of a source with this size and mtime is
// already in dest's part file, without touching anything.
func ProbePart(dest string, size, mtime int64) int64 {
	m, ok := readMeta(dest + metaSuffix)
	if !ok || m.Size != size || m.MTime != mtime {
		return 0
	}
	st, err := os.Stat(dest + partSuffix)
	if err != nil || st.IsDir() || st.Size() > size {
		return 0
	}
	return st.Size()
}

// AdoptExisting turns an existing, shorter dest into the part file of the
// source described by size and mtime, so the transfer appends to it
// (ConflictResume).
func AdoptExisting(dest string, size, mtime int64) error {
	st, err := os.Stat(dest)
	if err != nil {
		return err
	}
	if st.IsDir() || st.Size() >= size {
		return errors.New("目标文件不比源文件小，无法续传")
	}
	_ = os.Remove(dest + partSuffix)
	if err := os.Rename(dest, dest+partSuffix); err != nil {
		return err
	}
	return writeMeta(dest+metaSuffix, partMeta{Size: size, MTime: mtime})
}

// partWriter receives one file into its part file.
type partWriter struct {
	dest  string
	f     *os.File
	size  int64
	mtime int64
	off   int64
}

// openPart opens (or resumes) dest's part file for a source of this size
// and mtime. The returned offset is where the sender has to continue.
func openPart(dest string, size, mtime int64) (*partWriter, error) {
	if st, err := os.Stat(dest); err == nil && st.IsDir() {
		return nil, errors.New("目标位置已有同名文件夹")
	}
	off := ProbePart(dest, size, mtime)
	flags := os.O_WRONLY | os.O_CREATE
	if off == 0 {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(dest+partSuffix, flags, 0o644)
	if err != nil {
		return nil, err
	}
	if off == 0 {
		if err := writeMeta(dest+metaSuffix, partMeta{Size: size, MTime: mtime}); err != nil {
			_ = f.Close()
			return nil, err
		}
	} else if err := f.Truncate(off); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &partWriter{dest: dest, f: f, size: size, mtime: mtime, off: off}, nil
}

// restart drops what was received and starts again at zero.
func (p *partWriter) restart() error {
	if err := p.f.Truncate(0); err != nil {
		return err
	}
	p.off = 0
	return writeMeta(p.dest+metaSuffix, partMeta{Size: p.size, MTime: p.mtime})
}

func (p *partWriter) write(off int64, b []byte) error {
	if off != p.off {
		return fmt.Errorf("数据偏移不连续（%d，应为 %d）", off, p.off)
	}
	if p.off+int64(len(b)) > p.size {
		return errors.New("收到的数据超过文件大小")
	}
	if _, err := p.f.WriteAt(b, off); err != nil {
		return err
	}
	p.off += int64(len(b))
	return nil
}

func (p *partWriter) complete() bool { return p.off == p.size }

// finish closes the part file, gives it the source's mtime and renames it
// to the final name, replacing an existing file.
func (p *partWriter) finish() error {
	if err := p.f.Close(); err != nil {
		return err
	}
	mt := time.Unix(0, p.mtime)
	_ = os.Chtimes(p.dest+partSuffix, mt, mt)
	if st, err := os.Lstat(p.dest); err == nil && !st.IsDir() {
		if err := os.Remove(p.dest); err != nil {
			return err
		}
	}
	if err := os.Rename(p.dest+partSuffix, p.dest); err != nil {
		return err
	}
	_ = os.Remove(p.dest + metaSuffix)
	return nil
}

// abort closes the part file and keeps it (and its sidecar) for a resume.
func (p *partWriter) abort() {
	_ = p.f.Close()
}

// sendWindow is the sender side of the flow control: how many bytes the
// receiver confirmed.
type sendWindow struct {
	mu     sync.Mutex
	acked  int64
	notify chan struct{}
	cancel chan struct{}
	once   sync.Once
}

func newSendWindow(start int64) *sendWindow {
	return &sendWindow{acked: start, notify: make(chan struct{}, 1), cancel: make(chan struct{})}
}

func (w *sendWindow) ack(n int64) {
	w.mu.Lock()
	if n > w.acked {
		w.acked = n
	}
	w.mu.Unlock()
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

func (w *sendWindow) stop() { w.once.Do(func() { close(w.cancel) }) }

func (w *sendWindow) stopped() bool {
	select {
	case <-w.cancel:
		return true
	default:
		return false
	}
}

// wait blocks until fewer than fileWindow bytes beyond the acknowledged
// ones are outstanding at sent. It returns an error when the transfer is
// cancelled, the session ends or the receiver stops acknowledging.
func (w *sendWindow) wait(sent int64, done <-chan struct{}) error {
	timer := time.NewTimer(fileAckTimeout)
	defer timer.Stop()
	for {
		w.mu.Lock()
		acked := w.acked
		w.mu.Unlock()
		if sent-acked < fileWindow {
			return nil
		}
		select {
		case <-w.notify:
			if !timer.Stop() {
				<-timer.C
			}
			timer.Reset(fileAckTimeout)
		case <-w.cancel:
			return errFileCancelled
		case <-done:
			return ErrClosed
		case <-timer.C:
			return errors.New("对方长时间没有确认收到数据")
		}
	}
}

// waitAll waits until everything up to total is acknowledged.
func (w *sendWindow) waitAll(total int64, done <-chan struct{}) error {
	timer := time.NewTimer(fileAckTimeout)
	defer timer.Stop()
	for {
		w.mu.Lock()
		acked := w.acked
		w.mu.Unlock()
		if acked >= total {
			return nil
		}
		select {
		case <-w.notify:
		case <-w.cancel:
			return errFileCancelled
		case <-done:
			return ErrClosed
		case <-timer.C:
			return errors.New("对方长时间没有确认收到数据")
		}
	}
}

var errFileCancelled = errors.New("已取消")

// streamFile sends f from off to its end in chunks, honouring the window.
// It returns the number of bytes sent in total (off included).
func streamFile(f *os.File, off, size int64, w *sendWindow, done <-chan struct{}, send func(off int64, b []byte) error, progress func(n int64)) (int64, error) {
	buf := make([]byte, fileChunk)
	for off < size {
		if err := w.wait(off, done); err != nil {
			return off, err
		}
		n := int64(len(buf))
		if size-off < n {
			n = size - off
		}
		m, err := f.ReadAt(buf[:n], off)
		if m > 0 {
			if serr := send(off, buf[:m]); serr != nil {
				return off, serr
			}
			off += int64(m)
			if progress != nil {
				progress(off)
			}
		}
		if err != nil && off < size {
			return off, fmt.Errorf("读取文件失败：%s", FileErrText(err))
		}
	}
	return off, nil
}
