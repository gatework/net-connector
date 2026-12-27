package connector

import (
	"maps"

	"github.com/gatework/netops/v2/credential"
)

// NewDialerFromEnv fills unspecified credentials from the application
// environment. Recording is enabled only by an explicit Options.Recorder.
func NewDialerFromEnv(o Options, environ map[string]string) (*Dialer, error) {
	if o.Credentials == nil {
		o.Credentials = credential.Env{Environ: maps.Clone(environ)}
	}
	return NewDialer(o)
}
