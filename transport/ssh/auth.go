package ssh

import (
	"context"
	"os"

	xssh "golang.org/x/crypto/ssh"

	"github.com/gatework/net-connector/transport"
	"github.com/gatework/netops/v2/failure"
)

// authentication belongs to one SSH route. An offer or successful
// authentication on either peer blocks retries. Only the destination's
// password affects CLI login.
type authentication struct {
	attempt        transport.Attempt
	noRetry        bool
	targetPassword bool
}

func (l *authentication) offer(ctx context.Context, peer transport.Peer, method transport.AuthMethod) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.noRetry = true
	if peer == transport.PeerTarget && (method == transport.AuthPassword || method == transport.AuthKeyboardInteractive) {
		l.targetPassword = true
	}
	l.attempt.Authentication(ctx, peer, method)
	return ctx.Err()
}

func (l *authentication) methods(ctx context.Context, peer transport.Peer, a transport.Auth) ([]xssh.AuthMethod, error) {
	var methods []xssh.AuthMethod
	if a.IdentityFile != "" {
		key, err := os.ReadFile(a.IdentityFile)
		if err != nil {
			return nil, failure.Wrap(failure.CodeNoCreds, "ssh: identity", err)
		}
		var signer xssh.Signer
		if a.Passphrase.Empty() {
			signer, err = xssh.ParsePrivateKey(key)
		} else {
			signer, err = xssh.ParsePrivateKeyWithPassphrase(key, []byte(a.Passphrase.Reveal()))
		}
		if err != nil {
			return nil, failure.Wrap(failure.CodeNoCreds, "ssh: identity", err)
		}
		methods = append(methods, xssh.PublicKeysCallback(func() ([]xssh.Signer, error) {
			if err := l.offer(ctx, peer, transport.AuthPublicKey); err != nil {
				return nil, err
			}
			return []xssh.Signer{signer}, nil
		}))
	}
	if !a.Password.Empty() {
		// x/crypto calls authentication methods sequentially. Both methods
		// draw from the same one-use password, fresh for each SSH peer.
		var sent bool
		password := func(method transport.AuthMethod) (string, error) {
			if sent {
				return "", failure.New(failure.CodeAuth, "ssh: authenticate")
			}
			sent = true
			if err := l.offer(ctx, peer, method); err != nil {
				return "", err
			}
			return a.Password.Reveal(), nil
		}
		methods = append(methods, xssh.PasswordCallback(func() (string, error) {
			return password(transport.AuthPassword)
		}), xssh.KeyboardInteractive(func(_, _ string, questions []string, echoes []bool) ([]string, error) {
			if len(questions) == 0 {
				return []string{}, nil // A server may send an informational message.
			}
			if len(questions) != 1 || len(echoes) != 1 || echoes[0] {
				return nil, failure.New(failure.CodeAuth, "ssh: authenticate")
			}
			secret, err := password(transport.AuthKeyboardInteractive)
			if err != nil {
				return nil, err
			}
			return []string{secret}, nil
		}))
	}
	if len(methods) == 0 {
		return nil, failure.New(failure.CodeNoCreds, "ssh: no credentials")
	}
	return methods, nil
}
