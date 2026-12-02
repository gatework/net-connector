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
	TTL time.Duration
	// Timeout is the per-packet retransmission timeout; zero means 5s.
	Timeout time.Duration
	Now     func() time.Time
}

// Server is a running receive-only TFTP server. It is safe for concurrent
// use.
type Server struct {
	o    Options
	srv  *pin.Server
	conn net.PacketConn
	done chan error

	mu      sync.Mutex
	pending map[string]map[netip.Addr]*ticket
	closed  bool
}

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
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	pending := s.pending
	s.pending = nil
	s.mu.Unlock()
	for _, peers := range pending {
		for _, t := range peers {
			t.finish(transfer.Receipt{}, failure.New(failure.CodeClosed, "tftp: server closed"))
		}
	}
	s.srv.Shutdown()
	if err := <-s.done; err != nil && !errors.Is(err, net.ErrClosed) {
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
	var tooBig bool
	if in, ok := wt.(pin.IncomingTransfer); ok {
		ra := in.RemoteAddr()
		peer = ra.AddrPort().Addr().Unmap()
		n, ok := in.Size()
		tooBig = ok && n > s.o.MaxSize
	}
	t, err := s.claim(name, peer)
	if err != nil {
		return err
	}
	var rec transfer.Receipt
	if tooBig {
		err = failure.New(failure.CodeLimit, "tftp: file").Because("file_too_large")
	} else {
		rec, err = s.store(t, peer, wt)
	}
	s.mu.Lock()
	s.remove(t)
	t.finish(rec, err)
	s.mu.Unlock()
	if failure.Primary(err) == failure.CodeLimit {
		return errTooBig
	}
	return err
}

// store writes the upload atomically and hashes it.
func (s *Server) store(t *ticket, peer netip.Addr, wt io.WriterTo) (transfer.Receipt, error) {
	path := filepath.Join(s.o.Dir, t.spool)
	f, err := renameio.NewPendingFile(path, renameio.WithPermissions(0o600))
	if err != nil {
		return transfer.Receipt{}, failure.Wrap(failure.CodeStorage, "tftp: spool", err)
	}
	defer func() { _ = f.Cleanup() }()
	h := sha256.New()
	lw := &limited{w: io.MultiWriter(f, h), left: s.o.MaxSize}
	n, err := wt.WriteTo(lw)
	switch {
	case lw.over:
		return transfer.Receipt{}, failure.New(failure.CodeLimit, "tftp: file").Because("file_too_large")
	case err != nil:
		return transfer.Receipt{}, failure.Wrap(failure.CodeIncomplete, "tftp: transfer", err).Because("transfer_failed")
	}
	if err := f.CloseAtomicallyReplace(); err != nil {
		return transfer.Receipt{}, failure.Wrap(failure.CodeStorage, "tftp: spool", err)
	}
	return transfer.Receipt{File: t.name, Path: path, Bytes: n, SHA256: hex.EncodeToString(h.Sum(nil)), Peer: peer, At: s.o.Now().UTC()}, nil
}

type limited struct {
	w    io.Writer
	left int64
	over bool
}

func (l *limited) Write(p []byte) (int, error) {
	if int64(len(p)) > l.left {
		l.over = true
		return 0, errTooBig
	}
	l.left -= int64(len(p))
	return l.w.Write(p)
}

// ticket is one reservation.
type ticket struct {
	s       *Server
	name    string
	spool   string
	peer    netip.Addr
	expires time.Time
	claimed bool // guarded by s.mu

	once sync.Once
	done chan struct{}
	rec  transfer.Receipt
	err  error
}

func (t *ticket) File() string { return t.name }

// Wait blocks until the upload completes, ctx ends or the reservation
// expires.
func (t *ticket) Wait(ctx context.Context) (transfer.Receipt, error) {
	timer := time.NewTimer(t.expires.Sub(t.s.o.Now()))
	defer timer.Stop()
	select {
	case <-t.done:
		return t.rec, t.err
	case <-ctx.Done():
		code := failure.CodeCancelled
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = failure.CodeTimeout
		}
		return transfer.Receipt{}, failure.Wrap(code, "tftp: wait", ctx.Err())
	case <-timer.C:
		t.abort(failure.New(failure.CodeTimeout, "tftp: reservation expired"))
		return t.rec, t.err
	}
}

// Cancel releases the name unless an upload is in progress.
func (t *ticket) Cancel() {
	t.abort(failure.New(failure.CodeCancelled, "tftp: reservation cancelled"))
}

func (t *ticket) abort(err error) {
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	if !t.claimed {
		t.s.remove(t)
	}
	t.finish(transfer.Receipt{}, err)
}

func (t *ticket) finish(rec transfer.Receipt, err error) {
	t.once.Do(func() {
		t.rec, t.err = rec, err
		close(t.done)
	})
}
