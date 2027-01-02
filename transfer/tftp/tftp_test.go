package tftp_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	pin "github.com/pin/tftp/v3"
	"go.uber.org/goleak"

	"github.com/gatework/net-connector/transfer/tftp"
	"github.com/gatework/netops/v2/failure"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

var loopback = netip.MustParseAddr("127.0.0.1")

func server(t *testing.T, o tftp.Options) *tftp.Server {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	o.Advertise, o.Dir = "127.0.0.1", t.TempDir()
	if o.Timeout == 0 {
		o.Timeout = 500 * time.Millisecond
	}
	s, err := tftp.Serve(conn, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func client(t *testing.T, s *tftp.Server) *pin.Client {
	t.Helper()
	c, err := pin.NewClient(s.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.SetTimeout(500 * time.Millisecond)
	c.SetRetries(1)
	return c
}

func put(c *pin.Client, name string, data []byte) error {
	rf, err := c.Send(name, "octet")
	if err != nil {
		return err
	}
	_, err = rf.ReadFrom(bytes.NewReader(data))
	return err
}

func TestReceive(t *testing.T) {
	t.Parallel()
	s := server(t, tftp.Options{})
	res, err := s.Reserve("core-1 (10.0.0.1)", loopback)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.File(), "core-1_10.0.0.1-") || !strings.HasSuffix(res.File(), ".cfg") {
		t.Errorf("file = %q", res.File())
	}
	data := bytes.Repeat([]byte("interface GigabitEthernet1/0/1\n"), 200) // several blocks
	if err := put(client(t, s), "/"+res.File(), data); err != nil {
		t.Fatal(err)
	}
	rec, err := res.Wait(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if rec.Bytes != int64(len(data)) || rec.SHA256 != hex.EncodeToString(sum[:]) || rec.Peer != loopback || rec.File != res.File() {
		t.Errorf("receipt = %+v", rec)
	}
	got, err := os.ReadFile(rec.Path)
	if err != nil || !bytes.Equal(got, data) {
		t.Errorf("stored %d bytes, %v", len(got), err)
	}
	// One upload per reservation.
	if err := put(client(t, s), res.File(), data); err == nil {
		t.Error("second upload accepted")
	}
	fixed, err := s.ReserveFile("running-config.xml", loopback)
	if err != nil {
		t.Fatal(err)
	}
	if err := put(client(t, s), fixed.File(), []byte("<config/>")); err != nil {
		t.Fatal(err)
	}
	if rec, err := fixed.Wait(t.Context()); err != nil || rec.File != "running-config.xml" || rec.Peer != loopback || rec.Bytes != 9 {
		t.Fatalf("fixed upload receipt: %+v, %v", rec, err)
	}
}

func TestReceiveNetASCII(t *testing.T) {
	t.Parallel()
	s := server(t, tftp.Options{})
	r, err := s.Reserve("sw", loopback)
	if err != nil {
		t.Fatal(err)
	}
	send, err := client(t, s).Send(r.File(), "netascii")
	if err != nil {
		t.Fatal(err)
	}
	const body = "a\nb\n"
	if _, err := send.ReadFrom(strings.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	rec, err := r.Wait(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(rec.Path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(got)
	if string(got) != body || rec.Bytes != int64(len(got)) || rec.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("stored %q, receipt %+v", got, rec)
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	s := server(t, tftp.Options{MaxSize: 1024})
	c := client(t, s)
	if err := put(c, "unknown.cfg", []byte("x")); err == nil {
		t.Error("unreserved name accepted")
	}
	if err := put(c, "../../etc/passwd", []byte("x")); err == nil {
		t.Error("path traversal accepted")
	}
	other, _ := s.Reserve("sw", netip.MustParseAddr("192.0.2.10"))
	if err := put(c, other.File(), []byte("x")); err == nil {
		t.Error("upload from another peer accepted")
	}
	big, _ := s.Reserve("sw", loopback)
	if err := put(c, big.File(), bytes.Repeat([]byte("x"), 4096)); err == nil {
		t.Error("oversized upload accepted")
	}
	if _, err := big.Wait(t.Context()); failure.Primary(err) != failure.CodeLimit {
		t.Errorf("oversized wait: %v", err)
	}
	if _, err := c.Receive(other.File(), "octet"); err == nil {
		t.Error("read served")
	}
	cancelled, _ := s.Reserve("sw", loopback)
	cancelled.Cancel()
	if err := put(c, cancelled.File(), []byte("x")); err == nil {
		t.Error("cancelled reservation accepted")
	}
}

func TestWaitBounds(t *testing.T) {
	t.Parallel()
	now := time.Now()
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	s := server(t, tftp.Options{TTL: time.Minute, Now: clock})
	res, _ := s.Reserve("sw", loopback)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := res.Wait(ctx); failure.Primary(err) != failure.CodeTimeout {
		t.Errorf("wait: %v", err)
	}
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	if err := put(client(t, s), res.File(), []byte("x")); err == nil {
		t.Error("expired reservation accepted")
	}
}

func TestCloseFailsPending(t *testing.T) {
	t.Parallel()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s, err := tftp.Serve(conn, tftp.Options{Advertise: "127.0.0.1", Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	res, _ := s.Reserve("sw", loopback)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := res.Wait(t.Context()); failure.Primary(err) != failure.CodeClosed {
		t.Errorf("wait after close: %v", err)
	}
	if _, err := s.Reserve("sw", loopback); failure.Primary(err) != failure.CodeClosed {
		t.Errorf("reserve after close: %v", err)
	}
}

// startupConn suspends the listener before pin registers its connection.
type startupConn struct {
	net.PacketConn
	proceed chan struct{}
	reading chan struct{}
	done    chan struct{}
	ready   sync.Once
	closed  int
}

func (c *startupConn) LocalAddr() net.Addr {
	<-c.proceed
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
}

func (c *startupConn) ReadFrom([]byte) (int, net.Addr, error) {
	c.ready.Do(func() { close(c.reading) })
	<-c.done
	return 0, nil, net.ErrClosed
}

func (c *startupConn) Close() error {
	c.closed++
	if c.done != nil && c.closed == 1 {
		close(c.done)
	}
	return nil
}

func TestServer_CloseAfterStartup(t *testing.T) {
	t.Parallel()
	conn := &startupConn{proceed: make(chan struct{}), reading: make(chan struct{}), done: make(chan struct{})}
	close(conn.proceed)
	s, err := tftp.Serve(conn, tftp.Options{Advertise: "127.0.0.1", Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	<-conn.reading
	if err := s.Close(); err != nil || conn.closed != 1 {
		t.Fatalf("listener closed %d times, err %v", conn.closed, err)
	}
}

func TestServer_CloseDuringStartup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		conn := &startupConn{proceed: make(chan struct{})}
		s, err := tftp.Serve(conn, tftp.Options{Advertise: "127.0.0.1", Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 2)
		go func() { done <- s.Close() }()
		synctest.Wait()
		if len(done) != 0 {
			t.Error("Close returned before Serve stopped")
		}
		go func() { done <- s.Close() }()
		close(conn.proceed)
		for range 2 {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
		if conn.closed != 1 {
			t.Errorf("listener closed %d times, want once", conn.closed)
		}
	})
}

func TestServeRejectsNilListener(t *testing.T) {
	t.Parallel()
	for _, conn := range []net.PacketConn{nil, (*net.UDPConn)(nil)} {
		s, err := tftp.Serve(conn, tftp.Options{Advertise: "127.0.0.1", Dir: t.TempDir()})
		if s != nil || failure.Primary(err) != failure.CodeInvalid {
			t.Fatalf("listener %T: server returned=%t err=%v", conn, s != nil, err)
		}
	}
}

func TestRejectNegativeLimits(t *testing.T) {
	t.Parallel()
	for _, o := range []tftp.Options{{Timeout: -1}, {MaxSize: -1}, {TTL: -1}} {
		o.Listen, o.Advertise, o.Dir = "127.0.0.1:0", "127.0.0.1", t.TempDir()
		s, err := tftp.Listen(t.Context(), o)
		if s != nil {
			_ = s.Close()
		}
		if failure.Primary(err) != failure.CodeInvalid {
			t.Errorf("negative transfer limit: %v", err)
		}
	}
}
