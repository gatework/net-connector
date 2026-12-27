package ssh

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/skeema/knownhosts"
	xssh "golang.org/x/crypto/ssh"
	xhosts "golang.org/x/crypto/ssh/knownhosts"

	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/store/disk"
)

// Policy decides how unknown and changed host keys are handled.
type Policy string

// Host key policies.
const (
	// Strict accepts only keys already in known_hosts.
	Strict Policy = "strict"
	// AcceptNew records the key of a host seen for the first time and
	// rejects a changed key.
	AcceptNew Policy = "accept-new"
	// Replace also replaces a changed key. It needs an explicit
	// known_hosts file dedicated to the tool.
	Replace Policy = "replace"
)

func (p Policy) valid() bool { return p == Strict || p == AcceptNew || p == Replace }

// trust verifies host keys against a known_hosts file, re-reading it on
// every handshake so concurrent tools and edits are honored.
type trust struct {
	path   string
	policy Policy
}

func (t *trust) db() (*knownhosts.HostKeyDB, error) {
	db, err := knownhosts.NewDB(t.path)
	if errors.Is(err, fs.ErrNotExist) {
		return knownhosts.NewDB(os.DevNull)
	}
	return db, err
}

// algorithms returns the host key algorithms of keys already known for
// addr, so a known host negotiates a key it can be verified with.
func (t *trust) algorithms(addr string, legacy bool) []string {
	db, err := t.db()
	if err != nil {
		return nil
	}
	preferred := db.HostKeyAlgorithms(addr)
	if len(preferred) == 0 {
		if !legacy {
			return nil // x/crypto defaults for a new host
		}
	} else if t.policy != Replace {
		return preferred
	}
	// A replacement can change key type. Prefer existing pins while allowing
	// a new type to reach the verification callback.
	allowed := xssh.SupportedAlgorithms().HostKeys
	if legacy {
		allowed = append(allowed, xssh.InsecureAlgorithms().HostKeys...)
	}
	for _, algo := range allowed {
		if !slices.Contains(preferred, algo) {
			preferred = append(preferred, algo)
		}
	}
	return preferred
}

func (t *trust) verify(ctx context.Context, hostname string, remote net.Addr, key xssh.PublicKey) error {
	err := t.check(hostname, remote, key)
	if t.policy != Strict && knownhosts.IsHostUnknown(err) || t.policy == Replace && knownhosts.IsHostKeyChanged(err) {
		return t.record(ctx, hostname, remote, key)
	}
	return trustError(err)
}

func (t *trust) check(hostname string, remote net.Addr, key xssh.PublicKey) error {
	db, err := t.db()
	if err != nil {
		return err
	}
	return db.HostKeyCallback()(hostname, remote, key)
}

func trustError(err error) error {
	if err == nil {
		return nil
	}
	reason := "host_key_verification"
	switch {
	case knownhosts.IsHostUnknown(err):
		reason = "unknown_host_key"
	case knownhosts.IsHostKeyChanged(err):
		reason = "changed_host_key"
	}
	return failure.Wrap(failure.CodeHostKey, "ssh: host key", err).Because(reason)
}

// record rechecks trust while holding the same cross-process lock as the
// update. A concurrent first connection may have pinned a different key.
func (t *trust) record(ctx context.Context, hostname string, remote net.Addr, key xssh.PublicKey) error {
	if err := disk.PrepareDir(filepath.Dir(t.path)); err != nil {
		return trustError(err)
	}
	lock, err := disk.Lock(ctx, t.path+".lock", 0)
	if err != nil {
		return trustError(err)
	}
	defer func() { _ = lock.Close() }()

	db, err := t.db()
	if err != nil {
		return trustError(err)
	}
	check := db.HostKeyCallback()
	current := check(hostname, remote, key)
	if current == nil {
		return nil
	}
	if !knownhosts.IsHostUnknown(current) && !(t.policy == Replace && knownhosts.IsHostKeyChanged(current)) {
		return trustError(current)
	}
	body, _, err := disk.ReadFile(ctx, t.path, 16<<20)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return trustError(err)
	}
	if changed, ok := errors.AsType[*xhosts.KeyError](current); ok && len(changed.Want) > 0 {
		body, err = removeHost(body, knownhosts.Normalize(hostname), changed.Want)
		if err != nil {
			return err
		}
	}
	// WriteKnownHost also pins the resolved address. A separately trusted
	// address can serve multiple names and must keep its original key set.
	if hostname != remote.String() {
		if err := check(remote.String(), remote, key); err != nil && !knownhosts.IsHostUnknown(err) {
			remote = &net.TCPAddr{IP: net.IPv4zero}
		}
	}
	var line bytes.Buffer
	if err := knownhosts.WriteKnownHost(&line, hostname, remote, key); err != nil {
		return trustError(err)
	}
	if len(body) > 0 && body[len(body)-1] != '\n' {
		body = append(body, '\n')
	}
	_, err = disk.WriteFile(ctx, t.path, append(body, line.Bytes()...))
	return trustError(err)
}

// removeHost rewrites only entries that the known_hosts verifier matched,
// including salted hashes. Each wildcard keeps its scope for other hosts.
func removeHost(body []byte, host string, matches []xhosts.KnownKey) ([]byte, error) {
	matched := make(map[int]bool, len(matches))
	for _, k := range matches {
		matched[k.Line] = true
	}
	var out bytes.Buffer
	lineNumber := 0
	for line := range bytes.SplitAfterSeq(body, []byte("\n")) {
		lineNumber++
		if !matched[lineNumber] {
			out.Write(line)
			continue
		}
		fields := bytes.Fields(line)
		if len(fields) < 3 || fields[0][0] == '@' {
			return nil, failure.New(failure.CodeHostKey, "ssh: replace").Because("shared_host_key")
		}
		hosts := string(fields[0])
		if strings.HasPrefix(hosts, "|") {
			continue
		}
		aliases := strings.Split(hosts, ",")
		aliases = slices.DeleteFunc(aliases, func(a string) bool { return knownhosts.Normalize(a) == host })
		if len(aliases) == 0 {
			continue
		}
		if strings.ContainsAny(strings.Join(aliases, ","), "*?") {
			aliases = append([]string{"!" + host}, aliases...)
		}
		out.Write(bytes.Replace(line, fields[0], []byte(strings.Join(aliases, ",")), 1))
	}
	return out.Bytes(), nil
}
