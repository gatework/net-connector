package tftp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/netops/v2/failure"
)

type incoming struct {
	*bytes.Reader
	peer netip.Addr
}

func (i incoming) RemoteAddr() net.UDPAddr {
	return *net.UDPAddrFromAddrPort(netip.AddrPortFrom(i.peer, 10000))
}

func (i incoming) Size() (int64, bool) { return i.Reader.Size(), true }

// upload models a peer announcing a length before sending its last block.
type upload struct {
	incoming
	declared int64
	finish   func()
}

func (u upload) Size() (int64, bool) { return u.declared, true }

func (u upload) WriteTo(w io.Writer) (int64, error) {
	n, err := u.Reader.WriteTo(w)
	if u.finish != nil {
		u.finish()
	}
	return n, err
}

func TestReceiveDoesNotPublishFailedUploads(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		size int64
		code failure.Code
	}{
		{name: "short", size: 4, code: failure.CodeIncomplete},
		{name: "long", size: 2, code: failure.CodeIncomplete},
		{name: "declared empty", size: 0, code: failure.CodeIncomplete},
		{name: "negative", size: -1, code: failure.CodeIncomplete},
		{name: "too large", size: 1025, code: failure.CodeLimit},
		{name: "cancelled", size: 3, code: failure.CodeCancelled},
		{name: "expired", size: 3, code: failure.CodeTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			now := time.Now()
			s := &Server{
				o:       Options{Dir: t.TempDir(), Now: func() time.Time { return now }, TTL: time.Minute, MaxSize: 1024},
				pending: make(map[string]map[netip.Addr]*ticket),
			}
			peer := netip.MustParseAddr("192.0.2.1")
			r, err := s.ReserveFile("config", peer)
			if err != nil {
				t.Fatal(err)
			}
			u := upload{Reader: bytes.NewReader([]byte("abc")), peer: peer, declared: tt.size}
			if tt.code == failure.CodeCancelled {
				u.finish = r.Cancel
			}
			if tt.code == failure.CodeTimeout {
				u.finish = func() { now = now.Add(time.Minute) }
			}
			if err := s.receive(r.File(), u); err == nil {
				t.Fatal("upload accepted")
			}
			if rec, err := r.Wait(t.Context()); failure.Primary(err) != tt.code || rec.Path != "" {
				t.Fatalf("receipt %+v, err %v, want %v", rec, err, tt.code)
			}
			files, err := os.ReadDir(s.o.Dir)
			if err != nil || len(files) != 0 {
				t.Fatalf("spool contents %v, err %v", files, err)
			}
			next, err := s.ReserveFile("config", peer)
			if err != nil {
				t.Fatal(err)
			}
			next.Cancel()
		})
	}
}

func TestReserveReclaimsAbandonedNames(t *testing.T) {
	t.Parallel()
	now := time.Now()
	s := &Server{
		o:       Options{Now: func() time.Time { return now }, TTL: time.Minute},
		pending: make(map[string]map[netip.Addr]*ticket),
	}
	peer := netip.MustParseAddr("192.0.2.1")
	reserve := func() transfer.Reservation {
		t.Helper()
		r, err := s.Reserve("switch", peer)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	abandoned := []transfer.Reservation{reserve(), reserve(), reserve()}
	active := reserve()
	claimed, err := s.claim(active.File(), peer)
	if err != nil {
		t.Fatal(err)
	}
	committing, err := s.claim(reserve().File(), peer)
	if err != nil {
		t.Fatal(err)
	}
	if err := committing.beginCommit(); err != nil {
		t.Fatal(err)
	}
	now = now.Add(30 * time.Second)
	retry := reserve()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := retry.Wait(ctx); failure.Primary(err) != failure.CodeCancelled {
		t.Fatalf("cancelled waiter: %v", err)
	}
	now = now.Add(30 * time.Second)
	fresh := reserve()
	if len(s.pending) != 4 || s.pending[active.File()][peer] != claimed ||
		s.pending[committing.File()][peer] != committing || s.pending[fresh.File()][peer] == nil {
		t.Fatalf("pending names after expiry = %d, want two uploads and two reservations", len(s.pending))
	}
	for _, r := range abandoned {
		if _, err := r.Wait(ctx); failure.Primary(err) != failure.CodeTimeout {
			t.Errorf("abandoned ticket: %v", err)
		}
	}
	if _, err := s.claim(retry.File(), peer); err != nil {
		t.Fatalf("cancelled waiter lost its unexpired reservation: %v", err)
	}
}

func TestReserveOrdersExpiryAcrossClockRollback(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	s := &Server{
		o:       Options{Now: func() time.Time { return now }, TTL: time.Minute},
		pending: make(map[string]map[netip.Addr]*ticket),
	}
	peer := netip.MustParseAddr("192.0.2.1")
	first, err := s.ReserveFile("first", peer)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(-time.Hour)
	old, err := s.ReserveFile("config", peer)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	next, err := s.ReserveFile("config", peer)
	if err != nil {
		t.Fatalf("expired ticket still occupies its name: %v", err)
	}
	defer next.Cancel()
	if _, err := old.Wait(t.Context()); failure.Primary(err) != failure.CodeTimeout {
		t.Fatalf("expired ticket: %v", err)
	}
	if _, err := s.claim(first.File(), peer); err != nil {
		t.Fatalf("unexpired ticket was evicted: %v", err)
	}
	first.Cancel()
}

func TestWaitExpiresDuringCommit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := &Server{
			o:       Options{Now: time.Now, TTL: time.Minute},
			pending: make(map[string]map[netip.Addr]*ticket),
		}
		peer := netip.MustParseAddr("192.0.2.1")
		r, err := s.ReserveFile("config", peer)
		if err != nil {
			t.Fatal(err)
		}
		active, err := s.claim(r.File(), peer)
		if err != nil {
			t.Fatal(err)
		}
		if err := active.beginCommit(); err != nil {
			t.Fatal(err)
		}
		// The filesystem finishes one minute after the reservation expires.
		want := transfer.Receipt{File: r.File(), Peer: peer, Bytes: 42}
		start := time.Now()
		time.AfterFunc(2*time.Minute, func() { active.finish(want, nil) })
		got, err := r.Wait(t.Context())
		if elapsed := time.Since(start); elapsed != time.Minute || failure.Primary(err) != failure.CodeTimeout || got != (transfer.Receipt{}) {
			t.Fatalf("Wait after %v = %+v, %v, want timeout at expiry", elapsed, got, err)
		}
		r.Cancel()
		<-active.done
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if got, err := r.Wait(ctx); err != nil || got != want {
			t.Fatalf("late receipt = %+v, %v, want %+v", got, err, want)
		}
	})
}

func TestCancelReleasesActiveReservation(t *testing.T) {
	t.Parallel()
	s := &Server{
		o:       Options{Dir: t.TempDir(), Now: time.Now, TTL: time.Minute, MaxSize: 1024},
		pending: make(map[string]map[netip.Addr]*ticket),
	}
	peer := netip.MustParseAddr("192.0.2.1")
	first, err := s.ReserveFile("config", peer)
	if err != nil {
		t.Fatal(err)
	}
	var next transfer.Reservation
	u := upload{
		Reader: bytes.NewReader([]byte("old")), peer: peer,
		declared: 3,
		finish: func() {
			first.Cancel()
			next, err = s.ReserveFile("config", peer)
		},
	}
	if receiveErr := s.receive(first.File(), u); failure.Primary(receiveErr) != failure.CodeCancelled {
		t.Fatalf("cancelled upload: %v", receiveErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := s.receive(next.File(), incoming{Reader: bytes.NewReader([]byte("new")), peer: peer}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rec, err := next.Wait(ctx)
	if err != nil || rec.Bytes != 3 {
		t.Fatalf("completed upload lost its receipt: %+v, %v", rec, err)
	}
	data, err := os.ReadFile(rec.Path)
	if err != nil || string(data) != "new" {
		t.Fatalf("stored %q, err %v", data, err)
	}
	if files, err := os.ReadDir(s.o.Dir); err != nil || len(files) != 1 {
		t.Fatalf("spool contents %v, err %v", files, err)
	}
}

func TestFixedReservationsBindPeerAndKeepIndependentFiles(t *testing.T) {
	t.Parallel()
	const name = "running-config.xml"
	s := &Server{o: Options{Dir: t.TempDir(), Now: time.Now, TTL: time.Minute, MaxSize: 1024}, pending: make(map[string]map[netip.Addr]*ticket)}
	peers := []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")}
	tickets := make([]transfer.Reservation, len(peers))
	for i, peer := range peers {
		r, err := s.ReserveFile(name, peer)
		if err != nil || r.File() != name {
			t.Fatalf("reserve %s: %v, %v", peer, r, err)
		}
		tickets[i] = r
	}
	if _, err := s.ReserveFile(name, peers[0]); failure.Primary(err) != failure.CodeBusy {
		t.Fatalf("duplicate reservation: %v", err)
	}
	if _, err := s.ReserveFile(name, netip.Addr{}); failure.Primary(err) != failure.CodeInvalid {
		t.Fatalf("missing peer: %v", err)
	}
	if _, err := s.ReserveFile("../"+name, peers[0]); failure.Primary(err) != failure.CodeInvalid {
		t.Fatalf("invalid basename: %v", err)
	}
	if err := s.receive(name, incoming{bytes.NewReader(nil), netip.MustParseAddr("192.0.2.3")}); err == nil {
		t.Fatal("accepted an unreserved peer")
	}
	send := func(peer netip.Addr, data []byte) error {
		return s.receive(name, incoming{bytes.NewReader(data), peer})
	}
	var writes sync.WaitGroup
	for _, peer := range peers {
		writes.Go(func() {
			if err := send(peer, []byte(peer.String())); err != nil {
				t.Errorf("receive %s: %v", peer, err)
			}
		})
	}
	writes.Wait()
	// Reusing a completed ticket's pair must not overwrite its old bytes.
	cancelled, err := s.ReserveFile(name, peers[0])
	if err != nil {
		t.Fatal(err)
	}
	cancelled.Cancel()
	next, err := s.ReserveFile(name, peers[0])
	if err != nil {
		t.Fatal(err)
	}
	cancelled.Cancel()
	if err := send(peers[0], []byte("next")); err != nil {
		t.Fatal(err)
	}
	for i, r := range append(tickets, next) {
		peer, body := peers[0], "next"
		if i < len(peers) {
			peer, body = peers[i], peers[i].String()
		}
		rec, err := r.Wait(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(rec.Path)
		sum := sha256.Sum256([]byte(body))
		if err != nil || string(data) != body || rec.File != name || rec.Peer != peer || rec.Bytes != int64(len(body)) || rec.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("ticket %d: %+v, body %q, %v", i, rec, data, err)
		}
	}
}

func TestReleaseTransfersSpoolOwnershipOnce(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"commit", "published", "claimed", "race"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			peer := netip.MustParseAddr("192.0.2.1")
			const name = "config"
			s := &Server{o: Options{Dir: t.TempDir(), Now: time.Now, TTL: time.Minute, MaxSize: 1024}, pending: make(map[string]map[netip.Addr]*ticket)}
			r, err := s.ReserveFile(name, peer)
			if err != nil {
				t.Fatal(err)
			}
			holder, ok := r.(transfer.RecoverableReservation)
			if !ok {
				t.Fatal("missing late file release")
			}
			if when == "commit" {
				// The timestamp is taken after the rename, before receipt publication.
				s.o.Now = func() time.Time {
					if tk := s.pending[name][peer]; tk != nil && tk.committing {
						if err := holder.Release(); err != nil {
							t.Fatal(err)
						}
					}
					return time.Now()
				}
			}
			if err := s.receive(name, incoming{bytes.NewReader([]byte("valid")), peer}); err != nil {
				t.Fatal(err)
			}
			var rec transfer.Receipt
			var waitErr, releaseErr error
			switch when {
			case "claimed":
				rec, waitErr = r.Wait(t.Context())
				releaseErr = holder.Release()
			case "race":
				var wg sync.WaitGroup
				wg.Go(func() { rec, waitErr = r.Wait(t.Context()) })
				wg.Go(func() { releaseErr = holder.Release() })
				wg.Wait()
			default:
				releaseErr = holder.Release()
				rec, waitErr = r.Wait(t.Context())
			}
			if releaseErr != nil {
				t.Fatal(releaseErr)
			}
			if err := holder.Release(); err != nil {
				t.Fatal(err)
			}
			files, err := os.ReadDir(s.o.Dir)
			if err != nil {
				t.Fatal(err)
			}
			if waitErr == nil {
				body, err := os.ReadFile(rec.Path)
				if err != nil || len(files) != 1 || string(body) != "valid" || when == "commit" || when == "published" {
					t.Fatalf("lost caller-owned file: %v, %d files", err, len(files))
				}
			} else if failure.Primary(waitErr) != failure.CodeCancelled || len(files) != 0 || when == "claimed" {
				t.Fatalf("unclaimed file: %v, %d files", waitErr, len(files))
			}
		})
	}
}
