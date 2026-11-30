package ssh_test

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gssh "github.com/gliderlabs/ssh"
	"github.com/pkg/sftp"

	"github.com/gatework/net-connector/transport/ssh"
	"github.com/gatework/netops/failure"
)

// sftpServer serves dir read-only over the SFTP subsystem; sftp=false
// runs an SSH server without it.
func sftpServer(t *testing.T, key gssh.Signer, dir string, withSFTP bool) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &gssh.Server{
		HostSigners:     []gssh.Signer{key},
		PasswordHandler: func(_ gssh.Context, pw string) bool { return pw == "s3cret" },
		Handler:         func(gssh.Session) {},
	}
	if withSFTP {
		srv.SubsystemHandlers = map[string]gssh.SubsystemHandler{"sftp": func(sess gssh.Session) {
			s, err := sftp.NewServer(sess, sftp.ReadOnly(), sftp.WithServerWorkingDirectory(dir))
			if err != nil {
				return
			}
			_ = s.Serve()
			_ = s.Close()
		}}
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

// scpServer serves files of dir through "scp -f <name>" only.
func scpServer(t *testing.T, key gssh.Signer, dir string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &gssh.Server{
		HostSigners:     []gssh.Signer{key},
		PasswordHandler: func(_ gssh.Context, pw string) bool { return pw == "s3cret" },
		Handler: func(sess gssh.Session) {
			cmd := sess.Command()
			if len(cmd) != 3 || cmd[0] != "scp" || cmd[1] != "-f" {
				_ = sess.Exit(1)
				return
			}
			ack := make([]byte, 1)
			if _, err := io.ReadFull(sess, ack); err != nil {
				return
			}
			name := cmd[2][strings.LastIndexAny(cmd[2], ":/")+1:] // drop "flash:" and directories
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				_, _ = io.WriteString(sess, "\x01scp: "+cmd[2]+": No such file or directory\n")
				_ = sess.Exit(1)
				return
			}
			_, _ = fmt.Fprintf(sess, "C0644 %d %s\n", len(data), name)
			if _, err := io.ReadFull(sess, ack); err != nil {
				return
			}
			_, _ = sess.Write(append(data, 0))
			_, _ = io.ReadFull(sess, ack)
			_ = sess.Exit(0)
		},
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

func TestFetchSCP(t *testing.T) {
	t.Parallel()
	key := signer(t)
	dir := t.TempDir()
	cfg := bytes.Repeat([]byte("hostname sw1\n!\n"), 3000)
	if err := os.WriteFile(filepath.Join(dir, "startup-config"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	addr := scpServer(t, key, dir)
	d, _ := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew})
	var buf bytes.Buffer
	n, err := d.Fetch(t.Context(), target(addr), auth, "nvram:startup-config", &buf, 1<<20)
	if err != nil || n != int64(len(cfg)) || !bytes.Equal(buf.Bytes(), cfg) {
		t.Fatalf("fetch %d bytes, %v", n, err)
	}
	if _, err := d.Fetch(t.Context(), target(addr), auth, "nvram:startup-config", &bytes.Buffer{}, 100); failure.Primary(err) != failure.CodeLimit {
		t.Errorf("limit: %v", err)
	}
	if _, err := d.Fetch(t.Context(), target(addr), auth, "flash:missing", &bytes.Buffer{}, 100); failure.Reason(err) != "file_missing" || strings.Contains(err.Error(), "No such") {
		t.Errorf("missing: %v", err)
	}
	if _, err := d.Fetch(t.Context(), target(addr), auth, "a;reload", &bytes.Buffer{}, 100); failure.Primary(err) != failure.CodeInvalid {
		t.Errorf("unsafe path: %v", err)
	}
}

func TestFetch(t *testing.T) {
	t.Parallel()
	key := signer(t)
	dir := t.TempDir()
	cfg := bytes.Repeat([]byte("interface GigabitEthernet1/0/1\n"), 4000)
	if err := os.WriteFile(filepath.Join(dir, "startup.cfg"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	addr := sftpServer(t, key, dir, true)
	d, err := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	n, err := d.Fetch(t.Context(), target(addr), auth, "startup.cfg", &buf, 1<<20)
	if err != nil || n != int64(len(cfg)) || !bytes.Equal(buf.Bytes(), cfg) {
		t.Fatalf("fetch %d bytes, %v", n, err)
	}
	if _, err := d.Fetch(t.Context(), target(addr), auth, "startup.cfg", &bytes.Buffer{}, 1024); failure.Primary(err) != failure.CodeLimit {
		t.Errorf("limit: %v", err)
	}
	if _, err := d.Fetch(t.Context(), target(addr), auth, "missing.cfg", &bytes.Buffer{}, 1024); failure.Reason(err) != "file_missing" {
		t.Errorf("missing: %v", err)
	}
	none := sftpServer(t, key, dir, false)
	d2, _ := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew})
	if _, err := d2.Fetch(t.Context(), target(none), auth, "startup.cfg", &bytes.Buffer{}, 1024); failure.Reason(err) != "no_file_transfer" {
		t.Errorf("no subsystem: %v", err)
	}
}
