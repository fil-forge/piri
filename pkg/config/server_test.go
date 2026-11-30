package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestServerConfigToAppConfigPprofAddress(t *testing.T) {
	tests := []struct {
		address string
		wantErr string
	}{
		{address: ""},
		{address: "127.0.0.1:6060"},
		{address: "localhost:6060"},
		{address: "[::1]:6060"},
		{address: ":6060"},
		{address: "127.0.0.1", wantErr: "parsing pprof address"},
		{address: "::1:6060", wantErr: "parsing pprof address"},
	}
	for _, tt := range tests {
		t.Run(tt.address, func(t *testing.T) {
			cfg := ServerConfig{
				Port:         3000,
				Host:         "0.0.0.0",
				PublicURL:    "https://piri.example.com",
				PprofAddress: tt.address,
			}

			got, err := cfg.ToAppConfig()
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.address, got.PprofAddress)
		})
	}
}
