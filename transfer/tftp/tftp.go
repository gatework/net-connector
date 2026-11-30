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
	pending map[string]*ticket
	closed  bool
}

var _ transfer.Receiver = (*Server)(nil)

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
	s := &Server{o: o, conn: conn, done: make(chan error, 1), pending: map[string]*ticket{}}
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
	t := &ticket{s: s, name: name, peer: peer.Unmap(), expires: now.Add(s.o.TTL), done: make(chan struct{})}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, failure.New(failure.CodeClosed, "tftp: reserve")
	}
	s.pending[name] = t
	return t, nil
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
	s.pending = map[string]*ticket{}
	s.mu.Unlock()
	for _, t := range pending {
		t.finish(transfer.Receipt{}, failure.New(failure.CodeClosed, "tftp: server closed"))
	}
	s.srv.Shutdown()
	if err := <-s.done; err != nil && !errors.Is(err, net.ErrClosed) {
		return failure.Wrap(failure.CodeClosed, "tftp: serve", err)
	}
	return nil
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
	t, ok := s.pending[name]
	if !ok || t.claimed {
		return nil, errRefused
	}
	if s.o.Now().After(t.expires) {
		delete(s.pending, name)
		t.finish(transfer.Receipt{}, failure.New(failure.CodeTimeout, "tftp: reservation expired"))
		return nil, errRefused
	}
	if t.peer.IsValid() && t.peer != peer {
		return nil, errRefused
	}
	t.claimed = true
	return t, nil
}

func (s *Server) release(name string) {
	s.mu.Lock()
	delete(s.pending, name)
	s.mu.Unlock()
}

// receive handles a write request.
func (s *Server) receive(filename string, wt io.WriterTo) error {
	name := strings.TrimLeft(filename, "/")
	var peer netip.Addr
	if in, ok := wt.(pin.IncomingTransfer); ok {
		ra := in.RemoteAddr()
		peer, _ = netip.AddrFromSlice(ra.IP)
		peer = peer.Unmap()
		if n, ok := in.Size(); ok && n > s.o.MaxSize {
			return errTooBig
		}
	}
	t, err := s.claim(name, peer)
	if err != nil {
		return err
	}
	defer s.release(name)
	rec, err := s.store(name, peer, wt)
	t.finish(rec, err)
	if failure.Primary(err) == failure.CodeLimit {
		return errTooBig
	}
	return err
}

// store writes the upload atomically and hashes it.
func (s *Server) store(name string, peer netip.Addr, wt io.WriterTo) (transfer.Receipt, error) {
	path := filepath.Join(s.o.Dir, name)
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
	return transfer.Receipt{File: name, Path: path, Bytes: n, SHA256: hex.EncodeToString(h.Sum(nil)), Peer: peer, At: s.o.Now().UTC()}, nil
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
	timer := time.NewTimer(time.Until(t.expires))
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
		t.Cancel()
		return transfer.Receipt{}, failure.New(failure.CodeTimeout, "tftp: reservation expired")
	}
}

// Cancel releases the name unless an upload is in progress.
func (t *ticket) Cancel() {
	t.s.mu.Lock()
	if !t.claimed {
		delete(t.s.pending, t.name)
	}
	t.s.mu.Unlock()
	t.finish(transfer.Receipt{}, failure.New(failure.CodeCancelled, "tftp: reservation cancelled"))
}

func (t *ticket) finish(rec transfer.Receipt, err error) {
	t.once.Do(func() {
		t.rec, t.err = rec, err
		close(t.done)
	})
}
