// Package extension checks values supplied by application adapters before
// they reach the session engine.
package extension

import (
	"errors"
	"reflect"

	"github.com/gatework/netops/v2/failure"
)

// Nil detects missing capabilities, including typed nils in interfaces.
func Nil(value any) bool {
	v := reflect.ValueOf(value)
	switch v.Kind() { //nolint:exhaustive // only nil-capable values are relevant
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// DialReason admits only built-in connection details from dialers and
// file fetchers. A third-party implementation may return arbitrary text.
func DialReason(err error) string {
	switch reason := failure.Reason(err); reason {
	case "host_key_verification", "unknown_host_key", "changed_host_key", "shared_host_key", "no_common_algorithm":
		return reason
	default:
		return ""
	}
}

// Failure keeps the original cause available to errors.Is and errors.As
// without printing third-party text. Both op and reason must be static.
func Failure(op string, err error, reason string) error {
	if err == nil {
		return nil
	}
	codes := failure.Classify(err)
	if len(codes) == 0 {
		return failure.Wrap(failure.CodeInternal, op, err)
	}
	for i, code := range codes {
		if !code.Valid() {
			codes[i] = failure.CodeInternal
		}
	}
	first := failure.Wrap(codes[0], op, err).Because(reason)
	if len(codes) == 1 {
		return first
	}
	// Classify stops at the outer code of each branch. Retain every
	// independent code so a joined authentication failure vetoes retries.
	all := make([]error, len(codes))
	all[0] = first
	for i, code := range codes[1:] {
		all[i+1] = failure.New(code, op)
	}
	return errors.Join(all...)
}
