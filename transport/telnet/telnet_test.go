package telnet_test

import (
	"context"
	"errors"
	"io"
	"net"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/gatework/net-connector/transport"
	"github.com/gatework/net-connector/transport/telnet"
	"github.com/gatework/netops/v2/failure"
)

func TestNegotiationAndData(t *testing.T) {
	t.Parallel()
	client, server := net.Pipe()
	defer server.Close()
	c := telnet.NewConn(client, transport.Window{Width: 511, Height: 24})
	defer c.Close()

	go func() {
		// WILL ECHO, DO NAWS, DO TTYPE, DO LINEMODE, then data with an
		// escaped 255 and a TTYPE SEND subnegotiation.
		_, _ = server.Write([]byte{255, 251, 1, 255, 253, 31, 255, 253, 24, 255, 253, 34})
		_, _ = server.Write([]byte("Username:\xff\xff"))
		_, _ = server.Write([]byte{255, 250, 24, 1, 255, 240})
	}()
	answers := make(chan []byte, 1)
	go func() {
		want := []byte{
			255, 253, 1, // DO ECHO
			255, 251, 31, 255, 250, 31, 1, 255, 255, 0, 24, 255, 240, // WILL NAWS + size
			255, 251, 24, // WILL TTYPE
			255, 252, 34, // WONT LINEMODE
			255, 250, 24, 0, 'v', 't', '1', '0', '0', 255, 240, // TTYPE IS vt100
		}
		got := make([]byte, len(want))
		_ = server.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.ReadFull(server, got)
		answers <- got
		answers <- want
	}()
	buf := make([]byte, 64)
	var data []byte
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	for len(data) < len("Username:\xff") {
		n, err := c.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, buf[:n]...)
	}
	if string(data) != "Username:\xff" {
		t.Errorf("data = %q", data)
	}
	// Drain the TTYPE subnegotiation so its answer is sent.
	go func() { _, _ = c.Read(buf) }()
	got, want := <-answers, <-answers
	if string(got) != string(want) {
		t.Errorf("negotiation = %v\nwant          %v", got, want)
	}
}

func TestWriteEscapesIAC(t *testing.T) {
	t.Parallel()
	client, server := net.Pipe()
	defer server.Close()
	c := telnet.NewConn(client, transport.Window{})
	defer c.Close()
	go func() { _, _ = c.Write([]byte{'a', 255, 'b'}) }()
	got := make([]byte, 4)
	_ = server.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(server, got); err != nil || string(got) != "a\xff\xffb" {
		t.Fatalf("%q %v", got, err)
	}
}

type partialConn struct {
	net.Conn
	n   int
	err error
}

func (c partialConn) Write([]byte) (int, error) { return c.n, c.err }

func TestConn_PartialWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, data string
		wire, want int
		err        error
	}{
		{name: "plain", data: "abc", wire: 2, want: 2, err: io.ErrClosedPipe},
		{name: "inside escape", data: "a\xffb", wire: 2, want: 1, err: io.ErrClosedPipe},
		{name: "after escape", data: "a\xffb", wire: 3, want: 2, err: io.ErrClosedPipe},
		{name: "complete with error", data: "a\xffb", wire: 4, want: 3, err: io.ErrClosedPipe},
		{name: "short without error", data: "abc", wire: 1, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := telnet.NewConn(partialConn{n: tc.wire, err: tc.err}, transport.Window{})
			wantErr := tc.err
			if wantErr == nil {
				wantErr = io.ErrShortWrite
			}
			if n, err := c.Write([]byte(tc.data)); n != tc.want || !errors.Is(err, wantErr) {
				t.Fatalf("write = %d, %v, want %d, %v", n, err, tc.want, wantErr)
			}
		})
	}
}

func TestConn_EmptyRead(t *testing.T) {
	t.Parallel()
	client, server := net.Pipe()
	defer server.Close()
	c := telnet.NewConn(client, transport.Window{})
	defer c.Close()
	if err := client.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := io.WriteString(server, "X")
		done <- err
	}()
	if n, err := c.Read(nil); n != 0 || err != nil {
		t.Fatalf("empty read = %d, %v", n, err)
	}
	var buf [1]byte
	if n, err := c.Read(buf[:]); n != 1 || err != nil || buf[0] != 'X' {
		t.Fatalf("read after empty buffer = %d, %q, %v", n, buf, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestConnectedObserverExitClosesSocket(t *testing.T) {
	t.Parallel()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	endpoint := ln.Addr().(*net.TCPAddr)
	d := telnet.New(telnet.Options{Timeout: 3 * time.Second})
	ctx := transport.WithTrace(t.Context(), func(_ context.Context, e transport.Event) {
		if e.Kind == transport.EventConnected {
			runtime.Goexit()
		}
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := d.Dial(ctx, transport.Target{Host: endpoint.IP.String(), Port: endpoint.Port}, transport.Auth{}, transport.Window{})
		if conn.Stream != nil {
			_ = conn.Stream.Close()
		}
		t.Errorf("observer returned: %v", err)
	}()
	<-done
	_ = ln.SetDeadline(time.Now().Add(3 * time.Second))
	peer, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("socket left open: %v", err)
	}
}

func TestDialer_DialLeavesPasswordForLogin(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	endpoint, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatal("expected TCP listener")
	}
	var events []transport.Event
	ctx := transport.WithTrace(t.Context(), func(_ context.Context, ev transport.Event) {
		events = append(events, ev)
	})
	d := telnet.New(telnet.Options{Timeout: 5 * time.Second})
	conn, err := d.Dial(ctx, transport.Target{Host: endpoint.IP.String(), Port: endpoint.Port}, transport.Auth{}, transport.Window{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Stream.Close()
	want := []transport.Event{
		{Kind: transport.EventAttempt, Protocol: transport.ProtocolTelnet, Attempt: 1},
		{Kind: transport.EventConnected, Protocol: transport.ProtocolTelnet, Attempt: 1},
	}
	if conn.PasswordUsed || !slices.Equal(events, want) {
		t.Fatalf("password used=%t, trace=%+v", conn.PasswordUsed, events)
	}
}

func TestNegativeTimeout(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	d := telnet.New(telnet.Options{Timeout: -1})
	_, err := d.Dial(ctx, transport.Target{}, transport.Auth{}, transport.Window{})
	if failure.Primary(err) != failure.CodeInvalid {
		t.Fatalf("negative timeout: %v", err)
	}
}
