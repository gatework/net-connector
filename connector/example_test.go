package connector_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/transport/ssh"
	"github.com/gatework/net-connector/vendors"
	"github.com/gatework/netops/v2/credential"
)

func ExamplePolicy() {
	// Reuse the same rule at preview and dispatch. It never examines a
	// credential, protocol reply or masked command.
	preventReload := func(_ context.Context, c connector.Check) error {
		if c.Sensitive || (c.Phase != connector.CheckPlan && c.Phase != connector.CheckSend) {
			return nil
		}
		words := strings.Fields(c.Text)
		if len(words) > 0 && strings.EqualFold(words[0], "reload") {
			return errors.New("reload disabled")
		}
		return nil
	}
	observe := func(ctx context.Context, e connector.Event) {
		if e.Kind == connector.OperationFinished {
			slog.InfoContext(ctx, "device operation", "session", e.SessionID, "operation", e.Op, "code", e.Code, "accepted", e.Accepted)
		}
	}
	tr, err := ssh.New(ssh.Options{KnownHosts: "/etc/netops/known_hosts", HostKeys: ssh.Strict})
	if err != nil {
		return
	}
	dialer, err := connector.NewDialer(connector.Options{Registry: vendors.Builtin(), Transport: tr,
		Credentials: credential.Env{}, Policies: []connector.Policy{preventReload}, Observe: observe})
	if err != nil {
		return
	}
	_ = dialer.Port()
}
