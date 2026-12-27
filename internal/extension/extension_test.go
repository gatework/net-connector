package extension_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/gatework/net-connector/internal/extension"
	"github.com/gatework/netops/v2/failure"
)

func TestTypedNilChecks(t *testing.T) {
	t.Parallel()
	for _, value := range []any{nil, (*int)(nil), (func())(nil), []int(nil), map[int]int(nil), (chan int)(nil)} {
		if !extension.Nil(value) {
			t.Fatalf("missing %T accepted", value)
		}
	}
	for _, value := range []any{0, struct{}{}, new(int), []int{}, map[int]int{}} {
		if extension.Nil(value) {
			t.Fatalf("present %T rejected", value)
		}
	}
}

func TestFailureSuppressesUnknownMetadata(t *testing.T) {
	t.Parallel()
	const private = "opaque-marker"
	if extension.Failure("test", nil, "") != nil {
		t.Fatal("nil error changed")
	}
	for _, tc := range []struct {
		code   failure.Code
		reason string
		want   failure.Code
		detail string
	}{
		{private, private, failure.CodeInternal, ""},
		{failure.CodeHostKey, "changed_host_key", failure.CodeHostKey, "changed_host_key"},
	} {
		raw := failure.New(tc.code, private).Because(tc.reason)
		err := extension.Failure("test", raw, extension.DialReason(raw))
		if strings.Contains(fmt.Sprintf("%v %#v", err, err), private) || !errors.Is(err, raw) ||
			failure.Primary(err) != tc.want || failure.Reason(err) != tc.detail {
			t.Fatal("wrong classification or exposed adapter text")
		}
	}
}
