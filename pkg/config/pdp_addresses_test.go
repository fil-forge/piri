package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestSetPDPAddresses(t *testing.T) {
	owner := common.HexToAddress("0x2222222222222222222222222222222222222222")
	payee := common.HexToAddress("0x1111111111111111111111111111111111111111")

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "adds the payee after the owner",
			in: `network = "forge-prod"

[pdp]
owner_address = "0x1111111111111111111111111111111111111111"
lotus_endpoint = "wss://lotus.example.com/rpc/v1"

[pdp.contracts]
verifier = "0x1234567890123456789012345678901234567890"
`,
			want: `network = "forge-prod"

[pdp]
owner_address = "` + owner.Hex() + `"
payee_address = "` + payee.Hex() + `"
lotus_endpoint = "wss://lotus.example.com/rpc/v1"

[pdp.contracts]
verifier = "0x1234567890123456789012345678901234567890"
`,
		},
		{
			name: "replaces a payee already set",
			in: `[pdp]
# the node's wallet
owner_address = "0x1111111111111111111111111111111111111111"
payee_address = "0x3333333333333333333333333333333333333333"
`,
			want: `[pdp]
# the node's wallet
owner_address = "` + owner.Hex() + `"
payee_address = "` + payee.Hex() + `"
`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := setPDPAddresses([]byte(tc.in), owner, payee)
			require.NoError(t, err)
			require.Equal(t, tc.want, string(out))
		})
	}

	_, err := setPDPAddresses([]byte("[server]\nport = 3000\n"), owner, payee)
	require.ErrorContains(t, err, "no owner_address in a [pdp] table")
}

func TestCheckPDPAddressesLeavesTheFile(t *testing.T) {
	owner := common.HexToAddress("0x2222222222222222222222222222222222222222")
	payee := common.HexToAddress("0x1111111111111111111111111111111111111111")
	dir := t.TempDir()

	path := filepath.Join(dir, "config.toml")
	in := "[pdp]\nowner_address = \"" + payee.Hex() + "\"\n"
	require.NoError(t, os.WriteFile(path, []byte(in), 0o600))
	require.NoError(t, CheckPDPAddresses(path, owner, payee))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, in, string(got))

	// A config piri cannot rewrite fails the check.
	dotted := filepath.Join(dir, "dotted.toml")
	require.NoError(t, os.WriteFile(dotted, []byte("pdp.owner_address = \""+payee.Hex()+"\"\n"), 0o600))
	require.ErrorContains(t, CheckPDPAddresses(dotted, owner, payee), "no owner_address in a [pdp] table")
}
