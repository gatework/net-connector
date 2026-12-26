package terminal

import (
	"io"

	"github.com/gatework/expect"
	"github.com/gatework/netops/failure"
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

func openRecording(open Recorder, label string) (Recording, error) {
	var rec Recording
	err := recordingCall(func() error {
		var err error
		rec, err = open(label)
		return err
	})
	if err != nil {
		return nil, failure.Wrap(failure.CodeInternal, "terminal: open recording", err)
	}
	if nilCloser(rec) {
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
