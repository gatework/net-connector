package connector_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/v2/credential"
	"github.com/gatework/netops/v2/device"
	"github.com/gatework/netops/v2/failure"
)

type lookupFunc func(context.Context, device.Device) (credential.Credentials, error)

func (f lookupFunc) Lookup(ctx context.Context, dev device.Device) (credential.Credentials, error) {
	return f(ctx, dev)
}

func TestCredentialBoundary(t *testing.T) {
	t.Parallel()
	const private = "private-marker"
	for _, tc := range []struct {
		err  error
		want failure.Code
	}{
		{context.Canceled, failure.CodeCancelled},
		{context.DeadlineExceeded, failure.CodeTimeout},
		{failure.New(failure.CodeAuth, private).Because(private), failure.CodeAuth},
		{errors.New(private), failure.CodeNoCreds},
	} {
		t.Run(string(tc.want), func(t *testing.T) {
			t.Parallel()
			provider := lookupFunc(func(_ context.Context, d device.Device) (credential.Credentials, error) {
				d.Labels["site"] = "altered"
				return credential.Credentials{}, fmt.Errorf("%s: %w", private, tc.err)
			})
			o := options(t, connectortest.NewDialer(t))
			o.Credentials = provider
			d, err := connector.NewDialer(o)
			if err != nil {
				t.Fatal(err)
			}
			target := dev("h3c")
			target.Labels = map[string]string{"site": "original"}
			if err := d.CheckCredentials(t.Context(), target); code(err) != tc.want || !errors.Is(err, tc.err) || target.Labels["site"] != "original" {
				t.Fatal("credential lookup changed caller inventory")
			}
			_, err = d.Dial(t.Context(), target)
			if code(err) != tc.want || !errors.Is(err, tc.err) || failure.Reason(err) != "" ||
				strings.Contains(fmt.Sprintf("%v %#v", err, err), private) {
				t.Fatal("credential error leaked text or lost cause or classification")
			}
		})
	}
}

func TestDialerTypedNilDependencies(t *testing.T) {
	t.Parallel()
	var tr *connectortest.Dialer
	var provider *credential.Static
	o := options(t, tr)
	if _, err := connector.NewDialer(o); code(err) != failure.CodeInvalid {
		t.Fatalf("missing transport: %v", err)
	}
	o = options(t, connectortest.NewDialer(t, append(slices.Clone(h3cLogin), connectortest.Hangup("quit\n"))))
	valid := o.Credentials
	o.Credentials = provider
	if _, err := connector.NewDialer(o); code(err) != failure.CodeInvalid {
		t.Fatalf("missing credentials: %v", err)
	}
	o.Credentials = valid
	o.TransportFor = func(device.Device) transport.Dialer { return tr }
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Dial(t.Context(), dev("h3c"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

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
	// Detect builds a merged grammar before waiting for a slot. Only
	// advance the deadline when both probes are actually blocked.
	synctest.Test(t, testMappedIPv4SharesDeviceLimit)
}

func testMappedIPv4SharesDeviceLimit(t *testing.T) {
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
	var probes sync.WaitGroup
	for _, op := range []string{"dial", "detect"} {
		probes.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			var err error
			if op == "dial" {
				_, err = d.Dial(ctx, target)
			} else {
				_, err = d.Detect(ctx, target)
			}
			if code(err) != failure.CodeBusy || failure.Reason(err) != "per_device_limit" || !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s mapped address: %v", op, err)
			}
		})
	}
	probes.Wait()
}

func TestInvalidRouteDoesNotLookupCredentials(t *testing.T) {
	t.Parallel()
	for _, port := range []int{-1, 65536} {
		o := options(t, connectortest.NewDialer(t))
		o.Port = port
		if _, err := connector.NewDialer(o); code(err) != failure.CodeInvalid {
			t.Errorf("invalid static port %d: %v", port, err)
		}
		o.Port = 22
		o.PortFor = func(device.Device) int { return port }
		lookups := 0
		o.Credentials = lookupFunc(func(context.Context, device.Device) (credential.Credentials, error) {
			lookups++
			return credential.Credentials{}, errors.New("unexpected lookup")
		})
		d, err := connector.NewDialer(o)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Dial(t.Context(), dev("h3c")); code(err) != failure.CodeInvalid || lookups != 0 {
			t.Errorf("invalid route %d: error=%v lookups=%d", port, err, lookups)
		}
		if _, err := d.Detect(t.Context(), dev("")); code(err) != failure.CodeInvalid || lookups != 0 {
			t.Errorf("invalid probe %d: error=%v lookups=%d", port, err, lookups)
		}
	}
}

func TestRouteCallbacksReceiveIndependentDevices(t *testing.T) {
	t.Parallel()
	o := options(t, refusing{failure.CodeUnreachable})
	o.TransportFor = func(d device.Device) transport.Dialer {
		d.Labels["site"] = "changed by transport"
		return nil
	}
	o.PortFor = func(d device.Device) int {
		if d.Labels["site"] != "original" {
			t.Error("transport callback changed the port selection")
		}
		d.Labels["site"] = "changed by port"
		return 22
	}
	provider := o.Credentials
	o.Credentials = lookupFunc(func(ctx context.Context, d device.Device) (credential.Credentials, error) {
		if d.Labels["site"] != "original" {
			t.Error("route callback changed credential selection")
		}
		return provider.Lookup(ctx, d)
	})
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	target := dev("h3c")
	target.Labels = map[string]string{"site": "original"}
	if _, err := d.Dial(t.Context(), target); code(err) != failure.CodeUnreachable {
		t.Fatal(err)
	}
	if _, err := d.Detect(t.Context(), target); code(err) != failure.CodeUnreachable {
		t.Fatal(err)
	}
	if target.Labels["site"] != "original" {
		t.Error("route callback changed caller inventory")
	}
}
