package config

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/pdp/aggregation/commp"
	"github.com/fil-forge/piri/pkg/pdp/piecesize"
)

func TestPieceConfig_ToAppConfig(t *testing.T) {
	t.Run("zero means default", func(t *testing.T) {
		// An omitted [pdp.piece] section must not be an error.
		got, err := PieceConfig{}.ToAppConfig()
		require.NoError(t, err)
		assert.Equal(t, piecesize.DefaultMaxPaddedSize, got.MaxPaddedSize)
	})

	t.Run("accepts a valid power of two", func(t *testing.T) {
		got, err := PieceConfig{MaxPaddedSize: 1 << 29}.ToAppConfig()
		require.NoError(t, err)
		assert.Equal(t, uint64(1<<29), got.MaxPaddedSize)
	})

	t.Run("accepts the curio ceiling", func(t *testing.T) {
		got, err := PieceConfig{MaxPaddedSize: piecesize.CurioMaxPaddedSize}.ToAppConfig()
		require.NoError(t, err)
		assert.Equal(t, piecesize.CurioMaxPaddedSize, got.MaxPaddedSize)
	})

	for _, tc := range []struct {
		name    string
		size    uint64
		wantErr string
	}{
		{"above the curio ceiling", 1 << 31, "exceeds the proving limit"},
		{"not a power of two", 3 << 27, "power of two"},
		{"below the minimum", 1 << 27, "below the minimum"},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			_, err := PieceConfig{MaxPaddedSize: tc.size}.ToAppConfig()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "pdp.piece.max_padded_size")
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestPDPServiceConfig_ToAppConfig(t *testing.T) {
	validConfig := func() PDPServiceConfig {
		return PDPServiceConfig{
			OwnerAddress: "0x0000000000000000000000000000000000000001",
			ChainID:      "314159",
			PayerAddress: "0x0000000000000000000000000000000000000002",
			SigningService: SigningServiceConfig{
				DID: "did:web:signer.example.com",
				URL: "https://signer.example.com",
			},
			Contracts: ContractAddresses{
				Verifier:         "0x0000000000000000000000000000000000000003",
				ProviderRegistry: "0x0000000000000000000000000000000000000004",
				Service:          "0x0000000000000000000000000000000000000005",
				ServiceView:      "0x0000000000000000000000000000000000000006",
			},
			Aggregation: DefaultAggregationConfig(),
		}
	}

	t.Run("carries the lotus auth token through", func(t *testing.T) {
		cfg := validConfig()
		cfg.LotusAuthToken = "test-token"
		got, err := cfg.ToAppConfig()
		require.NoError(t, err)
		assert.Equal(t, "test-token", got.LotusAuthToken)
	})

	t.Run("leaves the lotus auth token empty when unset", func(t *testing.T) {
		got, err := validConfig().ToAppConfig()
		require.NoError(t, err)
		assert.Empty(t, got.LotusAuthToken)
	})

	t.Run("payee defaults to the owner address", func(t *testing.T) {
		got, err := validConfig().ToAppConfig()
		require.NoError(t, err)
		assert.Equal(t, got.OwnerAddress, got.PayeeAddress)
	})

	t.Run("carries an explicit payee through", func(t *testing.T) {
		cfg := validConfig()
		cfg.PayeeAddress = "0x00000000000000000000000000000000000000bb"
		got, err := cfg.ToAppConfig()
		require.NoError(t, err)
		assert.Equal(t, common.HexToAddress("0x00000000000000000000000000000000000000bb"), got.PayeeAddress)
	})

	t.Run("accepts a checksummed payee", func(t *testing.T) {
		cfg := validConfig()
		cfg.PayeeAddress = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
		got, err := cfg.ToAppConfig()
		require.NoError(t, err)
		assert.Equal(t, common.HexToAddress("0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"), got.PayeeAddress)
	})

	for _, payee := range []string{
		"not-an-address",
		"0x0000000000000000000000000000000000000000",
		// no 0x prefix
		"00000000000000000000000000000000000000bb",
		// one letter's case flipped from the valid checksum above
		"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAeD",
	} {
		t.Run("rejects payee "+payee, func(t *testing.T) {
			cfg := validConfig()
			cfg.PayeeAddress = payee
			_, err := cfg.ToAppConfig()
			require.ErrorContains(t, err, "pdp.payee_address")
		})
	}

	t.Run("leaves the storage terms ID absent when unset", func(t *testing.T) {
		got, err := validConfig().ToAppConfig()
		require.NoError(t, err)
		assert.Nil(t, got.StorageTermsID)
	})

	for name, id := range map[string]string{
		"all zero":          "0x0000000000000000000000000000000000000000000000000000000000000000",
		"leading zero byte": "0x0046f3d4aabbccddeeff00112233445566778899aabbccddeeff001122aac587",
	} {
		t.Run("carries an explicit "+name+" storage terms ID through", func(t *testing.T) {
			cfg := validConfig()
			cfg.StorageTermsID = id
			got, err := cfg.ToAppConfig()
			require.NoError(t, err)
			require.NotNil(t, got.StorageTermsID)
			assert.Equal(t, id, got.StorageTermsID.Hex())
		})
	}

	for name, id := range map[string]string{
		"no 0x prefix":   "0046f3d4aabbccddeeff00112233445566778899aabbccddeeff001122aac587",
		"31 bytes":       "0x46f3d4aabbccddeeff00112233445566778899aabbccddeeff001122aac587",
		"33 bytes":       "0x000046f3d4aabbccddeeff00112233445566778899aabbccddeeff001122aac587",
		"short zero":     "0x0",
		"non-hex digits": "0xzz46f3d4aabbccddeeff00112233445566778899aabbccddeeff001122aac587",
	} {
		t.Run("rejects a storage terms ID with "+name, func(t *testing.T) {
			cfg := validConfig()
			cfg.StorageTermsID = id
			_, err := cfg.ToAppConfig()
			require.ErrorContains(t, err, "invalid pdp.storage_terms_id")
		})
	}
}

// TestCommpConfig_Delay pins the three states of the delay: absent is the
// default, an explicit zero disables it, and a file written back by `setup
// install` (BurntSushi's encoder, as there) keeps the explicit zero and omits
// the absent key rather than turning one into the other.
func TestCommpConfig_Delay(t *testing.T) {
	t.Run("absent means the default", func(t *testing.T) {
		cfg := DefaultAggregationConfig()
		cfg.CommP.Delay = nil
		got, err := cfg.ToAppConfig()
		require.NoError(t, err)
		assert.Equal(t, commp.DefaultDelay, got.CommP.Delay)
	})

	t.Run("zero disables", func(t *testing.T) {
		cfg := DefaultAggregationConfig()
		cfg.CommP.Delay = ptr(time.Duration(0))
		got, err := cfg.ToAppConfig()
		require.NoError(t, err)
		assert.Zero(t, got.CommP.Delay)
	})

	t.Run("negative is rejected", func(t *testing.T) {
		cfg := DefaultAggregationConfig()
		cfg.CommP.Delay = ptr(-time.Second)
		_, err := cfg.ToAppConfig()
		require.ErrorContains(t, err, "must not be negative")
	})

	t.Run("above the ceiling is rejected", func(t *testing.T) {
		cfg := DefaultAggregationConfig()
		cfg.CommP.Delay = ptr(commp.MaxDelay + time.Second)
		_, err := cfg.ToAppConfig()
		require.ErrorContains(t, err, "exceeds")
	})

	t.Run("toml round trip keeps an explicit zero and omits an absent key", func(t *testing.T) {
		var zero CommpConfig
		_, err := toml.Decode(`delay = "0s"`, &zero)
		require.NoError(t, err)
		require.NotNil(t, zero.Delay)
		assert.Zero(t, *zero.Delay)
		var buf bytes.Buffer
		require.NoError(t, toml.NewEncoder(&buf).Encode(zero))
		assert.Contains(t, buf.String(), `delay = "0s"`)

		var absent CommpConfig
		_, err = toml.Decode(``, &absent)
		require.NoError(t, err)
		assert.Nil(t, absent.Delay)
		buf.Reset()
		require.NoError(t, toml.NewEncoder(&buf).Encode(absent))
		assert.NotContains(t, buf.String(), "delay")
	})
}

// TestCommpConfig_MaxTasks pins that a configured cap reaches the app config
// and that an absent one stays absent when init writes the file, so the cap
// is sized from the CPU quota of wherever the node starts.
func TestCommpConfig_MaxTasks(t *testing.T) {
	t.Run("a configured value reaches the app config", func(t *testing.T) {
		cfg := DefaultAggregationConfig()
		cfg.CommP.MaxTasks = 7
		got, err := cfg.ToAppConfig()
		require.NoError(t, err)
		assert.Equal(t, uint(7), got.CommP.MaxTasks)
	})

	t.Run("toml encoding omits the zero default", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, toml.NewEncoder(&buf).Encode(DefaultAggregationConfig().CommP))
		assert.NotContains(t, buf.String(), "max_tasks")
	})
}

// TestSettleConfig_MaxTasks pins that the value in the file reaches the app
// config, that an absent or zero one means 64, and that init leaves the default
// out of the file it writes.
func TestSettleConfig_MaxTasks(t *testing.T) {
	load := func(t *testing.T, file string) AggregationConfig {
		t.Helper()
		v := viper.New()
		v.SetConfigType("toml")
		require.NoError(t, v.ReadConfig(strings.NewReader(file)))
		cfg := DefaultAggregationConfig()
		require.NoError(t, v.Unmarshal(&cfg))
		return cfg
	}
	for name, tc := range map[string]struct {
		file string
		want uint
	}{
		"configured": {file: "[settle]\nmax_tasks = 7", want: 7},
		"zero":       {file: "[settle]\nmax_tasks = 0", want: 64},
		"absent":     {file: "", want: 64},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := load(t, tc.file).ToAppConfig()
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Settle.MaxTasks)
		})
	}

	t.Run("a negative value in the file is refused", func(t *testing.T) {
		_, err := load(t, "[settle]\nmax_tasks = -1").ToAppConfig()
		require.ErrorContains(t, err, "pdp.aggregation.settle.max_tasks")
	})

	t.Run("toml encoding omits the default", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, toml.NewEncoder(&buf).Encode(DefaultAggregationConfig()))
		assert.NotContains(t, buf.String(), "settle")
	})
}

// TestAggregateManagerConfig_MaxTasks pins that a configured value reaches the
// app config, and that a config file from before the key existed gets three.
func TestAggregateManagerConfig_MaxTasks(t *testing.T) {
	for name, tc := range map[string]struct{ configured, want uint }{
		"configured": {configured: 7, want: 7},
		"absent":     {configured: 0, want: 3},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := DefaultAggregationConfig()
			cfg.Manager.MaxTasks = tc.configured
			got, err := cfg.ToAppConfig()
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Manager.MaxTasks)
		})
	}

	t.Run("a negative value in the file is refused", func(t *testing.T) {
		v := viper.New()
		v.SetConfigType("toml")
		require.NoError(t, v.ReadConfig(strings.NewReader("max_tasks = -1")))
		cfg := DefaultAggregationConfig()
		require.NoError(t, v.Unmarshal(&cfg.Manager))
		_, err := cfg.ToAppConfig()
		require.ErrorContains(t, err, "max_tasks")
	})
}

func TestResolvePaymentToken(t *testing.T) {
	const (
		token      = "0x00000000000000000000000000000000000000Aa"
		otherToken = "0x00000000000000000000000000000000000000bb"
	)
	testCases := []struct {
		desc                 string
		paymentToken         string
		deprecatedUSDFCToken string
		want                 string
	}{
		{"only payment_token is set", token, "", token},
		{"only the deprecated usdfc_token is set", "", token, token},
		{"both keys name the same address in different case", token, strings.ToLower(token), token},
		{"neither key is set", "", "", ""},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			got, err := ContractAddresses{
				PaymentToken:         tc.paymentToken,
				DeprecatedUSDFCToken: tc.deprecatedUSDFCToken,
			}.ResolvePaymentToken()
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("both keys name different addresses", func(t *testing.T) {
		_, err := ContractAddresses{PaymentToken: token, DeprecatedUSDFCToken: otherToken}.ResolvePaymentToken()
		require.ErrorContains(t, err, "name different tokens")
	})
}

// TestCommpConfig_Inline pins that the setting is off unless configured, and
// that an absent one stays absent when init writes the file.
func TestCommpConfig_Inline(t *testing.T) {
	cfg := DefaultAggregationConfig()
	got, err := cfg.ToAppConfig()
	require.NoError(t, err)
	assert.False(t, got.CommP.Inline)
	var buf bytes.Buffer
	require.NoError(t, toml.NewEncoder(&buf).Encode(cfg.CommP))
	assert.NotContains(t, buf.String(), "inline")

	cfg.CommP.Inline = true
	got, err = cfg.ToAppConfig()
	require.NoError(t, err)
	assert.True(t, got.CommP.Inline)
	assert.Positive(t, got.CommP.InlineRecordTimeout, "recording must not hold up a response for good")
}
