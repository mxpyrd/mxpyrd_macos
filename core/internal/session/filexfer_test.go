package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"mxpyrd/internal/transport"
)

// fileTestPair connects a FileClient and a fileServer over net.Pipe with
// the real handshake and encryption.
func fileTestPair(t *testing.T) (*FileClient, *fileServer) {
	t.Helper()
	cliRaw, srvRaw := net.Pipe()
	srvCh := make(chan *fileServer, 1)
	go func() {
		sc, files, err := serverHandshake(srvRaw, "pw-123456", func(bool) bool { return false }, nil)
		if err != nil || !files {
			srvCh <- nil
			return
		}
		fs := newFileServer(sc, "pipe", nil, t.Logf)
		srvCh <- fs
		fs.hello()
		fs.run()
	}()
	c, err := DialFiles(cliRaw, "pw-123456", FileClientOptions{Logf: t.Logf})
	if err != nil {
		t.Fatalf("DialFiles: %v", err)
	}
	fs := <-srvCh
	if fs == nil {
		t.Fatal("server handshake failed")
	}
	t.Cleanup(func() { c.Close() })
	return c, fs
}

func writeRandom(t *testing.T, path string, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	_, _ = rand.Read(b)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
	_ = os.Chtimes(path, old, old)
	return b
}

func sameFile(t *testing.T, a, b string) {
	t.Helper()
	x, err := os.ReadFile(a)
	if err != nil {
		t.Fatal(err)
	}
	y, err := os.ReadFile(b)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(x) != sha256.Sum256(y) {
		t.Fatalf("%s and %s differ (%d / %d bytes)", a, b, len(x), len(y))
	}
}

func noLeftovers(t *testing.T, dest string) {
	t.Helper()
	for _, p := range []string{dest + partSuffix, dest + metaSuffix} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("%s left behind", p)
		}
	}
}

func TestFileDirOps(t *testing.T) {
	c, _ := fileTestPair(t)
	dir := t.TempDir()
	if c.Hello().Sep != PathSep {
		t.Fatalf("sep %q", c.Hello().Sep)
	}
	roots, err := c.List("")
	if err != nil || len(roots) == 0 || !roots[0].Drive {
		t.Fatalf("roots %v %v", roots, err)
	}
	sub := filepath.Join(dir, "a", "b")
	if err := c.Mkdir(sub); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "z.txt"), []byte("hi"), 0o644)
	es, err := c.List(dir)
	if err != nil || len(es) != 2 || es[0].Name != "a" || !es[0].Dir || es[1].Name != "z.txt" || es[1].Size != 2 {
		t.Fatalf("list %+v %v", es, err)
	}
	if err := c.Rename(filepath.Join(dir, "z.txt"), filepath.Join(dir, "y.txt")); err != nil {
		t.Fatal(err)
	}
	if err := c.Rename(filepath.Join(dir, "a"), filepath.Join(dir, "y.txt")); err == nil {
		t.Fatal("rename onto existing should fail")
	}
	if err := c.Delete(filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.List(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("listing a missing folder should fail")
	}
	if _, err := c.List("relative/path"); err == nil {
		t.Fatal("relative path accepted")
	}
	es, _ = c.List(dir)
	if len(es) != 1 || es[0].Name != "y.txt" {
		t.Fatalf("after delete %+v", es)
	}
}

func TestFileUploadDownload(t *testing.T) {
	c, _ := fileTestPair(t)
	src := t.TempDir()
	dst := t.TempDir()
	local := filepath.Join(src, "big.bin")
	writeRandom(t, local, 3*fileChunk+12345)
	remote := filepath.Join(dst, "sub", "big.bin")
	var last int64
	if err := c.Upload(context.Background(), local, remote, ConflictAsk, func(n int64) { atomic.StoreInt64(&last, n) }); err != nil {
		t.Fatalf("upload: %v", err)
	}
	sameFile(t, local, remote)
	noLeftovers(t, remote)
	st1, _ := os.Stat(local)
	st2, _ := os.Stat(remote)
	if !st1.ModTime().Equal(st2.ModTime()) {
		t.Fatalf("mtime not kept: %v vs %v", st1.ModTime(), st2.ModTime())
	}
	if atomic.LoadInt64(&last) != st1.Size() {
		t.Fatalf("progress ended at %d", last)
	}

	// Second upload: conflict, then overwrite.
	err := c.Upload(context.Background(), local, remote, ConflictAsk, nil)
	var ce *ConflictError
	if !errors.As(err, &ce) || ce.Size != st1.Size() || ce.CanResume {
		t.Fatalf("want conflict, got %v", err)
	}
	if err := c.Upload(context.Background(), local, remote, ConflictOverwrite, nil); err != nil {
		t.Fatal(err)
	}
	sameFile(t, local, remote)

	// Download it back.
	back := filepath.Join(src, "back", "big.bin")
	if err := c.Download(context.Background(), remote, st2.Size(), st2.ModTime().UnixNano(), back, ConflictAsk, nil); err != nil {
		t.Fatalf("download: %v", err)
	}
	sameFile(t, local, back)
	noLeftovers(t, back)

	// Empty file both ways.
	empty := filepath.Join(src, "empty.txt")
	_ = os.WriteFile(empty, nil, 0o644)
	if err := c.Upload(context.Background(), empty, filepath.Join(dst, "empty.txt"), ConflictAsk, nil); err != nil {
		t.Fatalf("empty upload: %v", err)
	}
	if err := c.Download(context.Background(), filepath.Join(dst, "empty.txt"), 0, mtimeOf(t, filepath.Join(dst, "empty.txt")), filepath.Join(src, "empty2.txt"), ConflictAsk, nil); err != nil {
		t.Fatalf("empty download: %v", err)
	}
}

func mtimeOf(t *testing.T, p string) int64 {
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.ModTime().UnixNano()
}

func TestFileUploadResumeFromPart(t *testing.T) {
	c, _ := fileTestPair(t)
	src, dst := t.TempDir(), t.TempDir()
	local := filepath.Join(src, "f.bin")
	data := writeRandom(t, local, 5*fileChunk+7)
	st, _ := os.Stat(local)
	remote := filepath.Join(dst, "f.bin")

	// A previous attempt left 2 chunks and the sidecar.
	_ = os.WriteFile(remote+partSuffix, data[:2*fileChunk], 0o644)
	_ = writeMeta(remote+metaSuffix, partMeta{Size: st.Size(), MTime: st.ModTime().UnixNano()})
	var first int64 = -1
	err := c.Upload(context.Background(), local, remote, ConflictAsk, func(n int64) {
		atomic.CompareAndSwapInt64(&first, -1, n)
	})
	if err != nil {
		t.Fatal(err)
	}
	if first != 2*fileChunk {
		t.Fatalf("resume offset %d", first)
	}
	sameFile(t, local, remote)
	noLeftovers(t, remote)

	// A part file of another source (wrong sidecar) restarts at zero.
	_ = os.Remove(remote)
	_ = os.WriteFile(remote+partSuffix, bytes.Repeat([]byte{1}, 3*fileChunk), 0o644)
	_ = writeMeta(remote+metaSuffix, partMeta{Size: st.Size() + 1, MTime: st.ModTime().UnixNano()})
	first = -1
	if err := c.Upload(context.Background(), local, remote, ConflictAsk, func(n int64) {
		atomic.CompareAndSwapInt64(&first, -1, n)
	}); err != nil {
		t.Fatal(err)
	}
	if first != 0 {
		t.Fatalf("stale part resumed at %d", first)
	}
	sameFile(t, local, remote)
}

func TestFileUploadCancelThenResume(t *testing.T) {
	c, _ := fileTestPair(t)
	src, dst := t.TempDir(), t.TempDir()
	local := filepath.Join(src, "f.bin")
	writeRandom(t, local, 80*fileChunk)
	remote := filepath.Join(dst, "f.bin")
	ctx, cancel := context.WithCancel(context.Background())
	err := c.Upload(ctx, local, remote, ConflictAsk, func(n int64) {
		if n >= 10*fileChunk {
			cancel()
		}
	})
	if !IsCancelled(err) {
		t.Fatalf("want cancel, got %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(remote + partSuffix); err != nil {
		t.Fatalf("part file missing after cancel: %v", err)
	}
	if _, err := os.Stat(remote); err == nil {
		t.Fatal("final file exists after cancel")
	}
	var first int64 = -1
	if err := c.Upload(context.Background(), local, remote, ConflictAsk, func(n int64) {
		atomic.CompareAndSwapInt64(&first, -1, n)
	}); err != nil {
		t.Fatal(err)
	}
	if first < 10*fileChunk {
		t.Fatalf("did not resume: offset %d", first)
	}
	sameFile(t, local, remote)
	noLeftovers(t, remote)
}

func TestFileDownloadResumeAndConflict(t *testing.T) {
	c, _ := fileTestPair(t)
	src, dst := t.TempDir(), t.TempDir()
	remote := filepath.Join(src, "r.bin")
	data := writeRandom(t, remote, 4*fileChunk+99)
	st, _ := os.Stat(remote)
	size, mt := st.Size(), st.ModTime().UnixNano()
	local := filepath.Join(dst, "r.bin")

	_ = os.WriteFile(local+partSuffix, data[:fileChunk+5], 0o644)
	_ = writeMeta(local+metaSuffix, partMeta{Size: size, MTime: mt})
	var first int64 = -1
	if err := c.Download(context.Background(), remote, size, mt, local, ConflictAsk, func(n int64) {
		atomic.CompareAndSwapInt64(&first, -1, n)
	}); err != nil {
		t.Fatal(err)
	}
	if first != fileChunk+5 {
		t.Fatalf("download resume offset %d", first)
	}
	sameFile(t, remote, local)
	noLeftovers(t, local)

	// Conflict on the local side, then "续传" onto a shorter existing file.
	_ = os.WriteFile(local, data[:fileChunk], 0o644)
	err := c.Download(context.Background(), remote, size, mt, local, ConflictAsk, nil)
	var ce *ConflictError
	if !errors.As(err, &ce) || !ce.CanResume {
		t.Fatalf("want resumable conflict, got %v", err)
	}
	first = -1
	if err := c.Download(context.Background(), remote, size, mt, local, ConflictResume, func(n int64) {
		atomic.CompareAndSwapInt64(&first, -1, n)
	}); err != nil {
		t.Fatal(err)
	}
	if first != fileChunk {
		t.Fatalf("resume onto existing at %d", first)
	}
	sameFile(t, remote, local)

	// The remote file changed since the part was written: start over.
	_ = os.Remove(local)
	_ = os.WriteFile(local+partSuffix, data[:fileChunk], 0o644)
	_ = writeMeta(local+metaSuffix, partMeta{Size: size, MTime: mt})
	newData := writeRandom(t, remote, 2*fileChunk)
	_ = newData
	st, _ = os.Stat(remote)
	if err := c.Download(context.Background(), remote, size, mt, local, ConflictAsk, nil); err != nil {
		t.Fatal(err)
	}
	sameFile(t, remote, local)
}

func TestFileWalkAndPaths(t *testing.T) {
	c, _ := fileTestPair(t)
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "x", "y"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "x", "y", "f.txt"), []byte("abc"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "g.txt"), []byte("d"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "h.txt"+partSuffix), []byte("d"), 0o644)
	es, err := c.Walk(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 4 {
		t.Fatalf("walk %+v", es)
	}

	for _, tc := range []struct{ in, sep, want string }{
		{"C:\\", "\\", ""},
		{"C:\\a", "\\", "C:\\"},
		{"C:\\a\\b\\", "\\", "C:\\a"},
		{"/", "/", ""},
		{"/a", "/", "/"},
		{"/a/b", "/", "/a"},
	} {
		if got := ParentPath(tc.in, tc.sep); got != tc.want {
			t.Errorf("ParentPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if JoinPath("", "C:\\", "\\") != "C:\\" || JoinPath("C:\\", "a", "\\") != "C:\\a" || JoinPath("/a", "b", "/") != "/a/b" {
		t.Error("JoinPath")
	}
	if p := SplitRel("a\\..\\..\\b", "\\"); len(p) != 2 || p[0] != "a" || p[1] != "b" {
		t.Errorf("SplitRel %v", p)
	}
}

// TestHostFileSession runs a file session through a real Host next to a
// remote desktop session and checks the wrong password and view-only cases.
func TestHostFileSession(t *testing.T) {
	src := &fakeSource{img: testImage(64, 48)}
	sink := &fakeSink{}
	h := NewHost(src, sink, HostOptions{Password: "secret-123", AllowControl: true})
	if err := h.Start("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer h.Stop()
	addr := h.Addr()

	viewer, err := Dial(addr, "secret-123", ClientOptions{})
	if err != nil {
		t.Fatalf("desktop dial: %v", err)
	}
	viewer.Start()
	defer viewer.Close()

	raw, _ := net.Dial("tcp", addr)
	fc, err := DialFiles(raw, "secret-123", FileClientOptions{})
	if err != nil {
		t.Fatalf("file dial next to a desktop session: %v", err)
	}
	dir := t.TempDir()
	local := filepath.Join(dir, "a.bin")
	writeRandom(t, local, 2*fileChunk+1)
	if err := fc.Upload(context.Background(), local, filepath.Join(dir, "b.bin"), ConflictAsk, nil); err != nil {
		t.Fatal(err)
	}
	sameFile(t, local, filepath.Join(dir, "b.bin"))
	fc.Close()

	raw, _ = net.Dial("tcp", addr)
	if _, err := DialFiles(raw, "wrong-pass", FileClientOptions{}); !errors.Is(err, ErrBadPassword) {
		t.Fatalf("wrong password: %v", err)
	}

	h.SetAllowControl(false)
	raw, _ = net.Dial("tcp", addr)
	if _, err := DialFiles(raw, "secret-123", FileClientOptions{}); err == nil {
		t.Fatal("view-only host accepted a file session")
	}
}

// TestFileClientOldHost: a host that does not know the file magic closes
// the connection; the viewer explains it.
func TestFileClientOldHost(t *testing.T) {
	// Emulate a pre-v1.17 host: read the magic and hang up.
	cli, srv := net.Pipe()
	go func() {
		b := make([]byte, 4)
		_, _ = srv.Read(b)
		_ = srv.Close()
	}()
	if _, err := DialFiles(cli, "x", FileClientOptions{}); !errors.Is(err, ErrFileUnsupported) {
		t.Fatalf("old host: %v", err)
	}
}

// TestFileOverPublicTransports uploads and downloads a file through the
// coordination server, once over P2P (ICE + KCP) and once via the relay,
// with the same Host that serves remote desktop viewers.
func TestFileOverPublicTransports(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	pc, err := net.ListenPacket("udp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	srv := &transport.Server{}
	go func() { _ = srv.Serve(ln) }()
	go func() { _ = transport.ServeSTUN(pc) }()
	base := transport.Config{
		Mode:            transport.ModeAuto,
		Server:          ln.Addr().String(),
		Room:            "file-test",
		Token:           "0123456789abcdef0123456789abcdef",
		IncludeLoopback: true,
	}
	host := NewHost(&fakeSource{img: testImage(64, 48)}, &fakeSink{}, HostOptions{Password: "pw-123456", AllowControl: true, Logf: t.Logf})
	tl, err := transport.Listen(base, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Serve(tl); err != nil {
		t.Fatal(err)
	}
	defer host.Stop()

	dir := t.TempDir()
	local := filepath.Join(dir, "src.bin")
	writeRandom(t, local, 6*fileChunk+321)
	for _, mode := range []transport.Mode{transport.ModeP2P, transport.ModeRelay} {
		cfg := base
		cfg.Mode = mode
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		raw, err := transport.Dial(ctx, cfg, t.Logf)
		cancel()
		if err != nil {
			t.Fatalf("%s dial: %v", mode, err)
		}
		want := "relay"
		if mode == transport.ModeP2P {
			want = "p2p"
		}
		if raw.Path() != want {
			t.Fatalf("%s: path %s", mode, raw.Path())
		}
		fc, err := DialFiles(raw, "pw-123456", FileClientOptions{Logf: t.Logf})
		if err != nil {
			t.Fatalf("%s DialFiles: %v", mode, err)
		}
		remote := filepath.Join(dir, string(mode), "up.bin")
		if err := fc.Upload(context.Background(), local, remote, ConflictAsk, nil); err != nil {
			t.Fatalf("%s upload: %v", mode, err)
		}
		sameFile(t, local, remote)
		back := filepath.Join(dir, string(mode), "back.bin")
		if err := fc.Download(context.Background(), remote, mustSize(t, remote), mtimeOf(t, remote), back, ConflictAsk, nil); err != nil {
			t.Fatalf("%s download: %v", mode, err)
		}
		sameFile(t, local, back)
		fc.Close()
	}
}

func mustSize(t *testing.T, p string) int64 {
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.Size()
}
