// Package tftp is a receive-only TFTP server for configuration uploads
// (RFC 1350 with the blksize/tsize options, through pin/tftp). It accepts
// a write only to a name reserved for it, once, from the reserved peer,
// within a size bound; it never serves reads. Each file is hashed while
// it arrives and stored atomically in a spool directory, and the receipt
// is delivered to the reservation's Wait.
package tftp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/renameio/v2"
	pin "github.com/pin/tftp/v3"

	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/netops/failure"
)

// Options configure a Server.
type Options struct {
	// Listen is the UDP address to listen on; empty means ":69".
	Listen string
	// Advertise is the address devices upload to; required, because a
	// wildcard listener has no address a device can use.
	Advertise string
	// Dir is the spool directory for received files; required.
	Dir string
	// MaxSize bounds one file; zero means 64 MiB.
	MaxSize int64
	// TTL bounds how long a reservation waits; zero means 10 minutes.
	// A commit already in progress can finish after expiry. Wait again
	// after publication to retrieve the receipt.
	TTL time.Duration
	// Timeout is the per-packet retransmission timeout; zero means 5s.
	Timeout time.Duration
	Now     func() time.Time
}

// Server is a running receive-only TFTP server. It is safe for concurrent
// use.
type Server struct {
	o         Options
	srv       *pin.Server
	conn      net.PacketConn
	done      chan error
	closeOnce sync.Once
	closeErr  error

	mu      sync.Mutex
	pending map[string]map[netip.Addr]*ticket
	closed  bool
}

// packetConn lets us reclaim a listener even when Shutdown runs before
// Serve registers it. A custom PacketConn need not tolerate a second Close.
type packetConn struct {
	net.PacketConn
	close func() error
}

func (c *packetConn) Close() error { return c.close() }

var _ transfer.FixedReceiver = (*Server)(nil)

// Listen opens the UDP listener and serves until Close.
func Listen(ctx context.Context, o Options) (*Server, error) {
	if o.Listen == "" {
		o.Listen = ":69"
	}
	var lc net.ListenConfig
	conn, err := lc.ListenPacket(ctx, "udp", o.Listen)
	if err != nil {
		return nil, failure.Wrap(failure.CodeInvalid, "tftp: listen", err)
	}
	s, err := Serve(conn, o)
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return s, nil
}

// Serve serves on conn, which the server owns from now on.
func Serve(conn net.PacketConn, o Options) (*Server, error) {
	if conn == nil {
		return nil, failure.New(failure.CodeInvalid, "tftp: missing listener")
	}
	if o.Advertise == "" || o.Dir == "" {
		return nil, failure.New(failure.CodeInvalid, "tftp: advertise address and spool directory are required")
	}
	if o.MaxSize <= 0 {
		o.MaxSize = 64 << 20
	}
	if o.TTL <= 0 {
		o.TTL = 10 * time.Minute
	}
	if o.Timeout <= 0 {
		o.Timeout = 5 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return nil, failure.Wrap(failure.CodeStorage, "tftp: spool", err)
	}
	// Keep UDPConn visible to pin so it can select the local reply address.
	if _, udp := conn.(*net.UDPConn); !udp {
		conn = &packetConn{PacketConn: conn, close: sync.OnceValue(conn.Close)}
	}
	s := &Server{o: o, conn: conn, done: make(chan error, 1), pending: make(map[string]map[netip.Addr]*ticket)}
	s.srv = pin.NewServer(nil, s.receive)
	s.srv.SetTimeout(o.Timeout)
	go func() { s.done <- s.srv.Serve(conn) }()
	return s, nil
}

// Address returns the advertised address.
func (s *Server) Address() string { return s.o.Advertise }

// LocalAddr returns the listening address.
func (s *Server) LocalAddr() net.Addr { return s.conn.LocalAddr() }

var unsafeLabel = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// Reserve issues a one-time file name "<label>-<time>-<random>.cfg".
func (s *Server) Reserve(label string, peer netip.Addr) (transfer.Reservation, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, failure.Wrap(failure.CodeInternal, "tftp: reserve", err)
	}
	label = strings.Trim(unsafeLabel.ReplaceAllString(label, "_"), "._-")
	if label == "" {
		label = "device"
	}
	now := s.o.Now()
	name := fmt.Sprintf("%.48s-%s-%s.cfg", label, now.UTC().Format("20060102T150405"), hex.EncodeToString(b[:]))
	return s.reserve(name, name, peer)
}

// ReserveFile expects the exact basename from one device. A private spool
// name keeps its receipt readable across simultaneous and later uploads.
func (s *Server) ReserveFile(name string, peer netip.Addr) (transfer.Reservation, error) {
	peer = peer.Unmap()
	if !peer.IsValid() || peer.IsUnspecified() || peer.IsMulticast() {
		return nil, failure.New(failure.CodeInvalid, "tftp: reserve").Because("fixed_peer_required")
	}
	if !filepath.IsLocal(name) || name == "." || len(name) > 255 || unsafeLabel.MatchString(name) {
		return nil, failure.New(failure.CodeInvalid, "tftp: reserve").Because("invalid_basename")
	}
	return s.reserve(name, "upload-"+rand.Text(), peer)
}

// Close stops the server and fails every pending reservation. Files
// already received stay in the spool directory.
func (s *Server) Close() error {
	s.closeOnce.Do(func() { s.closeErr = s.close() })
	return s.closeErr
}

func (s *Server) close() error {
	s.mu.Lock()
	s.closed = true
	pending := s.pending
	s.pending = nil
	s.mu.Unlock()
	for _, peers := range pending {
		for _, t := range peers {
			t.abort(failure.New(failure.CodeClosed, "tftp: server closed"))
		}
	}
	s.srv.Shutdown()
	err := <-s.done
	// Shutdown can run before pin.Serve registers the listener. In that
	// case pin returns without closing the connection we own.
	if closeErr := s.conn.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
		return failure.Wrap(failure.CodeClosed, "tftp: close", closeErr)
	}
	if err != nil && !errors.Is(err, net.ErrClosed) {
		return failure.Wrap(failure.CodeClosed, "tftp: serve", err)
	}
	return nil
}

func (s *Server) reserve(name, spool string, peer netip.Addr) (transfer.Reservation, error) {
	peer = peer.Unmap()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, failure.New(failure.CodeClosed, "tftp: reserve")
	}
	now := s.o.Now()
	peers := s.pending[name]
	for addr, t := range peers {
		if !t.claimed && !now.Before(t.expires) {
			delete(peers, addr)
			t.finish(transfer.Receipt{}, failure.New(failure.CodeTimeout, "tftp: reservation expired"))
		}
	}
	if peers[peer] != nil || peers[netip.Addr{}] != nil || !peer.IsValid() && len(peers) > 0 {
		return nil, failure.New(failure.CodeBusy, "tftp: reserve").Because("reservation_in_use")
	}
	if peers == nil {
		peers = make(map[netip.Addr]*ticket)
		s.pending[name] = peers
	}
	t := &ticket{s: s, name: name, spool: spool, peer: peer, expires: now.Add(s.o.TTL), done: make(chan struct{})}
	peers[peer] = t
	return t, nil
}

// Errors the server answers a refused write with. They name no reserved
// file, so a scanner learns nothing.
var (
	errRefused = errors.New("access violation")
	errTooBig  = errors.New("disk full or allocation exceeded")
)

// claim takes the reservation of name for an upload from peer.
func (s *Server) claim(name string, peer netip.Addr) (*ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	peers := s.pending[name]
	t := peers[peer]
	if t == nil {
		t = peers[netip.Addr{}]
	}
	if t == nil || t.claimed {
		return nil, errRefused
	}
	if !s.o.Now().Before(t.expires) {
		s.remove(t)
		t.finish(transfer.Receipt{}, failure.New(failure.CodeTimeout, "tftp: reservation expired"))
		return nil, errRefused
	}
	t.claimed = true
	return t, nil
}

// remove releases only this ticket, under s.mu. A stale handle may outlive
// a later reservation of the same name and peer.
func (s *Server) remove(t *ticket) {
	peers := s.pending[t.name]
	if peers[t.peer] == t {
		delete(peers, t.peer)
		if len(peers) == 0 {
			delete(s.pending, t.name)
		}
	}
}

// receive handles a write request.
func (s *Server) receive(filename string, wt io.WriterTo) error {
	name := strings.TrimLeft(filename, "/")
	var peer netip.Addr
	if in, ok := wt.(pin.IncomingTransfer); ok {
		ra := in.RemoteAddr()
		peer = ra.AddrPort().Addr().Unmap()
	}
	t, err := s.claim(name, peer)
	if err != nil {
		return err
	}
	rec, err := s.store(t, peer, wt)
	s.mu.Lock()
	s.remove(t)
	t.finish(rec, err)
	s.mu.Unlock()
	if failure.Primary(t.err) == failure.CodeLimit {
		return errTooBig
	}
	return t.err
}

// store writes the upload atomically and hashes it.
func (s *Server) store(t *ticket, peer netip.Addr, wt io.WriterTo) (transfer.Receipt, error) {
	var size int64
	var declared bool
	if in, ok := wt.(pin.IncomingTransfer); ok {
		// pin consumes the options during WriteTo.
		size, declared = in.Size()
		if declared && size > s.o.MaxSize {
			return transfer.Receipt{}, failure.New(failure.CodeLimit, "tftp: file").Because("file_too_large")
		}
	}
	path := filepath.Join(s.o.Dir, t.spool)
	f, err := renameio.NewPendingFile(path, renameio.WithPermissions(0o600))
	if err != nil {
		return transfer.Receipt{}, failure.Wrap(failure.CodeStorage, "tftp: spool", err)
	}
	defer func() { _ = f.Cleanup() }()
	h := sha256.New()
	lw := &limited{w: io.MultiWriter(f, h), left: s.o.MaxSize, done: t.done}
	_, err = wt.WriteTo(lw)
	// In netascii mode WriteTo counts wire bytes before newline conversion.
	// The receipt and digest both describe the bytes stored on disk.
	n := s.o.MaxSize - lw.left
	switch {
	case errors.Is(lw.err, errTooBig):
		return transfer.Receipt{}, failure.New(failure.CodeLimit, "tftp: file").Because("file_too_large")
	case lw.err != nil:
		return transfer.Receipt{}, failure.Wrap(failure.CodeStorage, "tftp: spool", lw.err)
	case err != nil:
		return transfer.Receipt{}, failure.Wrap(failure.CodeIncomplete, "tftp: transfer", err).Because("transfer_failed")
	case declared && n != size:
		return transfer.Receipt{}, failure.New(failure.CodeIncomplete, "tftp: transfer").Because("size_mismatch")
	}
	if err := t.beginCommit(); err != nil {
		return transfer.Receipt{}, err
	}
	if err := f.CloseAtomicallyReplace(); err != nil {
		return transfer.Receipt{}, failure.Wrap(failure.CodeStorage, "tftp: spool", err)
	}
	return transfer.Receipt{File: t.name, Path: path, Bytes: n, SHA256: hex.EncodeToString(h.Sum(nil)), Peer: peer, At: s.o.Now().UTC()}, nil
}

type limited struct {
	w    io.Writer
	left int64
	done <-chan struct{}
	err  error
}

func (l *limited) Write(p []byte) (int, error) {
	if l.err != nil {
		return 0, l.err
	}
	select {
	case <-l.done:
		return 0, errRefused
	default:
	}
	if int64(len(p)) > l.left {
		l.err = errTooBig
		return 0, errTooBig
	}
	n, err := l.w.Write(p)
	l.left -= int64(n)
	l.err = err
	return n, err
}

// ticket is one reservation.
type ticket struct {
	s          *Server
	name       string
	spool      string
	peer       netip.Addr
	expires    time.Time
	claimed    bool // guarded by s.mu
	committing bool // guarded by s.mu

	once sync.Once
	done chan struct{}
	rec  transfer.Receipt
	err  error
}

func (t *ticket) File() string { return t.name }

// Wait blocks until the upload completes, ctx ends or the reservation
// expires. A commit in progress can publish a receipt after a timeout.
// A later Wait returns that receipt once published.
func (t *ticket) Wait(ctx context.Context) (transfer.Receipt, error) {
	// Once published, a receipt belongs to the caller even if its wait
	// context has since expired.
	select {
	case <-t.done:
		return t.rec, t.err
	default:
	}
	timer := time.NewTimer(t.expires.Sub(t.s.o.Now()))
	defer timer.Stop()
	var waitErr error
	select {
	case <-t.done:
		return t.rec, t.err
	case <-ctx.Done():
		code := failure.CodeCancelled
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = failure.CodeTimeout
		}
		waitErr = failure.Wrap(code, "tftp: wait", ctx.Err())
	case <-timer.C:
		t.abort(failure.New(failure.CodeTimeout, "tftp: reservation expired"))
		waitErr = failure.New(failure.CodeTimeout, "tftp: wait")
	}
	// Prefer a result published concurrently with expiry or cancellation.
	// Once commit starts, abort cannot finish the ticket for us.
	select {
	case <-t.done:
		return t.rec, t.err
	default:
		return transfer.Receipt{}, waitErr
	}
}

// Cancel stops an upload until it starts committing the verified file.
func (t *ticket) Cancel() {
	t.abort(failure.New(failure.CodeCancelled, "tftp: reservation cancelled"))
}

func (t *ticket) abort(err error) {
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	if t.committing {
		return
	}
	// An in-flight upload has its own private spool and cannot publish
	// after cancellation. Its eventual cleanup checks the ticket identity.
	t.s.remove(t)
	t.finish(transfer.Receipt{}, err)
}

// beginCommit orders cancellation and publication under the same lock.
// The filesystem sync and rename then run without blocking other tickets.
func (t *ticket) beginCommit() error {
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	select {
	case <-t.done:
		return t.err
	default:
	}
	if t.s.closed {
		return failure.New(failure.CodeClosed, "tftp: server closed")
	}
	if !t.s.o.Now().Before(t.expires) {
		return failure.New(failure.CodeTimeout, "tftp: reservation expired")
	}
	t.committing = true
	return nil
}

func (t *ticket) finish(rec transfer.Receipt, err error) {
	t.once.Do(func() {
		t.rec, t.err = rec, err
		close(t.done)
	})
}
