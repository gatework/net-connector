// Package bootstrap assembles device connections for operator applications.
package bootstrap

import (
	"github.com/gatework/net-connector/connector"
	"github.com/gatework/net-connector/transport"
	"github.com/gatework/net-connector/transport/ssh"
	"github.com/gatework/net-connector/vendors"
	"github.com/gatework/netops/v2/failure"
)

// SSH assembles an SSH dialer with the built-in platforms and environment
// credentials. Device sessions open only when the caller asks to connect.
func SSH(options ssh.Options, retries int, session connector.Options, environ map[string]string) (*connector.Dialer, error) {
	if retries < 0 || retries > 5 {
		return nil, failure.New(failure.CodeInvalid, "bootstrap: SSH retries")
	}
	if session.LoginTimeout == 0 {
		session.LoginTimeout = options.Timeout
	}
	dialer, err := ssh.New(options)
	if err != nil {
		return nil, err
	}
	session.Transport = transport.Retrying{Dialer: dialer, Retries: retries}
	if session.Registry == nil {
		session.Registry = vendors.Builtin()
	}
	return connector.NewDialerFromEnv(session, environ)
}
