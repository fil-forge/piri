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
		{address: "127.0.0.2:6060"},
		{address: ":6060", wantErr: "host must be localhost"},
		{address: "0.0.0.0:6060", wantErr: "host must be localhost"},
		{address: "[::]:6060", wantErr: "host must be localhost"},
		{address: "10.0.0.5:6060", wantErr: "host must be localhost"},
		{address: "piri.example.com:6060", wantErr: "host must be localhost"},
		{address: "127.0.0.1", wantErr: "parsing pprof address"},
		{address: "::1:6060", wantErr: "parsing pprof address"},
		{address: "127.0.0.1:", wantErr: "port must be a number"},
		{address: "localhost:", wantErr: "port must be a number"},
		{address: "127.0.0.1:0", wantErr: "port must be a number"},
		{address: "127.0.0.1:pprof", wantErr: "port must be a number"},
		{address: "127.0.0.1:65536", wantErr: "port must be a number"},
		{address: "127.0.0.1:3000", wantErr: "public server's port"},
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
