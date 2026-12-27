package terminal_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/gatework/net-connector/terminal"
	"github.com/gatework/netops/v2/failure"
)

func TestRecordWith(t *testing.T) {
	t.Parallel()
	if terminal.RecordWith[*memoryRecording](nil) != nil {
		t.Fatal("nil opener enabled recording")
	}
	private := errors.New("private recording settings")
	open := terminal.RecordWith(func(string) (*memoryRecording, error) { return nil, private })
	if rec, err := open("label"); rec != nil || !errors.Is(err, private) || strings.Contains(err.Error(), "private") {
		t.Fatal("failed opener must return a nil recording and preserve the cause")
	}
	open = terminal.RecordWith(func(string) (*memoryRecording, error) { return nil, nil })
	if rec, err := open("label"); rec != nil || failure.Primary(err) != failure.CodeInternal {
		t.Fatal("typed nil must fail before installing the recording")
	}
}
