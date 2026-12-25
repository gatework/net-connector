package connector_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/device"
	"github.com/gatework/netops/failure"
)

type emptyTransport struct{ stream io.ReadWriteCloser }

func (d emptyTransport) Dial(context.Context, transport.Target, transport.Auth, transport.Window) (transport.Connection, error) {
	return transport.Connection{Stream: d.stream}, nil
}

func TestDialer_InvalidStreamReleasesSlot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		stream io.ReadWriteCloser
	}{
		{name: "nil"},
		{name: "typed nil", stream: (*net.TCPConn)(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
			o := options(t, connectortest.NewDialer(t, script))
			o.PerDevice = 1
			first := true
			o.TransportFor = func(device.Device) transport.Dialer {
				if first {
					first = false
					return emptyTransport{stream: tc.stream}
				}
				return nil
			}
			d, err := connector.NewDialer(o)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if _, err := d.Dial(ctx, dev("h3c")); code(err) != failure.CodeInternal || failure.Reason(err) != string(terminal.ReasonNilStream) {
				t.Fatalf("bad stream: %v", err)
			}
			s, err := d.Dial(ctx, dev("h3c"))
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDialer_MappedIPv4SharesDeviceLimit(t *testing.T) {
	t.Parallel()
	script := append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))
	o := options(t, connectortest.NewDialer(t, script))
	o.PerDevice = 1
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	target := dev("h3c")
	s, err := d.Dial(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the only slot occupied until both parallel probes have finished.
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	target.Mgmt = netip.AddrFrom16(target.Mgmt.As16())
	for _, op := range []string{"dial", "detect"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			var err error
			if op == "dial" {
				_, err = d.Dial(ctx, target)
			} else {
				_, err = d.Detect(ctx, target)
			}
			if code(err) != failure.CodeBusy || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("mapped address: %v", err)
			}
		})
	}
}
