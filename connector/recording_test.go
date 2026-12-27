package connector_test

import (
	"context"
	"errors"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gatework/expect"
	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/connectortest"
	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/v2/device"
	"github.com/gatework/netops/v2/failure"
)

type abortRecording struct {
	open, close func()
	exitOn      string
	closes      int
}

func (*abortRecording) Received([]byte) error { return nil }

func (r *abortRecording) Sent(p []byte) error {
	if r.exitOn != "" && string(p) == r.exitOn {
		runtime.Goexit()
	}
	return nil
}

func (r *abortRecording) Close() error {
	r.closes++
	if r.close != nil {
		r.close()
	}
	return nil
}

type recordingStream struct {
	io.ReadWriteCloser
	closes int
}

func (s *recordingStream) Close() error {
	s.closes++
	return s.ReadWriteCloser.Close()
}

var recordingScript = append(slices.Clone(h3cLogin),
	reply("display clock\n", "display clock\r\n10:00\r\n<core-1>"),
	connectortest.Hangup("quit\n"))

// The first dial injects a failing recorder. The second must acquire the
// same device slot and complete a normal session.
func recordingDialer(t *testing.T, script []step, r *abortRecording) (*connector.Dialer, func()) {
	t.Helper()
	stream, _ := connectortest.Start(t, script...)
	first := &recordingStream{ReadWriteCloser: stream}
	o := options(t, connectortest.NewDialer(t, recordingScript))
	o.PerDevice = 1
	o.Preparation = map[string][]string{"h3c": {"display clock"}}
	retry := false
	o.TransportFor = func(device.Device) transport.Dialer {
		if retry {
			return nil
		}
		return emptyTransport{stream: first}
	}
	o.Recorder = func(string) (terminal.Recording, error) {
		if retry {
			return closeFaultSink{}, nil
		}
		if r.open != nil {
			r.open()
		}
		return r, nil
	}
	d, err := connector.NewDialer(o)
	if err != nil {
		t.Fatal(err)
	}
	return d, func() {
		t.Helper()
		if first.closes != 1 || r.closes > 1 || (r.closes == 0) != (r.open != nil) {
			t.Fatalf("transport closes %d, recording closes %d", first.closes, r.closes)
		}
		retry = true
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		s, err := d.Dial(ctx, dev("h3c"))
		if err != nil {
			t.Fatalf("second dial: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRecorder_AbortedLifecycle(t *testing.T) {
	t.Parallel()
	for _, kind := range []expect.CallbackFailure{expect.CallbackPanicked, expect.CallbackExited} {
		for _, phase := range []string{"open", "close"} {
			t.Run(phase+"/"+string(kind), func(t *testing.T) {
				t.Parallel()
				abort := func() {
					if kind == expect.CallbackExited {
						runtime.Goexit()
					}
					panic("private payload")
				}
				r := &abortRecording{}
				script, want := recordingScript, failure.CodeClosed
				if phase == "open" {
					r.open, script, want = abort, nil, failure.CodeInternal
				} else {
					r.close = abort
				}
				d, check := recordingDialer(t, script, r)
				op, closeErr := d.Open(t.Context(), dev("h3c"), func(context.Context, *connector.Session) error { return nil })
				err := errors.Join(op, closeErr)
				aborted, ok := errors.AsType[*expect.CallbackError](err)
				if !ok || aborted.Kind != kind || code(err) != want || strings.Contains(err.Error(), "private") || (op != nil) != (phase == "open") {
					t.Fatalf("operation %v, close %v", op, closeErr)
				}
				check()
			})
		}
	}
}

func TestRecorder_SendGoexit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		phase  string
		script []step
		exitOn string
	}{
		{"login", h3cLogin[:1], "screen-length disable\n"},
		{"prepare", h3cLogin, "display clock\n"},
		{"logout", recordingScript[:len(recordingScript)-1], "quit\n"},
		{"detect", []step{send("\r\nbox#")}, "display version\n"},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			t.Parallel()
			d, check := recordingDialer(t, tc.script, &abortRecording{exitOn: tc.exitOn})
			done := make(chan struct{})
			var s *connector.Session
			go func() {
				defer close(done)
				var err error
				if tc.phase == "detect" {
					_, err = d.Detect(t.Context(), dev(""))
				} else if s, err = d.Dial(t.Context(), dev("h3c")); err == nil {
					err = s.Close()
				}
				t.Errorf("tap did not exit: %v", err)
			}()
			<-done
			if s != nil {
				aborted, ok := errors.AsType[*expect.CallbackError](s.Close())
				if !ok || aborted.Kind != expect.CallbackExited {
					t.Fatal("second close lost logout failure")
				}
			}
			check()
		})
	}
}
