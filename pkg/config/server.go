package config

import (
	"fmt"
	"net"
	"net/url"

	"github.com/fil-forge/piri/pkg/config/app"
)

type ServerConfig struct {
	Port uint   `mapstructure:"port" validate:"required,min=1,max=65535" flag:"port" toml:"port"`
	Host string `mapstructure:"host" validate:"required" flag:"host" toml:"host"`
	// PublicURL is where the node is reached from outside. It is required: the
	// node's DID is derived from it.
	PublicURL string `mapstructure:"public_url" validate:"required,url" flag:"public-url" toml:"public_url"`
	// PprofAddress is the host:port of a separate listener serving Go's
	// net/http/pprof handlers. Empty disables it.
	PprofAddress string `mapstructure:"pprof_address" toml:"pprof_address,omitempty"`
}

func (s ServerConfig) Validate() error {
	return validateConfig(s)
}

func (s ServerConfig) ToAppConfig() (app.ServerConfig, error) {
	if s.PublicURL == "" {
		return app.ServerConfig{}, fmt.Errorf("public URL is not set: the node's identity is derived from it")
	}
	publicURL, err := url.Parse(s.PublicURL)
	if err != nil {
		return app.ServerConfig{}, fmt.Errorf("parsing public URL: %w", err)
	}

	if s.PprofAddress != "" {
		if _, _, err := net.SplitHostPort(s.PprofAddress); err != nil {
			return app.ServerConfig{}, fmt.Errorf("parsing pprof address %q: %w", s.PprofAddress, err)
		}
	}

	return app.ServerConfig{
		Host:         s.Host,
		Port:         s.Port,
		PublicURL:    *publicURL,
		PprofAddress: s.PprofAddress,
	}, nil
}
