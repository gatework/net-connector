package tftp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/netops/failure"
)

type incoming struct {
	*bytes.Reader
	peer netip.Addr
}

func (i incoming) RemoteAddr() net.UDPAddr {
	return *net.UDPAddrFromAddrPort(netip.AddrPortFrom(i.peer, 10000))
}

func (i incoming) Size() (int64, bool) { return i.Reader.Size(), true }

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
