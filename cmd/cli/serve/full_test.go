package serve

import (
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/config"
	"github.com/fil-forge/piri/pkg/presets"
)

// The lotus auth token has no CLI flag, so viper only sees PIRI_PDP_LOTUS_AUTH_TOKEN
// through the BindEnv call in this package's init.
func TestLotusAuthTokenFromEnv(t *testing.T) {
	t.Setenv("PIRI_PDP_LOTUS_AUTH_TOKEN", "test-token")

	var cfg config.FullServerConfig
	require.NoError(t, viper.Unmarshal(&cfg))

	assert.Equal(t, "test-token", cfg.PDPService.LotusAuthToken)
}

// telemetry.environment has no CLI flag either. viper.AutomaticEnv alone does
// not make an otherwise-unregistered key visible to Unmarshal, so without the
// BindEnv call in this package's init the value would be dropped and Setup
// would fall back to the network, or to "custom".
func TestTelemetryEnvironmentFromEnv(t *testing.T) {
	t.Setenv("PIRI_TELEMETRY_ENVIRONMENT", "staging")

	var cfg config.FullServerConfig
	require.NoError(t, viper.Unmarshal(&cfg))

	assert.Equal(t, "staging", cfg.Telemetry.Environment)
}

// Nodes set up before the rename may still pass the payment token in the
// deprecated PIRI_PDP_CONTRACTS_USDFC_TOKEN, which this package's init binds.
func TestDeprecatedUSDFCTokenFromEnv(t *testing.T) {
	const token = "0xCaBab4e06A411c374d7BCFC8DF0f84D87f5c0d13"
	t.Setenv("PIRI_PDP_CONTRACTS_USDFC_TOKEN", token)

	var cfg config.FullServerConfig
	require.NoError(t, viper.Unmarshal(&cfg))

	got, err := cfg.PDPService.Contracts.ResolvePaymentToken()
	require.NoError(t, err)
	assert.Equal(t, token, got)
}

// A network preset supplies a default payment_token. A node that sets the
// deprecated usdfc_token to another token must get that token, instead of
// failing on a conflict with the preset.
func TestDeprecatedUSDFCTokenOverridesPreset(t *testing.T) {
	const token = "0xCaBab4e06A411c374d7BCFC8DF0f84D87f5c0d13"
	t.Setenv("PIRI_PDP_CONTRACTS_USDFC_TOKEN", token)
	viper.Set("network", string(presets.WarmStaging))
	t.Cleanup(func() { viper.Set("network", "") })
	require.NoError(t, loadPresets())

	var cfg config.FullServerConfig
	require.NoError(t, viper.Unmarshal(&cfg))

	got, err := cfg.PDPService.Contracts.ResolvePaymentToken()
	require.NoError(t, err)
	assert.Equal(t, token, got)
}
