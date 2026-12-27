package ssh

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skeema/knownhosts"
	xssh "golang.org/x/crypto/ssh"
	xhosts "golang.org/x/crypto/ssh/knownhosts"

	"github.com/gatework/netops/v2/failure"
)

func publicKey(t *testing.T) xssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := xssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestRecordRechecksAcceptedKey(t *testing.T) {
	t.Parallel()
	trust := trust{path: filepath.Join(t.TempDir(), "kh"), policy: AcceptNew}
	peer := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 9), Port: 22}
	key := publicKey(t)
	line := knownhosts.Line([]string{peer.String()}, key) + "\n"
	if err := os.WriteFile(trust.path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	// Another first connection already persisted a key before we obtained the lock.
	if err := trust.record(t.Context(), peer.String(), peer, key); err != nil {
		t.Fatal(err)
	}
	if err := trust.record(t.Context(), peer.String(), peer, publicKey(t)); failure.Reason(err) != "changed_host_key" {
		t.Errorf("conflicting key = %v", err)
	}
	body, err := os.ReadFile(trust.path)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != line {
		t.Error("first key was recorded more than once or a conflicting key was accepted")
	}
}

func TestReplacePreservesAliasesAndRevokesOldHash(t *testing.T) {
	t.Parallel()
	trust := trust{path: filepath.Join(t.TempDir(), "kh"), policy: Replace}
	old, next := publicKey(t), publicKey(t)
	peer := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 12), Port: 2200}
	host := knownhosts.Normalize(peer.String())
	alias := "unchanged.example"
	hash := xhosts.HashHostname(host)
	body := knownhosts.Line([]string{host, alias}, old) + "\n" + hash + " " + strings.TrimSpace(string(xssh.MarshalAuthorizedKey(old))) + "\n"
	if err := os.WriteFile(trust.path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := trust.verify(t.Context(), peer.String(), peer, next); err != nil {
		t.Fatal(err)
	}
	db, err := knownhosts.NewDB(trust.path)
	if err != nil {
		t.Fatal(err)
	}
	check := db.HostKeyCallback()
	if err := check(peer.String(), peer, next); err != nil {
		t.Errorf("new key: %v", err)
	}
	if err := check(alias+":22", peer, old); err != nil {
		t.Errorf("unchanged alias: %v", err)
	}
	if err := check(peer.String(), peer, old); !knownhosts.IsHostKeyChanged(err) {
		t.Errorf("old key: %v", err)
	}
}

func TestRecordPreservesResolvedAddressPin(t *testing.T) {
	t.Parallel()
	for _, policy := range []Policy{AcceptNew, Replace} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			trust := trust{path: filepath.Join(t.TempDir(), "kh"), policy: policy}
			old, next := publicKey(t), publicKey(t)
			peer := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 19), Port: 22}
			host := "switch.example:22"
			addrs := []string{peer.String()}
			if policy == Replace {
				addrs = append(addrs, host)
			}
			line := knownhosts.Line(addrs, old) + "\n"
			if err := os.WriteFile(trust.path, []byte(line), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := trust.verify(t.Context(), host, peer, next); err != nil {
				t.Fatal(err)
			}
			if err := trust.check(host, peer, next); err != nil {
				t.Fatal(err)
			}
			if err := trust.check(peer.String(), peer, old); err != nil {
				t.Fatalf("resolved address lost existing key: %v", err)
			}
			if err := trust.check(peer.String(), peer, next); !knownhosts.IsHostKeyChanged(err) {
				t.Fatalf("resolved address gained another key: %v", err)
			}
		})
	}
}

func TestConcurrentFirstUse(t *testing.T) {
	t.Parallel()
	trust := trust{path: filepath.Join(t.TempDir(), "kh"), policy: AcceptNew}
	peer := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 27), Port: 22}
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		key := publicKey(t)
		go func() {
			<-start
			results <- trust.verify(t.Context(), peer.String(), peer, key)
		}()
	}
	close(start)
	a, b := <-results, <-results
	if a == nil {
		a, b = b, a
	}
	if b != nil || failure.Reason(a) != "changed_host_key" {
		t.Fatalf("first-use handshakes: %v, %v", a, b)
	}
}
