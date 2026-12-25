package connector

import (
	"maps"

	"github.com/gatework/expect/record"
	"github.com/gatework/netops/credential"
)

// NewDialerFromEnv fills unspecified credentials and recording options using
// the resolved application environment. An empty environment uses defaults.
func NewDialerFromEnv(o Options, environ map[string]string) (*Dialer, error) {
	if o.Credentials == nil {
		o.Credentials = credential.Env{Environ: maps.Clone(environ)}
	}
	d, err := NewDialer(o)
	if err != nil {
		return nil, err
	}
	if o.Recorder == nil {
		d.o.Recorder, err = RecorderFromEnv(environ)
		if err != nil {
			return nil, err
		}
	}
	return d, nil
}

// RecorderFromEnv builds a session recorder using the effective application
// environment, including its home for relative transcript locations.
func RecorderFromEnv(environ map[string]string) (*record.Recorder, error) {
	if environ == nil {
		environ = map[string]string{}
	}
	cfg, err := record.ParseConfig(environ)
	if err != nil {
		return nil, err
	}
	cfg.Home = environ["HOME"]
	return record.New(cfg)
}
