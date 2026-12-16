package setup

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/ethereum/go-ethereum/common"
	"github.com/fil-forge/ucantone/did"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	"github.com/fil-forge/piri/pkg/config"
	appcfg "github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/pdp/types"
	"github.com/fil-forge/piri/pkg/presets"
)

// setupViperDefaults sets up viper with default values for tests.
// This simulates what loadPresetsAndConfig() does with network presets.
func setupViperDefaults(t *testing.T) {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)

	// Network
	viper.Set("network", "testnet")

	// PDP signing service
	viper.Set("pdp.signing_service.did", "did:key:signing")
	viper.Set("pdp.signing_service.url", "https://signing.example.com")

	// PDP contracts
	viper.Set("pdp.contracts.verifier", "0x1234567890123456789012345678901234567890")
	viper.Set("pdp.contracts.provider_registry", "0x2345678901234567890123456789012345678901")
	viper.Set("pdp.contracts.service", "0x3456789012345678901234567890123456789012")
	viper.Set("pdp.contracts.service_view", "0x4567890123456789012345678901234567891234")
	viper.Set("pdp.contracts.payments", "0x5678901234567890123456789012345678901234")
	viper.Set("pdp.contracts.payment_token", "0x6789012345678901234567890123456789012345")
	viper.Set("pdp.chain_id", "314159")
	viper.Set("pdp.payer_address", "0x7890123456789012345678901234567890123456")

	// UCAN services
	viper.Set("ucan.services.indexer.did", "did:key:indexer")
	viper.Set("ucan.services.indexer.url", "https://indexer.example.com")
	viper.Set("ucan.services.etracker.did", "did:key:etracker")
	viper.Set("ucan.services.etracker.url", "https://etracker.example.com")
	viper.Set("ucan.services.upload.did", "did:web:up.test.storacha.network")
	viper.Set("ucan.services.upload.url", "https://upload.example.com")
	viper.Set("ucan.services.publisher.ipni_announce_urls", []string{"https://ipni.example.com"})
	viper.Set("ucan.services.principal_mapping", map[string]string{"key": "value"})
}

func TestGenerateConfig(t *testing.T) {
	// Common test fixtures
	baseFlags := func() *initFlags {
		publicURL, _ := url.Parse("https://example.com")
		uploadDID, _ := did.Parse("did:web:up.test.storacha.network")
		return &initFlags{
			keyFile:      "/path/to/key.pem",
			publicURL:    publicURL,
			plcDirectory: "https://plc.directory",
			baseConfig: &baseConfigValues{
				network:                 "testnet",
				signingServiceDID:       "did:key:signing",
				signingServiceURL:       "https://signing.example.com",
				uploadServiceDID:        uploadDID,
				uploadServiceURL:        "https://upload.example.com",
				verifierAddress:         "0x1234567890123456789012345678901234567890",
				providerRegistryAddress: "0x2345678901234567890123456789012345678901",
				serviceAddress:          "0x3456789012345678901234567890123456789012",
				serviceViewAddress:      "0x4567890123456789012345678901234567891234",
				paymentsAddress:         "0x5678901234567890123456789012345678901234",
				paymentTokenAddress:     "0x6789012345678901234567890123456789012345",
				chainID:                 "314159",
				payerAddress:            "0x7890123456789012345678901234567890123456",
				indexingServiceDID:      "did:key:indexer",
				indexingServiceURL:      "https://indexer.example.com",
				egressTrackerServiceDID: "did:key:etracker",
				egressTrackerServiceURL: "https://etracker.example.com",
				ipniAnnounceURLs:        []string{"https://ipni.example.com"},
			},
		}
	}

	baseCfg := func() *appcfg.AppConfig {
		return &appcfg.AppConfig{
			Storage: appcfg.StorageConfig{
				DataDir: "/data",
				TempDir: "/tmp",
			},
			Server: appcfg.ServerConfig{
				Host: "localhost",
				Port: 3000,
			},
		}
	}

	ownerAddress := common.HexToAddress("0x1234567890123456789012345678901234567890")

	t.Run("nil storage uses defaults", func(t *testing.T) {
		setupViperDefaults(t)
		flags := baseFlags()
		flags.storage = nil

		result, err := generateConfig(baseCfg(), flags, ownerAddress, 1, "indexer-proof", "egress-proof")
		require.NoError(t, err)

		// Database should be empty (no backend configured)
		require.Equal(t, "", result.Repo.Database.Postgres.URL)
		// S3 should be nil
		require.Nil(t, result.Repo.S3)
	})

	blobDirCases := []struct {
		desc    string
		blobDir string
	}{
		{desc: "unset blob dir is left out", blobDir: ""},
		{desc: "blob dir is written", blobDir: "/mnt/blobs"},
	}
	for _, tc := range blobDirCases {
		t.Run(tc.desc, func(t *testing.T) {
			setupViperDefaults(t)
			flags := baseFlags()
			flags.blobDir = tc.blobDir

			result, err := generateConfig(baseCfg(), flags, ownerAddress, 1, "indexer-proof", "egress-proof")
			require.NoError(t, err)

			require.Equal(t, tc.blobDir, result.Repo.BlobDir)
		})
	}

	t.Run("postgres database configuration", func(t *testing.T) {
		setupViperDefaults(t)
		flags := baseFlags()
		flags.storage = &storageConfig{
			database: config.DatabaseConfig{
				Postgres: config.PostgresConfig{
					URL:             "postgres://user:pass@localhost:5432/piri?sslmode=disable",
					MaxOpenConns:    10,
					MaxIdleConns:    5,
					ConnMaxLifetime: "1h",
				},
			},
		}

		result, err := generateConfig(baseCfg(), flags, ownerAddress, 1, "indexer-proof", "egress-proof")
		require.NoError(t, err)

		require.Equal(t, "postgres://user:pass@localhost:5432/piri?sslmode=disable", result.Repo.Database.Postgres.URL)
		require.Equal(t, 10, result.Repo.Database.Postgres.MaxOpenConns)
		require.Equal(t, 5, result.Repo.Database.Postgres.MaxIdleConns)
		require.Equal(t, "1h", result.Repo.Database.Postgres.ConnMaxLifetime)
		require.Nil(t, result.Repo.S3)
	})

	t.Run("S3 storage configuration", func(t *testing.T) {
		setupViperDefaults(t)
		flags := baseFlags()
		flags.storage = &storageConfig{
			s3: &config.S3Config{
				Endpoint:     "minio.example.com:9000",
				BucketPrefix: "piri-",
				Credentials: config.Credentials{
					AccessKeyID:     "minioadmin",
					SecretAccessKey: "minioadmin123",
				},
				Insecure: true,
			},
		}

		result, err := generateConfig(baseCfg(), flags, ownerAddress, 1, "indexer-proof", "egress-proof")
		require.NoError(t, err)

		require.NotNil(t, result.Repo.S3)
		require.Equal(t, "minio.example.com:9000", result.Repo.S3.Endpoint)
		require.Equal(t, "piri-", result.Repo.S3.BucketPrefix)
		require.Equal(t, "minioadmin", result.Repo.S3.Credentials.AccessKeyID)
		require.Equal(t, "minioadmin123", result.Repo.S3.Credentials.SecretAccessKey)
		require.True(t, result.Repo.S3.Insecure)
	})

	t.Run("postgres and S3 combined configuration", func(t *testing.T) {
		setupViperDefaults(t)
		flags := baseFlags()
		flags.storage = &storageConfig{
			database: config.DatabaseConfig{
				Postgres: config.PostgresConfig{
					URL:             "postgres://user:pass@localhost:5432/piri",
					MaxOpenConns:    25,
					MaxIdleConns:    10,
					ConnMaxLifetime: "30m",
				},
			},
			s3: &config.S3Config{
				Endpoint:     "s3.amazonaws.com",
				BucketPrefix: "prod-piri-",
				Credentials: config.Credentials{
					AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
					SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
				},
				Insecure: false,
			},
		}

		result, err := generateConfig(baseCfg(), flags, ownerAddress, 1, "indexer-proof", "egress-proof")
		require.NoError(t, err)

		// Verify postgres config
		require.Equal(t, "postgres://user:pass@localhost:5432/piri", result.Repo.Database.Postgres.URL)
		require.Equal(t, 25, result.Repo.Database.Postgres.MaxOpenConns)
		require.Equal(t, 10, result.Repo.Database.Postgres.MaxIdleConns)

		// Verify S3 config
		require.NotNil(t, result.Repo.S3)
		require.Equal(t, "s3.amazonaws.com", result.Repo.S3.Endpoint)
		require.Equal(t, "prod-piri-", result.Repo.S3.BucketPrefix)
		require.Equal(t, "AKIAIOSFODNN7EXAMPLE", result.Repo.S3.Credentials.AccessKeyID)
		require.False(t, result.Repo.S3.Insecure)
	})

	t.Run("carries the lotus auth token into the generated config", func(t *testing.T) {
		setupViperDefaults(t)
		flags := baseFlags()
		flags.lotusAuthToken = "test-token"

		result, err := generateConfig(baseCfg(), flags, ownerAddress, 1, "indexer-proof", "egress-proof")
		require.NoError(t, err)

		require.Equal(t, "test-token", result.PDPService.LotusAuthToken)
	})

	t.Run("leaves the lotus auth token empty when unset", func(t *testing.T) {
		setupViperDefaults(t)

		result, err := generateConfig(baseCfg(), baseFlags(), ownerAddress, 1, "indexer-proof", "egress-proof")
		require.NoError(t, err)

		require.Empty(t, result.PDPService.LotusAuthToken)
	})

	t.Run("verifies other config fields are populated", func(t *testing.T) {
		setupViperDefaults(t)
		flags := baseFlags()
		flags.storage = nil

		result, err := generateConfig(baseCfg(), flags, ownerAddress, 42, "indexer-proof", "egress-proof")
		require.NoError(t, err)

		// Verify key file is set
		require.Equal(t, "/path/to/key.pem", result.Identity.KeyFile)

		// Verify data directories from AppConfig.Storage
		require.Equal(t, "/data", result.Repo.DataDir)
		require.Equal(t, "/tmp", result.Repo.TempDir)

		// Verify server config
		require.Equal(t, "localhost", result.Server.Host)
		require.Equal(t, uint(3000), result.Server.Port)
		require.Equal(t, "https://example.com", result.Server.PublicURL)

		// Verify proof set ID
		require.Equal(t, uint64(42), result.UCANService.ProofSetID)

		// Verify proofs
		require.Equal(t, "indexer-proof", result.UCANService.Services.Indexer.Proof)
		require.Equal(t, "egress-proof", result.UCANService.Services.EgressTracker.Proof)

		// Verify PLC directory is propagated into the generated config
		require.Equal(t, "https://plc.directory", result.UCANService.PLCDirectory)

		// Verify network is read from viper
		require.Equal(t, "testnet", result.Network)
	})

	// Test cases for merged storage configuration
	// With viper-based config merging, parseAndValidateFlags merges CLI flags with base-config
	// and populates flags.storage with the merged result. generateConfig then uses flags.storage
	// directly. These tests verify that generateConfig correctly handles the merged config.

	t.Run("merged config: postgres from flags, S3 from base-config", func(t *testing.T) {
		setupViperDefaults(t)
		flags := baseFlags()
		// After viper merge in parseAndValidateFlags, storage contains both postgres and S3
		// - postgres values came from CLI flags (higher priority)
		// - S3 values came from base-config (lower priority)
		flags.storage = &storageConfig{
			database: config.DatabaseConfig{
				Postgres: config.PostgresConfig{
					URL:             "postgres://flags:user@localhost:5432/piri",
					MaxOpenConns:    20,
					MaxIdleConns:    10,
					ConnMaxLifetime: "1h",
				},
			},
			s3: &config.S3Config{
				Endpoint:     "base-s3.example.com:9000",
				BucketPrefix: "base-",
				Credentials: config.Credentials{
					AccessKeyID:     "basekey",
					SecretAccessKey: "basesecret",
				},
				Insecure: false,
			},
		}

		result, err := generateConfig(baseCfg(), flags, ownerAddress, 1, "indexer-proof", "egress-proof")
		require.NoError(t, err)

		// Both postgres and S3 should be present in the output
		require.Equal(t, "postgres://flags:user@localhost:5432/piri", result.Repo.Database.Postgres.URL)
		require.Equal(t, 20, result.Repo.Database.Postgres.MaxOpenConns)

		require.NotNil(t, result.Repo.S3)
		require.Equal(t, "base-s3.example.com:9000", result.Repo.S3.Endpoint)
		require.Equal(t, "base-", result.Repo.S3.BucketPrefix)
	})

	t.Run("merged config: S3 from flags, postgres from base-config", func(t *testing.T) {
		setupViperDefaults(t)
		flags := baseFlags()
		// After viper merge in parseAndValidateFlags, storage contains both S3 and postgres
		// - S3 values came from CLI flags (higher priority)
		// - postgres values came from base-config (lower priority)
		flags.storage = &storageConfig{
			database: config.DatabaseConfig{
				Postgres: config.PostgresConfig{
					URL:             "postgres://base:config@localhost:5432/piri",
					MaxOpenConns:    12,
					MaxIdleConns:    6,
					ConnMaxLifetime: "30m",
				},
			},
			s3: &config.S3Config{
				Endpoint:     "flags-s3.example.com:9000",
				BucketPrefix: "flags-",
				Credentials: config.Credentials{
					AccessKeyID:     "flagskey",
					SecretAccessKey: "flagssecret",
				},
				Insecure: true,
			},
		}

		result, err := generateConfig(baseCfg(), flags, ownerAddress, 1, "indexer-proof", "egress-proof")
		require.NoError(t, err)

		// Both S3 and postgres should be present in the output
		require.NotNil(t, result.Repo.S3)
		require.Equal(t, "flags-s3.example.com:9000", result.Repo.S3.Endpoint)
		require.Equal(t, "flags-", result.Repo.S3.BucketPrefix)
		require.True(t, result.Repo.S3.Insecure)

		require.Equal(t, "postgres://base:config@localhost:5432/piri", result.Repo.Database.Postgres.URL)
	})

	t.Run("merged config: flags override base-config for same field", func(t *testing.T) {
		setupViperDefaults(t)
		flags := baseFlags()
		// After viper merge, flag values take precedence over base-config values
		// for the same fields
		flags.storage = &storageConfig{
			database: config.DatabaseConfig{
				Postgres: config.PostgresConfig{
					URL:             "postgres://flags:winner@localhost:5432/piri",
					MaxOpenConns:    50,
					MaxIdleConns:    25,
					ConnMaxLifetime: "2h",
				},
			},
			s3: &config.S3Config{
				Endpoint:     "flags-s3.example.com:9000",
				BucketPrefix: "flags-winner-",
			},
		}

		result, err := generateConfig(baseCfg(), flags, ownerAddress, 1, "indexer-proof", "egress-proof")
		require.NoError(t, err)

		// Flag values should be used (they had higher priority during viper merge)
		require.Equal(t, "postgres://flags:winner@localhost:5432/piri", result.Repo.Database.Postgres.URL)
		require.Equal(t, 50, result.Repo.Database.Postgres.MaxOpenConns)
		require.Equal(t, "flags-s3.example.com:9000", result.Repo.S3.Endpoint)
		require.Equal(t, "flags-winner-", result.Repo.S3.BucketPrefix)
	})

	// The payee only matters at first registration, but init writes it so
	// the server's own register path pays the same address.
	t.Run("payee address flag", func(t *testing.T) {
		generate := func(t *testing.T, args ...string) config.FullServerConfig {
			t.Helper()
			t.Setenv("PIRI_PDP_LOTUS_AUTH_TOKEN", "fixture-lotus-token")
			var got config.FullServerConfig
			_, err := toml.Decode(string(generateGoldenConfig(t, append([]string{
				"--network=" + string(presets.AvailableNetworks[0]),
				"--db-postgres-url=postgres://piri@db.example.com:5432/piri",
			}, args...))), &got)
			require.NoError(t, err)
			return got
		}

		require.Empty(t, generate(t).PDPService.PayeeAddress)
		payee := "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed" // EIP-55 checksummed, written verbatim
		require.Equal(t, payee, generate(t, "--payee-address="+payee).PDPService.PayeeAddress)
	})

	t.Run("invalid payee address flag", func(t *testing.T) {
		for _, payee := range []string{"not-an-address", "0x0000000000000000000000000000000000000000"} {
			t.Setenv("PIRI_PDP_LOTUS_AUTH_TOKEN", "fixture-lotus-token")
			cmd := &cobra.Command{Use: "init"}
			addInitFlags(cmd)
			require.NoError(t, cmd.ParseFlags(append(append([]string{
				"--network=" + string(presets.AvailableNetworks[0]),
				"--db-postgres-url=postgres://piri@db.example.com:5432/piri",
			}, goldenCommonArgs...), "--payee-address="+payee)))
			_, err := parseAndValidateFlags(cmd)
			require.ErrorContains(t, err, "--payee-address")
		}
	})
}

// The base config's [telemetry] section has to survive init: it is the only way
// an operator who drives init through --base-config can point Piri at their own
// collector.
func TestBaseConfigTelemetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "base-config.toml")
	require.NoError(t, os.WriteFile(path, []byte(`
[telemetry]
environment = "staging"

[[telemetry.metrics]]
endpoint = "host.docker.internal:4318"
insecure = true
publish_interval = "30s"
`), 0o600))

	baseValues, err := loadBaseConfig(path)
	require.NoError(t, err)

	publicURL, err := url.Parse("https://example.com")
	require.NoError(t, err)
	flags := &initFlags{publicURL: publicURL, baseConfig: baseValues}

	generated, err := generateConfig(&appcfg.AppConfig{}, flags, common.Address{}, 1, "", "")
	require.NoError(t, err)

	// Round-trip through the file init writes and the loader serve reads it
	// with, so the check covers the encoding of publish_interval too.
	var buf bytes.Buffer
	require.NoError(t, toml.NewEncoder(&buf).Encode(generated))

	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.SetConfigType("toml")
	require.NoError(t, viper.ReadConfig(&buf))
	var loaded config.FullServerConfig
	require.NoError(t, viper.Unmarshal(&loaded))

	require.Equal(t, config.TelemetryConfig{
		Environment: "staging",
		Metrics: []config.TelemetryCollectorConfig{{
			Endpoint:        "host.docker.internal:4318",
			Insecure:        true,
			PublishInterval: 30 * time.Second,
		}},
	}, loaded.Telemetry)
}

// A collector with no endpoint is rejected by telemetry setup at startup, which
// is long after `piri init` has registered the provider, created the proof set
// and registered the delegator. loadBaseConfig catches it before any of that.
func TestBaseConfigTelemetryRejectsCollectorWithoutEndpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "base-config.toml")
	require.NoError(t, os.WriteFile(path, []byte(`
[[telemetry.metrics]]
insecure = true
`), 0o600))

	_, err := loadBaseConfig(path)
	require.ErrorContains(t, err, "endpoint")
}

// Init creates the proof set under the base config's storage terms ID, so a
// malformed ID fails before anything happens on chain.
func TestBaseConfigRejectsMalformedStorageTermsID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "base-config.toml")
	require.NoError(t, os.WriteFile(path, []byte(`
[pdp]
storage_terms_id = "0x46f3d4"
`), 0o600))

	_, err := loadBaseConfig(path)
	require.ErrorContains(t, err, "invalid pdp.storage_terms_id")
}

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "piri-config.toml")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o644))

	require.NoError(t, writeFileAtomic(path, []byte("new"), 0o600))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new", string(data))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "temporary file left behind")

	// A failure is returned rather than swallowed.
	require.Error(t, writeFileAtomic(filepath.Join(dir, "missing", "piri-config.toml"), []byte("x"), 0o600))
}

// A symlinked config keeps its link: the file it points to is replaced.
func TestWriteFileAtomicSymlink(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "real"), 0o700))
	target := filepath.Join(dir, "real", "piri-config.toml")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o644))
	link := filepath.Join(dir, "piri-config.toml")
	require.NoError(t, os.Symlink(filepath.Join("real", "piri-config.toml"), link))

	require.NoError(t, writeFileAtomic(link, []byte("new"), 0o600))

	info, err := os.Lstat(link)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink, "link replaced by a regular file")
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "new", string(data))
	info, err = os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	for _, d := range []string{dir, filepath.Dir(target)} {
		entries, err := os.ReadDir(d)
		require.NoError(t, err)
		for _, e := range entries {
			require.NotContains(t, e.Name(), ".tmp-", "temporary file left behind")
		}
	}
}

func TestParseAndValidateFlags_S3Path(t *testing.T) {
	parse := func(t *testing.T, args ...string) (*initFlags, error) {
		t.Helper()
		t.Setenv("PIRI_PDP_LOTUS_AUTH_TOKEN", "fixture-lotus-token")
		cmd := &cobra.Command{Use: "init"}
		addInitFlags(cmd)
		allArgs := append(append([]string{
			"--network=" + string(presets.AvailableNetworks[0]),
			"--db-postgres-url=postgres://piri@db.example.com:5432/piri",
		}, goldenCommonArgs...), args...)
		require.NoError(t, cmd.ParseFlags(allArgs))
		if err := cmd.ValidateFlagGroups(); err != nil {
			return nil, err
		}
		return parseAndValidateFlags(cmd)
	}

	t.Run("--s3-path sets the S3 path", func(t *testing.T) {
		flags, err := parse(t, "--s3-endpoint=ist.example.com", "--s3-path=fil-one/piri-0/")
		require.NoError(t, err)
		require.Equal(t, &config.S3Config{Endpoint: "ist.example.com", Path: "fil-one/piri-0/"}, flags.storage.s3)
	})

	rejectedCases := []struct {
		description string
		args        []string
		message     string
	}{
		{
			description: "both --s3-bucket-prefix and --s3-path",
			args:        []string{"--s3-endpoint=ist.example.com", "--s3-bucket-prefix=piri-", "--s3-path=fil-one/"},
			message:     "s3-bucket-prefix s3-path",
		},
		{
			description: "--s3-bucket-prefix with a slash",
			args:        []string{"--s3-endpoint=ist.example.com", "--s3-bucket-prefix=fil-one/piri-0/"},
			message:     "set path to keep the objects in a folder",
		},
		{
			description: "--s3-path whose folder lacks a trailing slash",
			args:        []string{"--s3-endpoint=ist.example.com", "--s3-path=fil-one/piri-0"},
			message:     `must end with "/"`,
		},
	}
	for _, tc := range rejectedCases {
		t.Run("rejects "+tc.description, func(t *testing.T) {
			_, err := parse(t, tc.args...)
			require.ErrorContains(t, err, tc.message)
		})
	}
}

func TestParseAndValidateFlags_BaseConfigS3Path(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "generated-config", "base-config.toml"))
	require.NoError(t, err)
	withPath := strings.Replace(string(fixture), `bucket_prefix = "fixture-"`, `path = "fixture/piri-0/"`, 1)
	require.NotEqual(t, string(fixture), withPath, "the fixture no longer sets bucket_prefix = \"fixture-\"")
	baseConfig := filepath.Join(t.TempDir(), "base-config.toml")
	require.NoError(t, os.WriteFile(baseConfig, []byte(withPath), 0o600))

	t.Setenv("PIRI_PDP_LOTUS_AUTH_TOKEN", "fixture-lotus-token")
	cmd := &cobra.Command{Use: "init"}
	addInitFlags(cmd)
	require.NoError(t, cmd.ParseFlags(append(append([]string{}, goldenCommonArgs...),
		"--base-config="+baseConfig, "--registrar-url=https://registrar.example.com")))
	flags, err := parseAndValidateFlags(cmd)
	require.NoError(t, err)

	require.Equal(t, "fixture/piri-0/", flags.storage.s3.Path)
}

// A payee in the base config is registered like the flag's, and the flag
// overrides it.
func TestParseAndValidateFlags_BaseConfigPayee(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "generated-config", "base-config.toml"))
	require.NoError(t, err)
	const basePayee = "0x8901234567890123456789012345678901234567"
	require.Contains(t, string(fixture), `payee_address = "`+basePayee+`"`)

	parse := func(t *testing.T, baseConfig string, args ...string) (*initFlags, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "base-config.toml")
		require.NoError(t, os.WriteFile(path, []byte(baseConfig), 0o600))
		t.Setenv("PIRI_PDP_LOTUS_AUTH_TOKEN", "fixture-lotus-token")
		cmd := &cobra.Command{Use: "init"}
		addInitFlags(cmd)
		require.NoError(t, cmd.ParseFlags(append(append([]string{}, goldenCommonArgs...),
			append([]string{"--base-config=" + path, "--registrar-url=https://registrar.example.com"}, args...)...)))
		return parseAndValidateFlags(cmd)
	}

	t.Run("from the base config", func(t *testing.T) {
		flags, err := parse(t, string(fixture))
		require.NoError(t, err)
		require.Equal(t, basePayee, flags.payeeAddress)
		got, err := initPDPServiceConfig(flags, common.HexToAddress("0x9012345678901234567890123456789012345678")).ToAppConfig()
		require.NoError(t, err)
		require.Equal(t, common.HexToAddress(basePayee), got.PayeeAddress)
	})

	t.Run("flag overrides the base config", func(t *testing.T) {
		const flagPayee = "0x00000000000000000000000000000000000000bb"
		flags, err := parse(t, string(fixture), "--payee-address="+flagPayee)
		require.NoError(t, err)
		require.Equal(t, flagPayee, flags.payeeAddress)
	})

	t.Run("invalid base config payee", func(t *testing.T) {
		_, err := parse(t, strings.Replace(string(fixture), basePayee, "0x0000000000000000000000000000000000000000", 1))
		require.ErrorContains(t, err, "pdp.payee_address in --base-config")
	})
}

func TestWarnPayeeMismatch(t *testing.T) {
	registered := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	warning := func(configured string) string {
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetErr(&out)
		warnPayeeMismatch(cmd, configured, registered)
		return out.String()
	}
	require.Empty(t, warning(""))
	require.Empty(t, warning("0x00000000000000000000000000000000000000AA"))
	require.Contains(t, warning("0x00000000000000000000000000000000000000bb"), "already registered with payee "+registered.String())
}

func TestParseAndValidateFlags_Database(t *testing.T) {
	const dbURL = "postgres://piri@db.example.com:5432/piri"
	parse := func(t *testing.T, args ...string) (*initFlags, error) {
		t.Helper()
		t.Setenv("PIRI_PDP_LOTUS_AUTH_TOKEN", "fixture-lotus-token")
		cmd := &cobra.Command{Use: "init"}
		addInitFlags(cmd)
		allArgs := append(append([]string{"--network=" + string(presets.AvailableNetworks[0])}, goldenCommonArgs...), args...)
		require.NoError(t, cmd.ParseFlags(allArgs))
		return parseAndValidateFlags(cmd)
	}

	acceptedCases := []struct {
		description string
		args        []string
	}{
		{description: "--db-postgres-url alone", args: []string{"--db-postgres-url=" + dbURL}},
		{description: "with --db-type=postgres", args: []string{"--db-type=postgres", "--db-postgres-url=" + dbURL}},
	}
	for _, tc := range acceptedCases {
		t.Run(tc.description, func(t *testing.T) {
			flags, err := parse(t, tc.args...)
			require.NoError(t, err)
			require.Equal(t, dbURL, flags.storage.database.Postgres.URL)
		})
	}

	rejectedCases := []struct {
		description string
		args        []string
		message     string
	}{
		{description: "no database", message: "a PostgreSQL database is required"},
		{description: "--db-type=postgres without a URL", args: []string{"--db-type=postgres"}, message: "a PostgreSQL database is required"},
		{description: "--db-type=sqlite", args: []string{"--db-type=sqlite", "--db-postgres-url=" + dbURL}, message: `--db-type "sqlite" is not supported`},
		{description: "pool flags without a URL", args: []string{"--db-postgres-max-open-conns=10"}, message: "a PostgreSQL database is required"},
		{description: "invalid --db-postgres-conn-max-lifetime", args: []string{"--db-postgres-url=" + dbURL, "--db-postgres-conn-max-lifetime=soon"}, message: "invalid PostgreSQL connection max lifetime"},
	}
	for _, tc := range rejectedCases {
		t.Run(tc.description, func(t *testing.T) {
			_, err := parse(t, tc.args...)
			require.ErrorContains(t, err, tc.message)
		})
	}
}

func TestParseAndValidateFlags_BaseConfigDatabase(t *testing.T) {
	baseConfig := filepath.Join("testdata", "generated-config", "base-config.toml")
	parse := func(t *testing.T, args ...string) (*initFlags, error) {
		t.Helper()
		t.Setenv("PIRI_PDP_LOTUS_AUTH_TOKEN", "fixture-lotus-token")
		cmd := &cobra.Command{Use: "init"}
		addInitFlags(cmd)
		allArgs := append(append([]string{}, goldenCommonArgs...),
			"--base-config="+baseConfig, "--registrar-url=https://registrar.example.com")
		require.NoError(t, cmd.ParseFlags(append(allArgs, args...)))
		return parseAndValidateFlags(cmd)
	}
	fixture := config.PostgresConfig{
		URL:             "postgres://piri:fixture-db-password@db.example.com:5432/piri?sslmode=disable",
		MaxOpenConns:    17,
		MaxIdleConns:    13,
		ConnMaxLifetime: "45m",
	}

	cases := []struct {
		description string
		args        []string
		expected    func(config.PostgresConfig) config.PostgresConfig
	}{
		{
			description: "no flags keep the base config",
			expected:    func(c config.PostgresConfig) config.PostgresConfig { return c },
		},
		{
			description: "a pool flag overrides only its field",
			args:        []string{"--db-postgres-max-open-conns=40"},
			expected: func(c config.PostgresConfig) config.PostgresConfig {
				c.MaxOpenConns = 40
				return c
			},
		},
		{
			description: "the URL flag keeps the base pool settings",
			args:        []string{"--db-postgres-url=postgres://piri@other.example.com:5432/piri"},
			expected: func(c config.PostgresConfig) config.PostgresConfig {
				c.URL = "postgres://piri@other.example.com:5432/piri"
				return c
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			flags, err := parse(t, tc.args...)
			require.NoError(t, err)
			require.Equal(t, tc.expected(fixture), flags.storage.database.Postgres)
		})
	}
}

// fakeProofSets stands in for the PDP service's proof set calls.
type fakeProofSets struct {
	proofSets []types.ProofSet
	pending   []common.Hash
	// createTx is the hash CreateProofSet returns.
	createTx common.Hash
	// statuses are returned by successive GetProofSetStatus calls; the last
	// one repeats.
	statuses []types.ProofSetStatus

	creates  int
	statusOf []common.Hash
}

func (f *fakeProofSets) ListProofSets(context.Context) ([]types.ProofSet, error) {
	return f.proofSets, nil
}

func (f *fakeProofSets) PendingProofSetCreates(context.Context) ([]common.Hash, error) {
	return f.pending, nil
}

func (f *fakeProofSets) CreateProofSet(context.Context) (common.Hash, error) {
	f.creates++
	return f.createTx, nil
}

func (f *fakeProofSets) GetProofSetStatus(_ context.Context, tx common.Hash) (*types.ProofSetStatus, error) {
	f.statusOf = append(f.statusOf, tx)
	i := min(len(f.statusOf), len(f.statuses)) - 1
	status := f.statuses[i]
	status.TxHash = tx
	return &status, nil
}

var (
	pendingTx  = common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111")
	pendingTx2 = common.HexToHash("0x2222222222222222222222222222222222222222222222222222222222222222")
	createdTx  = common.HexToHash("0x3333333333333333333333333333333333333333333333333333333333333333")
)

func TestSetupProofSet(t *testing.T) {
	cases := []struct {
		description string
		fake        fakeProofSets
		// expectedID is the proof set returned; zero means an error is expected.
		expectedID uint64
		// errContains are substrings of the expected error.
		errContains []string
		// outContains are substrings of what init prints.
		outContains []string
		creates     int
		// waitsOn is the transaction init polls, if any.
		waitsOn common.Hash
	}{
		{
			description: "one existing proof set is used",
			fake:        fakeProofSets{proofSets: []types.ProofSet{{ID: 7}}},
			expectedID:  7,
		},
		{
			description: "two existing proof sets are refused",
			fake:        fakeProofSets{proofSets: []types.ProofSet{{ID: 7}, {ID: 8}}},
			errContains: []string{"multiple proof sets exist"},
		},
		{
			description: "one pending creation that confirms is adopted",
			fake: fakeProofSets{
				pending: []common.Hash{pendingTx},
				statuses: []types.ProofSetStatus{
					{TxStatus: "pending"},
					{TxStatus: "confirmed", Created: true, ID: 9},
				},
			},
			expectedID:  9,
			outContains: []string{pendingTx.Hex(), "waiting"},
			waitsOn:     pendingTx,
		},
		{
			description: "one pending creation that reverts stops the wait",
			fake: fakeProofSets{
				pending: []common.Hash{pendingTx},
				statuses: []types.ProofSetStatus{
					{TxStatus: "pending"},
					{TxStatus: "confirmed", Failed: true},
				},
			},
			errContains: []string{pendingTx.Hex(), "failed"},
			waitsOn:     pendingTx,
		},
		{
			description: "two pending creations are refused",
			fake:        fakeProofSets{pending: []common.Hash{pendingTx, pendingTx2}},
			errContains: []string{pendingTx.Hex(), pendingTx2.Hex()},
		},
		{
			description: "nothing creates a proof set once",
			fake: fakeProofSets{
				createTx: createdTx,
				statuses: []types.ProofSetStatus{
					{TxStatus: "pending"},
					{TxStatus: "confirmed", Created: true, ID: 11},
				},
			},
			expectedID:  11,
			outContains: []string{createdTx.Hex()},
			creates:     1,
			waitsOn:     createdTx,
		},
	}
	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetErr(&out)
			fake := tc.fake

			id, err := setupProofSet(t.Context(), cmd, &fake, time.Millisecond)

			if tc.expectedID == 0 {
				require.Error(t, err)
				for _, s := range tc.errContains {
					require.ErrorContains(t, err, s)
				}
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.expectedID, id)
			}
			for _, s := range tc.outContains {
				require.Contains(t, out.String(), s)
			}
			require.Equal(t, tc.creates, fake.creates, "CreateProofSet calls")
			for _, tx := range fake.statusOf {
				require.Equal(t, tc.waitsOn, tx, "polled transaction")
			}
			if tc.waitsOn == (common.Hash{}) {
				require.Empty(t, fake.statusOf)
			}
		})
	}
}

func TestRequireExistingProofSet(t *testing.T) {
	const password = "fixture-db-password"
	db, err := url.Parse("postgres://piri:" + password + "@db.example.com:5432/piri?sslmode=disable")
	require.NoError(t, err)

	t.Run("passes on one confirmed proof set", func(t *testing.T) {
		fake := &fakeProofSets{proofSets: []types.ProofSet{{ID: 7}}}
		require.NoError(t, requireExistingProofSet(t.Context(), fake, *db))
		require.Zero(t, fake.creates)
	})

	refused := []struct {
		description string
		fake        fakeProofSets
		errContains []string
	}{
		{
			description: "refuses when there is nothing",
			fake:        fakeProofSets{},
		},
		{
			description: "refuses when a creation is pending",
			fake:        fakeProofSets{pending: []common.Hash{pendingTx}},
			errContains: []string{pendingTx.Hex()},
		},
	}
	for _, tc := range refused {
		t.Run(tc.description, func(t *testing.T) {
			fake := tc.fake
			err := requireExistingProofSet(t.Context(), &fake, *db)
			require.Error(t, err)
			require.ErrorContains(t, err, "db.example.com:5432")
			require.ErrorContains(t, err, `"piri"`)
			require.ErrorContains(t, err, "no proof set found")
			require.ErrorContains(t, err, "never initialised against this database")
			require.ErrorContains(t, err, "without --require-existing-proof-set")
			require.ErrorContains(t, err, "creation fee")
			for _, s := range tc.errContains {
				require.ErrorContains(t, err, s)
			}
			require.NotContains(t, err.Error(), password)
			require.Zero(t, fake.creates)
		})
	}
}

func TestParseAndValidateFlags_RequireExistingProofSet(t *testing.T) {
	parse := func(t *testing.T, args ...string) *initFlags {
		t.Helper()
		t.Setenv("PIRI_PDP_LOTUS_AUTH_TOKEN", "fixture-lotus-token")
		cmd := &cobra.Command{Use: "init"}
		addInitFlags(cmd)
		allArgs := append(append([]string{
			"--network=" + string(presets.AvailableNetworks[0]),
			"--db-postgres-url=postgres://piri@db.example.com:5432/piri",
		}, goldenCommonArgs...), args...)
		require.NoError(t, cmd.ParseFlags(allArgs))
		flags, err := parseAndValidateFlags(cmd)
		require.NoError(t, err)
		return flags
	}

	require.False(t, parse(t).requireExistingProofSet)
	require.True(t, parse(t, "--require-existing-proof-set").requireExistingProofSet)
}

// Base configs written before the rename set the deprecated usdfc_token; init
// reads it as payment_token, and refuses a base config whose two keys
// disagree.
func TestLoadBaseConfigPaymentToken(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "generated-config", "base-config.toml"))
	require.NoError(t, err)
	const fixtureLine = `payment_token = "0x6789012345678901234567890123456789012345"`
	require.Contains(t, string(fixture), fixtureLine)
	const otherToken = "0xCaBab4e06A411c374d7BCFC8DF0f84D87f5c0d13"

	writeBaseConfig := func(t *testing.T, replacement string) string {
		path := filepath.Join(t.TempDir(), "base-config.toml")
		require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(fixture), fixtureLine, replacement, 1)), 0o600))
		return path
	}

	t.Run("deprecated usdfc_token alone sets the payment token", func(t *testing.T) {
		values, err := loadBaseConfig(writeBaseConfig(t, `usdfc_token = "`+otherToken+`"`))
		require.NoError(t, err)
		require.Equal(t, otherToken, values.paymentTokenAddress)
	})

	t.Run("payment_token and usdfc_token that disagree are refused", func(t *testing.T) {
		_, err := loadBaseConfig(writeBaseConfig(t, fixtureLine+"\nusdfc_token = \""+otherToken+`"`))
		require.ErrorContains(t, err, "name different tokens")
	})
}
