package connector_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transfer"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/net-connector/vendors"
	"github.com/gatework/netops/v2/credential"
	"github.com/gatework/netops/v2/device"
	"github.com/gatework/netops/v2/failure"
	"github.com/gatework/netops/v2/secret"
)

// receiver is a transfer.Receiver whose upload "arrives" with fixed
// content.
type receiver struct {
	t      *testing.T
	data   string
	peer   netip.Addr
	stored string // optional replacement after the upload
	digest string // optional SHA-256 supplied by the receiver
}

func (r *receiver) Address() string { return "192.0.2.9" }

func (r *receiver) Reserve(label string, peer netip.Addr) (transfer.Reservation, error) {
	r.peer = peer
	return reservation{r: r, file: label + "-1.cfg"}, nil
}

type reservation struct {
	r    *receiver
	file string
}

func (v reservation) File() string { return v.file }
func (v reservation) Cancel()      {}
func (v reservation) Wait(context.Context) (transfer.Receipt, error) {
	p := filepath.Join(v.r.t.TempDir(), v.file)
	body := v.r.data
	if v.r.stored != "" {
		body = v.r.stored
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		return transfer.Receipt{}, err
	}
	return transfer.Receipt{File: v.file, Path: p, Bytes: int64(len(v.r.data)), SHA256: v.r.digest, Peer: v.r.peer}, nil
}

func tftpDialer(t *testing.T, rcv transfer.Receiver, script []step) *connector.Dialer {
	t.Helper()
	d, err := connector.NewDialer(connector.Options{
		Registry:    vendors.Builtin(),
		Credentials: credential.Static{Username: "admin", Password: secret.New("s3cret"), EnablePassword: secret.New("en4ble")},
		Transport:   connectortest.NewDialer(t, script),
		Timeout:     2 * time.Second,
		Receiver:    rcv,
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func iosExport(bytes string) []step {
	return []step{
		send("\r\nsw1#"),
		reply("terminal length 0\n", "terminal length 0\r\nsw1#"),
		reply("terminal width 511\n", "terminal width 511\r\nsw1#"),
		reply("copy running-config tftp:\n", "copy running-config tftp:\r\nAddress or name of remote host []? "),
		reply("192.0.2.9\n", "\r\nDestination filename [sw1-confg]? "),
		reply("sw1-1.cfg\n", "\r\n!!\r\n"+bytes+" bytes copied in 0.512 secs\r\nsw1#"),
		connectortest.Hangup("exit\n"),
	}
}

func TestBackupViaTFTP(t *testing.T) {
	t.Parallel()
	cfg := "hostname sw1\n!\nend\n"
	rcv := &receiver{t: t, data: cfg}
	d := tftpDialer(t, rcv, iosExport("19"))
	dv := dev("cisco_ios")
	dv.Name = "sw1"
	opErr, closeErr := d.Open(t.Context(), dv, func(ctx context.Context, s *connector.Session) error {
		if _, err := s.Backup(ctx, connector.BackupOptions{Via: connector.Via(255)}); code(err) != failure.CodeInvalid {
			t.Fatalf("unknown backup method: %v", err)
		}
		if _, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP, Timeout: -1}); code(err) != failure.CodeInvalid {
			t.Fatalf("negative backup timeout: %v", err)
		}
		b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP})
		if err == nil && (b.Text != cfg || b.Received == nil || b.Device.Values["bytes"] != "19") {
			t.Errorf("backup = %+v", b)
		}
		return err
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
	if rcv.peer != dv.Mgmt {
		t.Errorf("reserved for %v", rcv.peer)
	}
}

func TestSession_BackupRejectsEmptyUpload(t *testing.T) {
	t.Parallel()
	const prompt = "SG-6000(B)# "
	script := []step{
		send(prompt),
		reply("terminal length 0\n", "\r\n"+prompt),
		reply("export configuration startup to tftp server 192.0.2.9 vrouter mgt-vr backup-1.cfg\n",
			"Export ok, target file name backup-1.cfg\r\n"+prompt),
	}
	target := dev("hillstone")
	target.Name = "backup"
	d := tftpDialer(t, &receiver{t: t}, append(script, bye(t, target.Platform)...))
	opErr, closeErr := d.Open(t.Context(), target, func(ctx context.Context, s *connector.Session) error {
		b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP})
		if b.Device == nil || b.Received == nil || b.Received.Bytes != 0 || b.Text != "" {
			t.Fatalf("missing transfer evidence: %+v", b)
		}
		return err
	})
	if code(opErr) != failure.CodeIncomplete || failure.Reason(opErr) != "config_truncated" || closeErr != nil {
		t.Fatalf("empty upload: %v, close: %v", opErr, closeErr)
	}
}

func TestBackupSizeMismatch(t *testing.T) {
	t.Parallel()
	const body = "hostname sw1\n"
	sum := fmt.Sprintf("%X", sha256.Sum256([]byte(body)))
	for _, tc := range []struct{ name, count, stored, digest, reason string }{
		{name: "device size", count: "4123", reason: "size_mismatch"},
		{name: "device count overflow", count: "9223372036854775808", reason: "size_mismatch"},
		{name: "spool truncated", stored: "hostname", reason: "size_mismatch"},
		{name: "spool grew", stored: body + "!", reason: "size_mismatch"},
		{name: "spool changed at same size", stored: "hostname sw2\n", digest: sum, reason: "digest_mismatch"},
		{name: "malformed digest", digest: "ffff", reason: "digest_mismatch"},
		{name: "matching digest in uppercase", digest: sum},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			count := tc.count
			if count == "" {
				count = strconv.Itoa(len(body))
			}
			rcv := &receiver{t: t, data: body, stored: tc.stored, digest: tc.digest}
			d := tftpDialer(t, rcv, iosExport(count))
			dv := dev("cisco_ios")
			dv.Name = "sw1"
			opErr, closeErr := d.Open(t.Context(), dv, func(ctx context.Context, s *connector.Session) error {
				b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaTFTP})
				if tc.reason == "" && b.Text != body || tc.reason != "" && b.Text != "" {
					t.Fatalf("backup text = %q", b.Text)
				}
				return err
			})
			if closeErr != nil || (tc.reason == "" && opErr != nil) ||
				(tc.reason != "" && (code(opErr) != failure.CodeUnconfirmed || failure.Reason(opErr) != tc.reason)) {
				t.Fatalf("backup: %v, close: %v, want %q", opErr, closeErr, tc.reason)
			}
		})
	}
}

// fetching is a connectortest dialer whose devices also serve one file.
type fetching struct {
	*connectortest.Dialer
	data   string
	path   string
	target transport.Target
	extra  int64
}

func (f *fetching) Fetch(_ context.Context, target transport.Target, _ transport.Auth, path string, w io.Writer, _ int64) (int64, error) {
	f.path = path
	f.target = target
	n, err := io.WriteString(w, f.data)
	return int64(n) + f.extra, err
}

func TestSession_BackupVerifiesDownload(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, data, reason string
		extra              int64
		want               failure.Code
	}{
		{name: "empty", want: failure.CodeIncomplete, reason: "config_truncated"},
		{name: "inconsistent", data: "abc", extra: 39, want: failure.CodeUnconfirmed, reason: "size_mismatch"},
		{name: "over limit", data: strings.Repeat("a", 513), want: failure.CodeLimit, reason: "file_too_large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
			f := &fetching{Dialer: connectortest.NewDialer(t, script), data: tc.data, extra: tc.extra}
			o := options(t, f)
			o.MaxOutput = 512
			d, err := connector.NewDialer(o)
			if err != nil {
				t.Fatal(err)
			}
			s, err := d.Dial(t.Context(), dev("h3c"))
			if err != nil {
				t.Fatal(err)
			}
			opts := connector.BackupOptions{Via: connector.ViaSFTP, Path: "startup.cfg"}
			b, err := s.Backup(t.Context(), opts)
			if code(err) != tc.want || failure.Reason(err) != tc.reason || f.path != opts.Path {
				t.Errorf("download via %q: %v", f.path, err)
			}
			if b.Text != "" || b.Binary != nil || b.Received != nil {
				t.Error("incomplete download published as a backup")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			f.path = ""
			_, err = s.Backup(t.Context(), opts)
			if code(err) != failure.CodeClosed || failure.Reason(err) != string(terminal.ReasonDesynced) || f.path != "" {
				t.Fatalf("closed session attempted download via %q: %v", f.path, err)
			}
		})
	}
}

func TestBackupViaSFTP(t *testing.T) {
	t.Parallel()
	cfg := "#\n sysname core-1\n#\nreturn\n"
	f := &fetching{Dialer: connectortest.NewDialer(t, append(append([]step{}, h3cLogin...), connectortest.Hangup("quit\n"))), data: cfg}
	o := options(t, connectortest.NewDialer(t))
	var transportCalls, portCalls int
	o.TransportFor = func(device.Device) transport.Dialer {
		transportCalls++
		return transport.Retrying{Dialer: f}
	}
	o.PortFor = func(device.Device) int {
		portCalls++
		return 2222
	}
	d, _ := connector.NewDialer(o)
	opErr, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		if _, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaSFTP, Path: "flash:/a b.cfg"}); code(err) != failure.CodeInvalid {
			t.Errorf("unsafe path: %v", err)
		}
		b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaSFTP, Path: "flash:/startup.cfg"})
		if err == nil && (b.Text != cfg || b.Received.Bytes != int64(len(cfg)) || len(b.Received.SHA256) != 64) {
			t.Errorf("backup = %+v", b)
		}
		if err != nil {
			return err
		}
		f.data = "A\x00B"
		b, err = s.Backup(ctx, connector.BackupOptions{Via: connector.ViaSFTP, Path: "flash:/startup.cfg"})
		if err == nil && (string(b.Binary) != f.data || b.Text != "") {
			t.Error("binary SFTP backup lost its payload")
		}
		return err
	})
	if opErr != nil || closeErr != nil || f.path != "flash:/startup.cfg" {
		t.Fatal(opErr, closeErr, f.path)
	}
	if transportCalls != 1 || portCalls != 1 || f.target != (transport.Target{Host: dev("h3c").Mgmt.String(), Port: 2222}) {
		t.Fatalf("selection calls=%d/%d, pull target=%+v", transportCalls, portCalls, f.target)
	}
}

func TestBackupBindsFetcherToSuccessfulRoute(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
	primary := &fetching{data: "wrong route"}
	secondary := &fetching{Dialer: connectortest.NewDialer(t, script), data: "expected route"}
	failed := struct {
		refusing
		transport.Fetcher
	}{refusing{failure.CodeUnreachable}, primary}
	route := transport.Retrying{Dialer: &transport.Fallback{Primary: failed, Secondary: secondary}}
	d, err := connector.NewDialer(options(t, route))
	if err != nil {
		t.Fatal(err)
	}
	opErr, closeErr := d.Open(t.Context(), dev("h3c"), func(ctx context.Context, s *connector.Session) error {
		b, err := s.Backup(ctx, connector.BackupOptions{Via: connector.ViaSFTP, Path: "startup.cfg"})
		if err == nil && (b.Text != secondary.data || primary.path != "" || secondary.path != "startup.cfg") {
			t.Error("download used a route that did not open the CLI")
		}
		return err
	})
	if opErr != nil || closeErr != nil {
		t.Fatal(opErr, closeErr)
	}
}
