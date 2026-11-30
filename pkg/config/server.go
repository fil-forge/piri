package config

import (
	"fmt"
	"net"
	"net/url"
	"strconv"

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
		if err := validatePprofAddress(s.PprofAddress, s.Port); err != nil {
			return app.ServerConfig{}, err
		}
	}

	return app.ServerConfig{
		Host:         s.Host,
		Port:         s.Port,
		PublicURL:    *publicURL,
		PprofAddress: s.PprofAddress,
	}, nil
}

// validatePprofAddress refuses an address the pprof listener would not serve
// on as configured. An empty or zero port makes the listener pick a random one,
// and the public server's port would leave one of the two listeners failing,
// depending on which binds first.
func validatePprofAddress(address string, publicPort uint) error {
	_, portString, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("parsing pprof address %q: %w", address, err)
	}
	port, err := strconv.ParseUint(portString, 10, 16)
	if err != nil || port == 0 {
		return fmt.Errorf("pprof address %q: port must be a number between 1 and 65535", address)
	}
	if uint(port) == publicPort {
		return fmt.Errorf("pprof address %q: port %d is the public server's port", address, port)
	}
	return nil
}
