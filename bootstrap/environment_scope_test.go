package bootstrap

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	nboot "github.com/gatework/netops/v2/bootstrap"
)

// One caller may be blocked in environment setup. Other callers must be
// able to abandon their own waits without cancelling that initialization.
func TestEnvironmentPortWaiterCanCancel(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	env := nboot.Env{Home: t.TempDir()}
	port := newEnvironmentConnection(env, nboot.Environment{}, func(*environmentOptions) {
		once.Do(func() { close(entered); <-release })
	})
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { _, err := port.dialer(t.Context()); first <- err }()
	select {
	case <-entered:
	case err := <-first:
		t.Fatalf("setup ended before wait: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("setup did not start")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _, err := port.dialer(ctx); second <- err }()
	cancel()
	select {
	case err := <-second:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("waiter: %v", err)
		}
	case <-time.After(time.Second):
		t.Error("cancelled waiter stayed blocked on credential setup")
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
}
