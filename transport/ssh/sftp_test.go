package ssh_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"github.com/pkg/sftp"

	"github.com/gatework/net-connector/transport/ssh"
	"github.com/gatework/netops/v2/failure"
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

type finalWriteError struct{ err error }

func (w finalWriteError) Write(p []byte) (int, error) { return len(p), w.err }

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
	// The writer can accept the final bytes and still report a flush failure.
	if err := os.WriteFile(filepath.Join(dir, "small"), []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	fault := errors.New("flush failed")
	n, err = d.Fetch(t.Context(), target(addr), auth, "small", finalWriteError{err: fault}, 3)
	if n != 3 || failure.Primary(err) != failure.CodeIncomplete || !errors.Is(err, fault) {
		t.Fatalf("failed flush: %d bytes, %v", n, err)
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
	if _, err := d.Fetch(t.Context(), target(addr), auth, "missing.cfg", &bytes.Buffer{}, 1024); failure.Reason(err) != "file_missing" {
		t.Errorf("missing: %v", err)
	}
	none := sftpServer(t, key, dir, false)
	d2, _ := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew})
	if _, err := d2.Fetch(t.Context(), target(none), auth, "startup.cfg", &bytes.Buffer{}, 1024); failure.Reason(err) != "no_file_transfer" {
		t.Errorf("no subsystem: %v", err)
	}
}

func TestDialer_FetchNilWriter(t *testing.T) {
	t.Parallel()
	d, err := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, w := range []io.Writer{nil, (*bytes.Buffer)(nil)} {
		if n, err := d.Fetch(ctx, target("127.0.0.1:1"), auth, "startup.cfg", w, 3); n != 0 || failure.Primary(err) != failure.CodeInvalid {
			t.Fatalf("writer %T reached dial: %d bytes, %v", w, n, err)
		}
	}
}

type failingCloseFiles struct{}

func (failingCloseFiles) Fileread(*sftp.Request) (io.ReaderAt, error) {
	return failingCloseFile{strings.NewReader("abc")}, nil
}

type failingCloseFile struct{ *strings.Reader }

func (failingCloseFile) Close() error { return errors.New("private-remote-close-error") }

func TestDialer_FetchRemoteCloseFailure(t *testing.T) {
	t.Parallel()
	srv := start(t, signer(t), func(s *gssh.Server) {
		s.SubsystemHandlers = map[string]gssh.SubsystemHandler{"sftp": func(sess gssh.Session) {
			sc := sftp.NewRequestServer(sess, sftp.Handlers{FileGet: failingCloseFiles{}})
			_ = sc.Serve()
			_ = sc.Close()
		}}
	})
	d, err := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		limit  int64
		want   string
		code   failure.Code
		reason string
	}{
		{2, "ab", failure.CodeLimit, "file_too_large"},
		{3, "abc", failure.CodeIncomplete, "transfer_failed"},
		{4, "abc", failure.CodeIncomplete, "transfer_failed"},
	} {
		var buf bytes.Buffer
		n, err := d.Fetch(t.Context(), target(srv.addr), auth, "startup.cfg", &buf, tc.limit)
		if n != int64(len(tc.want)) || buf.String() != tc.want || failure.Primary(err) != tc.code ||
			failure.Reason(err) != tc.reason || strings.Contains(err.Error(), "private-remote-close-error") {
			t.Errorf("limit %d: got %d bytes, body %q, err %v", tc.limit, n, buf.String(), err)
		}
	}
}

func TestDialer_FetchLimit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "startup.cfg"), []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	addr := sftpServer(t, signer(t), dir, true)
	d, err := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name  string
		limit int64
		want  string
		code  failure.Code
	}{
		{name: "over", limit: 2, want: "ab", code: failure.CodeLimit},
		{name: "exact", limit: 3, want: "abc"},
		{name: "maximum", limit: math.MaxInt64, want: "abc"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			n, err := d.Fetch(t.Context(), target(addr), auth, "startup.cfg", &buf, tt.limit)
			if failure.Primary(err) != tt.code || n != int64(len(tt.want)) || buf.String() != tt.want {
				t.Fatalf("copied %d bytes, got %q, err %v", n, buf.String(), err)
			}
		})
	}
}

// heldChannel keeps the server's output open after the client sends EOF.
type heldChannel struct{ io.ReadWriter }

func (heldChannel) Close() error { return nil }

func TestDialer_FetchCancellationDuringClose(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "startup.cfg"), []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	srv := start(t, signer(t), func(s *gssh.Server) {
		s.SubsystemHandlers = map[string]gssh.SubsystemHandler{"sftp": func(sess gssh.Session) {
			sc, err := sftp.NewServer(heldChannel{sess}, sftp.ReadOnly(), sftp.WithServerWorkingDirectory(dir))
			if err != nil {
				t.Error(err)
				return
			}
			_ = sc.Serve()
			_ = sc.Close()
			cancel()
			<-release
		}}
	})
	d, err := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew})
	if err != nil {
		t.Fatal(err)
	}
	n, err := d.Fetch(ctx, target(srv.addr), auth, "startup.cfg", io.Discard, 1024)
	if n != 3 || failure.Primary(err) != failure.CodeCancelled || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled close: %d bytes, %v", n, err)
	}
}

func TestDialer_FetchCancellation(t *testing.T) {
	t.Parallel()
	for _, protocol := range []string{"sftp", "scp"} {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			release := make(chan struct{})
			defer close(release)
			// Cancel with an outstanding protocol read, before any file data.
			block := func(gssh.Session) {
				cancel()
				<-release
			}
			srv := start(t, signer(t), func(s *gssh.Server) {
				if protocol == "sftp" {
					s.SubsystemHandlers = map[string]gssh.SubsystemHandler{"sftp": block}
				} else {
					s.Handler = block
				}
			})
			d, err := ssh.New(ssh.Options{KnownHosts: filepath.Join(t.TempDir(), "kh"), HostKeys: ssh.AcceptNew})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := d.Fetch(ctx, target(srv.addr), auth, "startup.cfg", io.Discard, 1024)
				done <- err
			}()
			select {
			case err := <-done:
				if failure.Primary(err) != failure.CodeCancelled || !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled fetch returned %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("fetch did not stop after cancellation")
			}
		})
	}
}
