package terminal

import (
	"io"
	"sync"

	"github.com/gatework/expect"
	"github.com/gatework/net-connector/internal/extension"
	"github.com/gatework/netops/v2/failure"
)

// Recorder opens one recording per session. The application chooses the
// destination, format and retention policy. Dialers may call it concurrently.
// On success the session owns the returned recording.
type Recorder func(label string) (Recording, error)

// Recording receives redacted text in conversation order. It must return
// promptly. A tap error retires the session. Close runs once after the
// engine has flushed any pending redaction.
type Recording interface {
	expect.Tap
	io.Closer
}

// RecordWith adapts an application's concrete session opener. A nil opener
// disables recording without constructing a tap.
func RecordWith[T Recording](open func(label string) (T, error)) Recorder {
	if open == nil {
		return nil
	}
	return func(label string) (Recording, error) {
		return recordingResult(open(label))
	}
}

func openRecording(open Recorder, label string) (Recording, error) {
	var rec Recording
	err := recordingCall(func() error {
		var err error
		rec, err = open(label)
		return err
	})
	return recordingResult(rec, err)
}

// A concrete opener may return a typed nil. Keep the interface nil on
// failure and expose only the stable code in the formatted error.
func recordingResult(rec Recording, err error) (Recording, error) {
	if err != nil {
		return nil, failure.Wrap(failure.CodeInternal, "terminal: open recording", err)
	}
	if extension.Nil(rec) {
		return nil, failure.New(failure.CodeInternal, "terminal: nil recording")
	}
	return rec, nil
}

func closeRecording(rec Recording) error {
	if rec == nil {
		return nil
	}
	if err := recordingCall(rec.Close); err != nil {
		return failure.Wrap(failure.CodeClosed, "terminal: close recording", err)
	}
	return nil
}

// Isolate only open and close. A callback can call runtime.Goexit, which
// recover cannot stop, while the caller still owns a stream or device slot.
func recordingCall(fn func() error) error {
	result := make(chan error)
	go func() {
		defer close(result)
		defer func() {
			if recover() != nil {
				result <- &expect.CallbackError{Kind: expect.CallbackPanicked}
			}
		}()
		result <- fn()
	}()
	err, ok := <-result
	if !ok {
		return &expect.CallbackError{Kind: expect.CallbackExited}
	}
	return err
}

// A recorder cannot recover clear framing from read-ahead, delayed line
// filters or terminal redraws. Before a sensitive write, drain any callback
// in progress and permanently stop publishing payloads for this session.
// The owner still closes the underlying recording and reports its error.
type recordingGate struct {
	mu  sync.Mutex
	dst Recording
}

func (g *recordingGate) Received(p []byte) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.dst == nil {
		return nil
	}
	return g.dst.Received(p)
}

func (g *recordingGate) Sent(p []byte) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.dst == nil {
		return nil
	}
	return g.dst.Sent(p)
}

func (g *recordingGate) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.dst = nil
}
