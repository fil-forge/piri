package setup

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/ethereum/go-ethereum/common"
	"github.com/fil-forge/libforge/commands/blob"
	replicacmds "github.com/fil-forge/libforge/commands/blob/replica"
	"github.com/fil-forge/libforge/commands/pdp"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/delegation"
	logging "github.com/ipfs/go-log/v2"
	"github.com/samber/lo"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"
	"go.uber.org/zap/zapcore"

	"github.com/fil-forge/piri/pkg/pdp/types"

	"github.com/fil-forge/piri/pkg/store/local/keystore"
	"github.com/fil-forge/piri/pkg/wallet"

	delgclient "github.com/fil-forge/delegator/client"

	"github.com/fil-forge/piri/pkg/config"
	appcfg "github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/curiopdp"
	"github.com/fil-forge/piri/pkg/fx/app"
	"github.com/fil-forge/piri/pkg/pdp/service"
	"github.com/fil-forge/piri/pkg/presets"
)

var log = logging.Logger("cmd/init")

var InitCmd = &cobra.Command{
	Use:   "init",
	Args:  cobra.NoArgs,
	Short: "Initialize your piri node in the storacha network",
	RunE:  doInit,
}

func init() {
	addInitFlags(InitCmd)
	InitCmd.SetOut(os.Stdout)
	InitCmd.SetErr(os.Stderr)
}

// addInitFlags registers init's flags on cmd. Tests parse them on a fresh
// command so they go through the same flag handling as `piri init`.
func addInitFlags(cmd *cobra.Command) {
	cmd.Flags().String(
		"network",
		"",
		fmt.Sprintf("Network the node will operate on. This will set default values for service URLs and DIDs and contract addresses. Available values are: %q", presets.AvailableNetworks),
	)

	// Required flags
	cmd.Flags().String("host", "localhost", "Host Piri listens for connections on")
	cmd.Flags().Uint("port", 3000, "Port Piri listens for connections on")
	cmd.Flags().String("data-dir", "", "Path to a data directory Piri will maintain its permanent state in")
	cmd.Flags().String("temp-dir", "", "Path to a temporary directory Piri will maintain ephemeral state in")
	cmd.Flags().String("blob-dir", "", "Path to a directory for blob bytes and IPNI adverts when blobs are stored on the filesystem (default: the data directory)")
	cmd.Flags().String("key-file", "", "Path to a PEM file containing ed25519 private key used as Piri's identity on the Forge network")
	cmd.Flags().String("wallet-file", "", "Path to a file containing a delegated filecoin address private key in hex format")
	cmd.Flags().String("lotus-endpoint", "", "API endpoint of the Lotus node Piri will use to interact with the blockchain")
	cmd.Flags().String("operator-email", "", "Email address of the piri operator (your email address for contact with the Forge team)")
	cmd.Flags().String("public-url", "", "URL Piri will advertise to the Forge network")
	cmd.Flags().String(
		"payee-address",
		"",
		"Address that receives this node's storage payments (default: the wallet's address). Applies only when the node first registers",
	)
	cmd.Flags().Bool(
		"require-existing-proof-set",
		false,
		"Fail unless the database already holds this node's proof set, instead of creating one and paying the creation fee",
	)

	cobra.CheckErr(cmd.MarkFlagRequired("data-dir"))
	cobra.CheckErr(cmd.MarkFlagRequired("temp-dir"))
	cobra.CheckErr(cmd.MarkFlagRequired("key-file"))
	cobra.CheckErr(cmd.MarkFlagRequired("wallet-file"))
	cobra.CheckErr(cmd.MarkFlagRequired("lotus-endpoint"))
	cobra.CheckErr(cmd.MarkFlagRequired("operator-email"))
	cobra.CheckErr(cmd.MarkFlagRequired("public-url"))

	// did:plc resolution is always available; an omitted or empty value falls
	// back to the default PLC directory. Set a non-empty value to override it.
	cmd.Flags().String(
		"plc-directory",
		config.DefaultPLCDirectory,
		"did:plc directory URL used to resolve did:plc identities (defaults to https://plc.directory)",
	)

	// Database configuration flags (PostgreSQL is the only supported backend)
	cmd.Flags().String("db-postgres-url", "", "PostgreSQL connection URL (required unless provided via --base-config)")
	cmd.Flags().Int("db-postgres-max-open-conns", 5, "PostgreSQL max open connections (default: 5)")
	cmd.Flags().Int("db-postgres-max-idle-conns", 5, "PostgreSQL max idle connections (default: 5)")
	cmd.Flags().String("db-postgres-conn-max-lifetime", "30m", "PostgreSQL connection max lifetime (e.g. '30m')")
	// Deployment scripts pass --db-type=postgres, so the flag stays accepted
	// with that one value.
	cmd.Flags().String("db-type", "postgres", "Database backend; 'postgres' is the only supported value")
	_ = cmd.Flags().MarkDeprecated("db-type", "PostgreSQL is the only supported database; drop the flag")

	// S3 storage configuration flags
	cmd.Flags().String("s3-endpoint", "", "S3-compatible storage endpoint (e.g. minio.example.com:9000)")
	cmd.Flags().String("s3-bucket-prefix", "", "Prefix for the name of Piri's own S3 bucket ('piri-' creates the bucket piri-pdp)")
	cmd.Flags().String("s3-path", "", "S3 bucket shared with other data, optionally followed by a folder ending with '/' ('fil-one/piri-0/' stores under piri-0/ in the bucket fil-one)")
	cmd.Flags().String("s3-access-key-id", "", "S3 access key ID")
	cmd.Flags().String("s3-secret-access-key", "", "S3 secret access key")
	cmd.Flags().Bool("s3-insecure", false, "Disable SSL for S3 (development only)")
	cmd.MarkFlagsMutuallyExclusive("s3-bucket-prefix", "s3-path")

	cmd.Flags().String(
		"registrar-url",
		"",
		"[Advanced] URL of the registrar service. Required when using --base-config.")
	cobra.CheckErr(cmd.Flags().MarkHidden("registrar-url"))

	// base-config provides an alternative to --network for custom or local development environments.
	// It defines the network identity: which blockchain (chain ID), which smart contracts to interact
	// with, and which Forge services (signing, upload, indexer, etc.) to connect to.
	// It may also optionally include storage backend configuration (database, S3 settings)
	// which will be used unless overridden by explicit flags.
	cmd.Flags().String(
		"base-config",
		"",
		"[Advanced] Path to network config TOML defining chain ID, contract addresses, and service endpoints. Use instead of --network for custom/local environments. May include storage backend settings (database, S3).")
	cobra.CheckErr(cmd.Flags().MarkHidden("base-config"))
	// cannot use base-config and network flag together since both define network identity
	cmd.MarkFlagsMutuallyExclusive("base-config", "network")
}

// initFlags holds all the parsed command flags
type initFlags struct {
	network   presets.Network
	host      string
	port      uint
	dataDir   string
	tempDir   string
	blobDir   string
	keyFile   string
	publicURL *url.URL
	// insecureDIDResolution is whether did:web documents are fetched over HTTP.
	insecureDIDResolution bool
	walletPath            string
	lotusEndpoint         string
	lotusAuthToken        string
	operatorEmail         string
	delegatorURL          string
	plcDirectory          string
	// payeeAddress receives the node's payments; empty means the wallet's
	// address. Only used when the node first registers.
	payeeAddress string
	// requireExistingProofSet makes init fail unless the database already
	// holds exactly one confirmed proof set.
	requireExistingProofSet bool
	// baseConfig holds values from --base-config or network presets
	baseConfig *baseConfigValues
	// storage holds storage backend configuration (S3/Postgres)
	storage *storageConfig
}

// storageConfig holds storage configuration parsed from flags or base-config
type storageConfig struct {
	database config.DatabaseConfig
	s3       *config.S3Config
}

// baseConfigValues holds service and contract configuration from base config or presets
type baseConfigValues struct {
	network                 string // for telemetry identification only
	signingServiceDID       string
	signingServiceURL       string
	uploadServiceDID        did.DID
	uploadServiceURL        string
	verifierAddress         string
	providerRegistryAddress string
	serviceAddress          string
	serviceViewAddress      string
	paymentsAddress         string
	paymentTokenAddress     string
	chainID                 string
	payerAddress            string
	payeeAddress            string
	// storageTermsID is the FWSS storage terms ID the proof set is created
	// under; empty means the legacy terms. Only a base config sets it.
	storageTermsID          string
	indexingServiceDID      string
	indexingServiceURL      string
	egressTrackerServiceDID string
	egressTrackerServiceURL string
	ipniAnnounceURLs        []string
	// Storage configuration from base-config
	database config.DatabaseConfig
	s3Config *config.S3Config
	// Telemetry collectors from base-config, copied into the generated config
	// as-is
	telemetry config.TelemetryConfig
}

// baseConfig represents the structure of the base config TOML file
type baseConfig struct {
	Network   string                 `toml:"network"`
	PDP       basePDPConfig          `toml:"pdp"`
	UCAN      baseUCANConfig         `toml:"ucan"`
	Repo      baseRepoConfig         `toml:"repo"`
	Telemetry config.TelemetryConfig `toml:"telemetry"`
}

// baseRepoConfig holds storage configuration from base config TOML file
type baseRepoConfig struct {
	Database config.DatabaseConfig `toml:"database,omitempty"`
	S3       *config.S3Config      `toml:"s3,omitempty"`
}

type basePDPConfig struct {
	SigningService struct {
		DID string `toml:"did"`
		URL string `toml:"url"`
	} `toml:"signing_service"`
	Contracts struct {
		Verifier         string `toml:"verifier"`
		ProviderRegistry string `toml:"provider_registry"`
		Service          string `toml:"service"`
		ServiceView      string `toml:"service_view"`
		Payments         string `toml:"payments"`
		PaymentToken     string `toml:"payment_token"`
		// Deprecated alias of payment_token.
		USDFCToken string `toml:"usdfc_token"`
	} `toml:"contracts"`
	ChainID        string `toml:"chain_id"`
	PayerAddress   string `toml:"payer_address"`
	PayeeAddress   string `toml:"payee_address"`
	StorageTermsID string `toml:"storage_terms_id"`
}

type baseUCANConfig struct {
	Services struct {
		Indexer struct {
			DID string `toml:"did"`
			URL string `toml:"url"`
		} `toml:"indexer"`
		EgressTracker struct {
			DID string `toml:"did"`
			URL string `toml:"url"`
		} `toml:"etracker"`
		Upload struct {
			DID string `toml:"did"`
			URL string `toml:"url"`
		} `toml:"upload"`
		Publisher struct {
			IPNIAnnounceURLs []string `toml:"ipni_announce_urls"`
		} `toml:"publisher"`
		PrincipalMapping map[string]string `toml:"principal_mapping"`
	} `toml:"services"`
}

// loadBaseConfig loads configuration values from a base config TOML file
func loadBaseConfig(path string) (*baseConfigValues, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading base config file: %w", err)
	}

	var cfg baseConfig
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing base config file: %w", err)
	}

	// Every collector needs an endpoint, and nothing downstream checks before
	// telemetry setup refuses it at startup. Without this, `piri init` would
	// register the provider, create the proof set and register the delegator,
	// and only then write a config that `serve full` cannot start from.
	if err := cfg.Telemetry.Validate(); err != nil {
		return nil, fmt.Errorf("validating base config telemetry: %w", err)
	}

	// Init creates the proof set under this ID, so a malformed one has to fail
	// before anything happens on chain.
	if cfg.PDP.StorageTermsID != "" {
		if _, err := config.ParseStorageTermsID(cfg.PDP.StorageTermsID); err != nil {
			return nil, fmt.Errorf("invalid pdp.storage_terms_id in base config: %w", err)
		}
	}

	paymentToken, err := config.ResolvePaymentToken(cfg.PDP.Contracts.PaymentToken, cfg.PDP.Contracts.USDFCToken)
	if err != nil {
		return nil, fmt.Errorf("invalid base config: %w", err)
	}

	uploadServiceDID := did.Undef
	if cfg.UCAN.Services.Upload.DID != "" {
		uploadServiceDID, err = did.Parse(cfg.UCAN.Services.Upload.DID)
		if err != nil {
			return nil, fmt.Errorf("parsing upload service DID: %w", err)
		}
	}

	return &baseConfigValues{
		network:                 cfg.Network,
		signingServiceDID:       cfg.PDP.SigningService.DID,
		signingServiceURL:       cfg.PDP.SigningService.URL,
		uploadServiceDID:        uploadServiceDID,
		uploadServiceURL:        cfg.UCAN.Services.Upload.URL,
		verifierAddress:         cfg.PDP.Contracts.Verifier,
		providerRegistryAddress: cfg.PDP.Contracts.ProviderRegistry,
		serviceAddress:          cfg.PDP.Contracts.Service,
		serviceViewAddress:      cfg.PDP.Contracts.ServiceView,
		paymentsAddress:         cfg.PDP.Contracts.Payments,
		paymentTokenAddress:     paymentToken,
		chainID:                 cfg.PDP.ChainID,
		payerAddress:            cfg.PDP.PayerAddress,
		payeeAddress:            cfg.PDP.PayeeAddress,
		storageTermsID:          cfg.PDP.StorageTermsID,
		indexingServiceDID:      cfg.UCAN.Services.Indexer.DID,
		indexingServiceURL:      cfg.UCAN.Services.Indexer.URL,
		egressTrackerServiceDID: cfg.UCAN.Services.EgressTracker.DID,
		egressTrackerServiceURL: cfg.UCAN.Services.EgressTracker.URL,
		ipniAnnounceURLs:        cfg.UCAN.Services.Publisher.IPNIAnnounceURLs,
		database:                cfg.Repo.Database,
		s3Config:                cfg.Repo.S3,
		telemetry:               cfg.Telemetry,
	}, nil
}

// loadPresets loads network-specific presets and returns base config values
func loadPresets(cmd *cobra.Command) (presets.Network, *baseConfigValues, error) {
	// Check if base config is provided
	baseConfigPath, err := cmd.Flags().GetString("base-config")
	if err != nil {
		return presets.Network(""), nil, fmt.Errorf("error reading --base-config: %w", err)
	}

	networkStr, err := cmd.Flags().GetString("network")
	if err != nil {
		return presets.Network(""), nil, fmt.Errorf("error reading --network: %w", err)
	}

	// Validate: can't use both --network and --base-config
	if baseConfigPath != "" && networkStr != "" {
		return presets.Network(""), nil, fmt.Errorf("--network and --base-config are mutually exclusive")
	}

	// Must have either --network or --base-config
	if baseConfigPath == "" && networkStr == "" {
		return presets.Network(""), nil, fmt.Errorf("either --network or --base-config must be specified")
	}

	// If base config is provided, load it and return
	if baseConfigPath != "" {
		baseValues, err := loadBaseConfig(baseConfigPath)
		if err != nil {
			return presets.Network(""), nil, fmt.Errorf("loading base config: %w", err)
		}
		return presets.Network(""), baseValues, nil
	}

	// Otherwise, load from network preset
	network, err := presets.ParseNetwork(networkStr)
	if err != nil {
		return presets.Network(""), nil, fmt.Errorf("loading presets: %w", err)
	}

	preset, err := presets.GetPreset(network)
	if err != nil {
		return presets.Network(""), nil, fmt.Errorf("loading presets: %w", err)
	}

	// Apply registrar URL from preset if not explicitly set
	if !cmd.Flags().Changed("registrar-url") && preset.Services.RegistrarServiceURL != nil {
		cmd.Flags().Set("registrar-url", preset.Services.RegistrarServiceURL.String())
	}

	// Convert preset to baseConfigValues
	ipniURLs := make([]string, len(preset.Services.IPNIAnnounceURLs))
	for i, u := range preset.Services.IPNIAnnounceURLs {
		ipniURLs[i] = u.String()
	}

	signingServiceDID := ""
	if preset.Services.SigningServiceDID != did.Undef {
		signingServiceDID = preset.Services.SigningServiceDID.String()
	}
	signingServiceURL := ""
	if preset.Services.SigningServiceURL != nil {
		signingServiceURL = preset.Services.SigningServiceURL.String()
	}
	uploadServiceURL := ""
	if preset.Services.UploadServiceURL != nil {
		uploadServiceURL = preset.Services.UploadServiceURL.String()
	}
	indexingServiceDID := ""
	if preset.Services.IndexingServiceDID != did.Undef {
		indexingServiceDID = preset.Services.IndexingServiceDID.String()
	}
	indexingServiceURL := ""
	if preset.Services.IndexingServiceURL != nil {
		indexingServiceURL = preset.Services.IndexingServiceURL.String()
	}
	egressTrackerDID := ""
	if preset.Services.EgressTrackerServiceDID != did.Undef {
		egressTrackerDID = preset.Services.EgressTrackerServiceDID.String()
	}
	egressTrackerURL := ""
	if preset.Services.EgressTrackerServiceURL != nil {
		egressTrackerURL = preset.Services.EgressTrackerServiceURL.String()
	}

	baseValues := &baseConfigValues{
		signingServiceDID:       signingServiceDID,
		signingServiceURL:       signingServiceURL,
		uploadServiceDID:        preset.Services.UploadServiceDID,
		uploadServiceURL:        uploadServiceURL,
		verifierAddress:         preset.SmartContracts.Verifier.String(),
		providerRegistryAddress: preset.SmartContracts.ProviderRegistry.String(),
		serviceAddress:          preset.SmartContracts.Service.String(),
		serviceViewAddress:      preset.SmartContracts.ServiceView.String(),
		paymentsAddress:         preset.SmartContracts.Payments.String(),
		paymentTokenAddress:     preset.SmartContracts.PaymentToken.String(),
		chainID:                 preset.SmartContracts.ChainID.String(),
		payerAddress:            preset.SmartContracts.PayerAddress.String(),
		indexingServiceDID:      indexingServiceDID,
		indexingServiceURL:      indexingServiceURL,
		egressTrackerServiceDID: egressTrackerDID,
		egressTrackerServiceURL: egressTrackerURL,
		ipniAnnounceURLs:        ipniURLs,
	}

	return network, baseValues, nil
}

// parseAndValidateFlags parses command flags and validates them
// databaseFromFlags returns the database settings init writes. A base config
// supplies every field the user did not set by flag; without one, unset flags
// take their defaults. The result must name a PostgreSQL database, since the
// PDP pipeline (Curio's harmonydb) supports no other backend.
func databaseFromFlags(cmd *cobra.Command, baseValues *baseConfigValues) (config.DatabaseConfig, error) {
	var database config.DatabaseConfig
	if baseValues != nil {
		database = baseValues.database
	}
	fromFlag := func(name string) bool {
		return baseValues == nil || cmd.Flags().Changed(name)
	}
	pg := &database.Postgres

	var err error
	if fromFlag("db-postgres-url") {
		if pg.URL, err = cmd.Flags().GetString("db-postgres-url"); err != nil {
			return config.DatabaseConfig{}, fmt.Errorf("error reading --db-postgres-url: %w", err)
		}
	}
	if fromFlag("db-postgres-max-open-conns") {
		if pg.MaxOpenConns, err = cmd.Flags().GetInt("db-postgres-max-open-conns"); err != nil {
			return config.DatabaseConfig{}, fmt.Errorf("error reading --db-postgres-max-open-conns: %w", err)
		}
	}
	if fromFlag("db-postgres-max-idle-conns") {
		if pg.MaxIdleConns, err = cmd.Flags().GetInt("db-postgres-max-idle-conns"); err != nil {
			return config.DatabaseConfig{}, fmt.Errorf("error reading --db-postgres-max-idle-conns: %w", err)
		}
	}
	if fromFlag("db-postgres-conn-max-lifetime") {
		if pg.ConnMaxLifetime, err = cmd.Flags().GetString("db-postgres-conn-max-lifetime"); err != nil {
			return config.DatabaseConfig{}, fmt.Errorf("error reading --db-postgres-conn-max-lifetime: %w", err)
		}
	}

	if pg.URL == "" {
		return config.DatabaseConfig{}, fmt.Errorf("a PostgreSQL database is required: provide --db-postgres-url or repo.database.postgres.url via --base-config (SQLite is no longer supported)")
	}
	if _, err := url.Parse(pg.URL); err != nil {
		return config.DatabaseConfig{}, fmt.Errorf("invalid PostgreSQL URL: %w", err)
	}
	if pg.ConnMaxLifetime != "" {
		if _, err := time.ParseDuration(pg.ConnMaxLifetime); err != nil {
			return config.DatabaseConfig{}, fmt.Errorf("invalid PostgreSQL connection max lifetime: %w", err)
		}
	}
	return database, nil
}

func parseAndValidateFlags(cmd *cobra.Command) (*initFlags, error) {
	// Load network presets or base config first
	network, baseValues, err := loadPresets(cmd)
	if err != nil {
		return nil, err
	}

	dataDir, err := cmd.Flags().GetString("data-dir")
	if err != nil {
		return nil, fmt.Errorf("error reading --data-dir: %w", err)
	}
	tempDir, err := cmd.Flags().GetString("temp-dir")
	if err != nil {
		return nil, fmt.Errorf("error reading --temp-dir: %w", err)
	}
	blobDir, err := cmd.Flags().GetString("blob-dir")
	if err != nil {
		return nil, fmt.Errorf("error reading --blob-dir: %w", err)
	}
	keyFile, err := cmd.Flags().GetString("key-file")
	if err != nil {
		return nil, fmt.Errorf("error reading --key-file: %w", err)
	}
	publicURL, err := cmd.Flags().GetString("public-url")
	if err != nil {
		return nil, fmt.Errorf("error reading --public-url: %w", err)
	}
	parsedURL, err := url.Parse(publicURL)
	if err != nil {
		return nil, fmt.Errorf("parsing --public-url: %w", err)
	}
	if parsedURL.Scheme == "" {
		return nil, fmt.Errorf("--public-url must include a scheme (http:// or https://)")
	}
	// Developer only, and set the way `serve full` reads it: did:web documents
	// are fetched over HTTP, so an http public URL can identify the node.
	insecureDIDResolution := viper.GetBool("ucan.insecure_did_resolution")
	// The node's DID is derived from the public URL; fail here, before
	// anything is registered, if it cannot be.
	if _, err := config.DIDFromPublicURL(*parsedURL, insecureDIDResolution); err != nil {
		return nil, fmt.Errorf("--public-url: %w", err)
	}

	walletPath, err := cmd.Flags().GetString("wallet-file")
	if err != nil {
		return nil, fmt.Errorf("error reading --wallet-file: %w", err)
	}

	lotusEndpoint, err := cmd.Flags().GetString("lotus-endpoint")
	if err != nil {
		return nil, fmt.Errorf("error reading --lotus-endpoint: %w", err)
	}

	// Auth token for the lotus endpoint. Env var only: a token on the command
	// line would land in shell history and ps output.
	lotusAuthToken := os.Getenv("PIRI_PDP_LOTUS_AUTH_TOKEN")

	operatorEmail, err := cmd.Flags().GetString("operator-email")
	if err != nil {
		return nil, fmt.Errorf("error reading --operator-email: %w", err)
	}

	delegatorURL, err := cmd.Flags().GetString("registrar-url")
	if err != nil {
		return nil, fmt.Errorf("error reading --registrar-url: %w", err)
	}

	plcDirectory, err := cmd.Flags().GetString("plc-directory")
	if err != nil {
		return nil, fmt.Errorf("error reading --plc-directory: %w", err)
	}
	// Validate up front so init fails fast rather than at serve time. An empty
	// value is allowed and falls back to the default PLC directory at serve time.
	if plcDirectory != "" {
		parsed, err := url.Parse(plcDirectory)
		if err != nil {
			return nil, fmt.Errorf("parsing --plc-directory: %w", err)
		}
		if parsed.Scheme == "" {
			return nil, fmt.Errorf("--plc-directory must include a scheme (http:// or https://)")
		}
	}

	payeeAddress, err := cmd.Flags().GetString("payee-address")
	if err != nil {
		return nil, fmt.Errorf("error reading --payee-address: %w", err)
	}
	if payeeAddress != "" {
		if _, err := config.ParsePayeeAddress(payeeAddress); err != nil {
			return nil, fmt.Errorf("invalid --payee-address: %w", err)
		}
	} else if baseValues.payeeAddress != "" {
		// The flag takes precedence over a payee from --base-config.
		payeeAddress = baseValues.payeeAddress
		if _, err := config.ParsePayeeAddress(payeeAddress); err != nil {
			return nil, fmt.Errorf("invalid pdp.payee_address in --base-config: %w", err)
		}
	}

	requireExistingProofSet, err := cmd.Flags().GetBool("require-existing-proof-set")
	if err != nil {
		return nil, fmt.Errorf("error reading --require-existing-proof-set: %w", err)
	}

	host, err := cmd.Flags().GetString("host")
	if err != nil {
		return nil, fmt.Errorf("error reading --host: %w", err)
	}
	port, err := cmd.Flags().GetUint("port")
	if err != nil {
		return nil, fmt.Errorf("error reading --port: %w", err)
	}

	// Parse storage configuration from flags
	var storage *storageConfig

	// S3 configuration - endpoint and one of bucket-prefix and path are required
	s3Endpoint, err := cmd.Flags().GetString("s3-endpoint")
	if err != nil {
		return nil, fmt.Errorf("error reading --s3-endpoint: %w", err)
	}
	s3BucketPrefix, err := cmd.Flags().GetString("s3-bucket-prefix")
	if err != nil {
		return nil, fmt.Errorf("error reading --s3-bucket-prefix: %w", err)
	}
	s3Path, err := cmd.Flags().GetString("s3-path")
	if err != nil {
		return nil, fmt.Errorf("error reading --s3-path: %w", err)
	}
	s3AccessKeyID, err := cmd.Flags().GetString("s3-access-key-id")
	if err != nil {
		return nil, fmt.Errorf("error reading --s3-access-key-id: %w", err)
	}
	s3SecretAccessKey, err := cmd.Flags().GetString("s3-secret-access-key")
	if err != nil {
		return nil, fmt.Errorf("error reading --s3-secret-access-key: %w", err)
	}
	s3Insecure, err := cmd.Flags().GetBool("s3-insecure")
	if err != nil {
		return nil, fmt.Errorf("error reading --s3-insecure: %w", err)
	}

	// Check if user explicitly provided any S3 flag
	s3FlagsChanged := cmd.Flags().Changed("s3-endpoint") ||
		cmd.Flags().Changed("s3-bucket-prefix") ||
		cmd.Flags().Changed("s3-path") ||
		cmd.Flags().Changed("s3-access-key-id") ||
		cmd.Flags().Changed("s3-secret-access-key") ||
		cmd.Flags().Changed("s3-insecure")
	if s3FlagsChanged {
		if s3Endpoint == "" {
			return nil, fmt.Errorf("--s3-endpoint is required when using S3 storage")
		}
		if s3BucketPrefix == "" && s3Path == "" {
			return nil, fmt.Errorf("--s3-bucket-prefix or --s3-path is required when using S3 storage")
		}

		storage = &storageConfig{
			s3: &config.S3Config{
				Endpoint:     s3Endpoint,
				BucketPrefix: s3BucketPrefix,
				Path:         s3Path,
				Credentials: config.Credentials{
					AccessKeyID:     s3AccessKeyID,
					SecretAccessKey: s3SecretAccessKey,
				},
				Insecure: s3Insecure,
			},
		}
		if err := storage.s3.Validate(); err != nil {
			return nil, fmt.Errorf("invalid S3 flags: %w", err)
		}
	}

	dbType, err := cmd.Flags().GetString("db-type")
	if err != nil {
		return nil, fmt.Errorf("error reading --db-type: %w", err)
	}
	if dbType != "postgres" {
		return nil, fmt.Errorf("--db-type %q is not supported: PostgreSQL is the only supported database", dbType)
	}

	// Database configuration starts from the base config, if any, and each
	// database flag the user set overrides its own field.
	database, err := databaseFromFlags(cmd, baseValues)
	if err != nil {
		return nil, err
	}

	if storage == nil {
		storage = &storageConfig{}
	}
	storage.database = database

	// Use base-config S3 if no S3 flags were explicitly provided
	if baseValues != nil && !s3FlagsChanged && baseValues.s3Config != nil {
		if err := baseValues.s3Config.Validate(); err != nil {
			return nil, fmt.Errorf("base-config s3: %w", err)
		}
		storage.s3 = baseValues.s3Config
	}

	return &initFlags{
		network:                 network,
		host:                    host,
		port:                    port,
		dataDir:                 dataDir,
		tempDir:                 tempDir,
		blobDir:                 blobDir,
		keyFile:                 keyFile,
		publicURL:               parsedURL,
		insecureDIDResolution:   insecureDIDResolution,
		walletPath:              walletPath,
		lotusEndpoint:           lotusEndpoint,
		lotusAuthToken:          lotusAuthToken,
		payeeAddress:            payeeAddress,
		operatorEmail:           operatorEmail,
		delegatorURL:            delegatorURL,
		plcDirectory:            plcDirectory,
		requireExistingProofSet: requireExistingProofSet,
		baseConfig:              baseValues,
		storage:                 storage,
	}, nil
}

// createNode creates and starts a new Piri node
func createNode(ctx context.Context, flags *initFlags) (*fx.App, *service.PDPService, *appcfg.AppConfig, common.Address, error) {
	walletKey, err := walletKeyFromWalletFile(flags.walletPath)
	if err != nil {
		return nil, nil, nil, common.Address{}, fmt.Errorf("parsing owner address: %w", err)
	}

	// Build repo config with storage backend settings
	repoConfig := config.RepoConfig{
		DataDir: flags.dataDir,
		TempDir: flags.tempDir,
		BlobDir: flags.blobDir,
	}
	if flags.storage != nil {
		repoConfig.Database = flags.storage.database
		repoConfig.S3 = flags.storage.s3
	}

	cfg := appcfg.AppConfig{
		Identity: lo.Must(config.IdentityConfig{KeyFile: flags.keyFile}.ToAppConfig(*flags.publicURL, flags.insecureDIDResolution)),
		Server: appcfg.ServerConfig{
			Host:      flags.host,
			Port:      flags.port,
			PublicURL: *flags.publicURL,
		},
		Storage:    lo.Must(repoConfig.ToAppConfig()),
		PDPService: lo.Must(initPDPServiceConfig(flags, walletKey.Address).ToAppConfig()),
		Replicator: appcfg.DefaultReplicatorConfig(),
	}

	// Install Curio's PDP contract addresses from config before building the fx app;
	// the pdpv0 task constructors resolve them eagerly during fx construction.
	curiopdp.SetContractAddresses(cfg.PDPService)

	var (
		pdpSvc *service.PDPService
		wlt    wallet.Wallet
	)
	fxApp := fx.New(
		fx.RecoverFromPanics(),
		fx.WithLogger(func() fxevent.Logger {
			el := &fxevent.ZapLogger{Logger: log.Desugar()}
			el.UseLogLevel(zapcore.DebugLevel)
			return el
		}),
		// the PDP half alone, as validated by TestInitModule_ValidateApp
		app.InitModule(cfg),
		fx.Populate(&pdpSvc, &wlt),
	)

	if err := fxApp.Err(); err != nil {
		return nil, nil, nil, common.Address{}, fmt.Errorf("initializing piri node: %w", err)
	}

	// before we start the service, which on start up checks for a configured wallet, we import the wallet here.
	if _, err := wlt.Import(ctx, &walletKey.KeyInfo); err != nil {
		return nil, nil, nil, common.Address{}, fmt.Errorf("importing wallet: %w", err)
	}

	if err := fxApp.Start(ctx); err != nil {
		return nil, nil, nil, common.Address{}, fmt.Errorf("starting piri node: %w", err)
	}

	return fxApp, pdpSvc, &cfg, walletKey.Address, nil
}

func walletKeyFromWalletFile(walletPath string) (*wallet.Key, error) {
	inpdata, err := os.ReadFile(walletPath)
	if err != nil {
		return nil, fmt.Errorf("reading wallet from file %s: %w", walletPath, err)
	}

	data, err := hex.DecodeString(strings.TrimSpace(string(inpdata)))
	if err != nil {
		return nil, fmt.Errorf("decoding wallet from file %s: %w", walletPath, err)
	}

	var ki struct {
		Type       string
		PrivateKey []byte
	}
	if err := json.Unmarshal(data, &ki); err != nil {
		return nil, err
	}

	return wallet.NewKey(keystore.KeyInfo{PrivateKey: ki.PrivateKey})
}

// payee is the explicitly configured payee (empty when none was given); it
// only reaches the chain when the node is not yet registered.
func registerWithContract(ctx context.Context, cmd *cobra.Command, id ucan.Issuer, pdpSvc *service.PDPService, payee string) (uint64, error) {
	// check if the provider is already registered with the contract
	status, err := pdpSvc.GetProviderStatus(ctx)
	if err != nil {
		return 0, fmt.Errorf("getting provider status: %w", err)
	}
	// already registered, return the provider id
	if status.IsRegistered {
		warnPayeeMismatch(cmd, payee, status.Payee)
		return status.ID, nil
	}
	// else we need to register
	if _, err := pdpSvc.RegisterProvider(ctx, types.RegisterProviderParams{
		Name:        id.DID().String(),
		Description: "Forge Service Operator",
	}); err != nil {
		return 0, fmt.Errorf("registering provider: %w", err)
	}

	cmd.PrintErrln("⏳ Waiting for registration to be confirmed on-chain...")
	// The registerProvider tx is not tracked locally, so we confirm by polling
	// on-chain status until the provider appears in the registry.
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		status, err = pdpSvc.GetProviderStatus(ctx)
		if err != nil {
			return 0, fmt.Errorf("getting provider status: %w", err)
		}
		if status.IsRegistered {
			cmd.PrintErrln("   Registration status: confirmed")
			return status.ID, nil
		}
		cmd.PrintErrln("   Registration status: pending")
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ticker.C:
		}
	}
}

// warnPayeeMismatch tells the operator when an already-registered node was
// given a payee the registry does not hold: registration is skipped, so the
// configured payee changes nothing on chain.
func warnPayeeMismatch(cmd *cobra.Command, configured string, registered common.Address) {
	if configured == "" || common.HexToAddress(configured) == registered {
		return
	}
	cmd.PrintErrf("⚠️  This node is already registered with payee %s. The configured payee %s applies only at first registration, so payments still go to %s.\n",
		registered, configured, registered)
}

// proofSetService is the part of the PDP service init uses to find, adopt or
// create the node's proof set.
type proofSetService interface {
	ListProofSets(ctx context.Context) ([]types.ProofSet, error)
	PendingProofSetCreates(ctx context.Context) ([]common.Hash, error)
	CreateProofSet(ctx context.Context) (common.Hash, error)
	GetProofSetStatus(ctx context.Context, txHash common.Hash) (*types.ProofSetStatus, error)
}

var _ proofSetService = (*service.PDPService)(nil)

// proofSetPollInterval is how often init checks on a proof set creation.
const proofSetPollInterval = 10 * time.Second

// postgresLocation names the database a Postgres URL points at by host and
// database name. It leaves out the user and password.
func postgresLocation(u url.URL) string {
	return fmt.Sprintf("Postgres database %q on host %s", strings.TrimPrefix(u.Path, "/"), u.Host)
}

// requireExistingProofSet returns nil when the database holds exactly one
// confirmed proof set. Otherwise it returns an error naming the database it
// read (db) and any unresolved creation. A pending creation does not count.
func requireExistingProofSet(ctx context.Context, svc proofSetService, db url.URL) error {
	where := postgresLocation(db)
	proofSets, err := svc.ListProofSets(ctx)
	if err != nil {
		return fmt.Errorf("listing proof sets in %s: %w", where, err)
	}
	switch {
	case len(proofSets) == 1:
		return nil
	case len(proofSets) > 1:
		ids := make([]string, len(proofSets))
		for i, ps := range proofSets {
			ids[i] = fmt.Sprint(ps.ID)
		}
		return fmt.Errorf("%s holds %d proof sets (IDs %s), and a node needs exactly one", where, len(proofSets), strings.Join(ids, ", "))
	}

	pending, err := svc.PendingProofSetCreates(ctx)
	if err != nil {
		return fmt.Errorf("listing unresolved proof set creations in %s: %w", where, err)
	}
	msg := fmt.Sprintf("no proof set found in %s, so this node was never initialised against this database.", where)
	if len(pending) > 0 {
		msg += fmt.Sprintf(" Unresolved proof set creation: transaction %s; running init without the flag waits for it instead of creating another.", joinHashes(pending))
	}
	msg += " Creating a proof set means running piri init without --require-existing-proof-set, which pays the proof set creation fee."
	return errors.New(msg)
}

// setupProofSet returns the node's proof set ID. It uses the one proof set
// the database holds, or waits for the one unresolved creation, or creates a
// proof set and waits for it. It refuses more than one proof set or more than
// one unresolved creation, since it cannot tell which belongs to this node.
func setupProofSet(ctx context.Context, cmd *cobra.Command, svc proofSetService, poll time.Duration) (uint64, error) {
	proofSets, err := svc.ListProofSets(ctx)
	if err != nil {
		return 0, fmt.Errorf("listing proof sets: %w", err)
	}

	if len(proofSets) > 1 {
		return 0, fmt.Errorf("multiple proof sets exist, cannot register: %+v", proofSets)
	}

	if len(proofSets) == 1 {
		cmd.PrintErrf("✅ Using existing proof set ID: %d\n", proofSets[0].ID)
		return proofSets[0].ID, nil
	}

	pending, err := svc.PendingProofSetCreates(ctx)
	if err != nil {
		return 0, fmt.Errorf("listing unresolved proof set creations: %w", err)
	}

	var tx common.Hash
	switch len(pending) {
	case 0:
		cmd.PrintErrln("📝 Creating new proof set...")
		tx, err = svc.CreateProofSet(ctx)
		if err != nil {
			return 0, fmt.Errorf("creating proof set: %w", err)
		}
	case 1:
		tx = pending[0]
		cmd.PrintErrf("🔁 Found an unresolved proof set creation (tx %s); waiting for it instead of creating another\n", tx.Hex())
	default:
		return 0, fmt.Errorf("%d unresolved proof set creations, cannot tell which belongs to this node: transactions %s", len(pending), joinHashes(pending))
	}

	return waitForProofSet(ctx, cmd, svc, tx, poll)
}

// waitForProofSet polls the creation in transaction tx every poll until it
// records a proof set, and returns the proof set's ID. It returns an error if
// the transaction failed.
func waitForProofSet(ctx context.Context, cmd *cobra.Command, svc proofSetService, tx common.Hash, poll time.Duration) (uint64, error) {
	cmd.PrintErrf("⏳ Waiting for proof set creation to be confirmed on-chain (tx %s)...\n", tx.Hex())
	start := time.Now()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ticker.C:
		}
		status, err := svc.GetProofSetStatus(ctx, tx)
		if err != nil {
			return 0, fmt.Errorf("getting proof set status: %w", err)
		}
		if status.Failed {
			return 0, fmt.Errorf("proof set creation transaction %s failed on chain (status %q), so no proof set was created; running init again creates a new one", tx.Hex(), status.TxStatus)
		}
		if status.ID > 0 {
			cmd.PrintErrf("✅ Proof set created with ID: %d\n", status.ID)
			return status.ID, nil
		}
		cmd.PrintErrf("   Transaction %s status: %s (waiting %s)\n", tx.Hex(), status.TxStatus, time.Since(start).Round(time.Second))
	}
}

func joinHashes(hashes []common.Hash) string {
	s := make([]string, len(hashes))
	for i, h := range hashes {
		s[i] = h.Hex()
	}
	return strings.Join(s, ", ")
}

// registerWithDelegator handles registration with the delegator service.
//
// UCAN 1.0: the new /registrar/register-node handler no longer accepts a
// delegation proof — the node just identifies itself with operator DID,
// owner address, proof set ID, email, and public URL. Indexer and
// egress-tracker proofs are minted by the delegator on demand via
// /registrar/request-proofs once the node is registered.
//
// The delegator returns those proofs as a gzipped ucantone container
// (`container.RawGzip`) per delegator/internal/handlers/handlers.go. We
// unwrap the container, pull out the single delegation, and re-encode
// to plain CBOR so the downstream config consumer (services.go's
// `delegation.Decode([]byte(s.Proof))`) can read it without changes.
func registerWithDelegator(ctx context.Context, cmd *cobra.Command, cfg *appcfg.AppConfig, flags *initFlags, ownerAddress common.Address, proofSetID uint64) (string, string, error) {
	c, err := delgclient.New(flags.delegatorURL)
	if err != nil {
		return "", "", fmt.Errorf("creating delegator client: %w", err)
	}

	operatorDID := cfg.Identity.Issuer.DID().String()

	registered, err := c.IsRegistered(ctx, &delgclient.IsRegisteredRequest{DID: operatorDID})
	if err != nil {
		return "", "", fmt.Errorf("checking registration status: %w", err)
	}

	if !registered {
		// The delegator's register-node handler requires a UCAN container of
		// proofs: self-delegations granting the upload service authority over
		// the blob/pdp capabilities on this provider. They never expire.
		uploadDID := flags.baseConfig.uploadServiceDID
		if uploadDID == did.Undef {
			return "", "", fmt.Errorf("upload service DID is not configured")
		}
		self := cfg.Identity.Issuer

		cmds := []ucan.Command{
			blob.Allocate.Command,
			blob.Accept.Command,
			blob.Release.Command,
			blob.Reject.Command,
			pdp.Info.Command,
			replicacmds.Allocate.Command,
		}
		dlgs := make([]ucan.Delegation, 0, len(cmds))
		for _, cmd := range cmds {
			dlg, err := delegation.Delegate(self, uploadDID, self.DID(), cmd, delegation.WithNoExpiration())
			if err != nil {
				return "", "", fmt.Errorf("creating %s delegation: %w", cmd, err)
			}
			dlgs = append(dlgs, dlg)
		}
		proofsBytes, err := container.Encode(container.Base64Gzip, container.New(container.WithDelegations(dlgs...)))
		if err != nil {
			return "", "", fmt.Errorf("encoding provider proofs: %w", err)
		}

		if err := c.Register(ctx, &delgclient.RegisterRequest{
			Operator:      operatorDID,
			OwnerAddress:  ownerAddress.String(),
			ProofSetID:    proofSetID,
			OperatorEmail: flags.operatorEmail,
			PublicURL:     flags.publicURL.String(),
			Proofs:        string(proofsBytes),
		}); err != nil {
			return "", "", fmt.Errorf("registering with delegator: %w", err)
		}
		cmd.PrintErrln("✅ Successfully registered with delegator service")
	} else {
		cmd.PrintErrln("✅ Node already registered with delegator service")
	}

	cmd.PrintErrln("📥 Requesting proofs from delegator service...")
	res, err := c.RequestProofs(ctx, operatorDID)
	if err != nil {
		return "", "", fmt.Errorf("requesting delegator proof: %w", err)
	}
	if res == nil || len(res.Proofs.Indexer) == 0 || len(res.Proofs.EgressTracker) == 0 {
		return "", "", fmt.Errorf("missing proofs from delegator")
	}

	indexerProof, err := encodeProofChain(res.Proofs.Indexer)
	if err != nil {
		return "", "", fmt.Errorf("encoding indexer proof chain: %w", err)
	}
	egressTrackerProof, err := encodeProofChain(res.Proofs.EgressTracker)
	if err != nil {
		return "", "", fmt.Errorf("encoding egress tracker proof chain: %w", err)
	}

	cmd.PrintErrln("✅ Received proofs from delegator")

	return indexerProof, egressTrackerProof, nil
}

// encodeProofChain takes the gzipped ucantone container returned by the
// delegator (which carries a chain: root proof e.g. indexing → delegator, then
// leaf delegator → storage node) and re-encodes the whole container as a
// base64 string suitable for TOML storage. Piri needs every link in the chain
// when invoking /claim/cache (or /space/egress/track) so that the indexing /
// egress-tracker service can validate the operator's authority back through
// the delegator. The consumer (pkg/config/services.go's decodeProofChain)
// base64-decodes and runs container.Decode to recover the chain.
//
// Raw CBOR bytes are not UTF-8 safe and break TOML round-trip with
// "invalid character U+..." — base64 keeps the payload TOML-safe.
func encodeProofChain(wire []byte) (string, error) {
	// Sanity check: ensure the wire bytes are decodable so we fail at init
	// time rather than at first invocation.
	ct, err := container.Decode(wire)
	if err != nil {
		return "", fmt.Errorf("decoding container: %w", err)
	}
	if len(ct.Delegations()) == 0 {
		return "", fmt.Errorf("no delegations in container")
	}
	return base64.StdEncoding.EncodeToString(wire), nil
}

// initPDPServiceConfig is the PDP section init both runs the node with
// (createNode) and writes to the config (generateConfig), so the payee
// registered on chain is the one the written config names.
func initPDPServiceConfig(flags *initFlags, owner common.Address) config.PDPServiceConfig {
	return config.PDPServiceConfig{
		OwnerAddress:   owner.String(),
		LotusEndpoint:  flags.lotusEndpoint,
		LotusAuthToken: flags.lotusAuthToken,
		SigningService: config.SigningServiceConfig{
			DID: flags.baseConfig.signingServiceDID,
			URL: flags.baseConfig.signingServiceURL,
		},
		Contracts: config.ContractAddresses{
			Verifier:         flags.baseConfig.verifierAddress,
			ProviderRegistry: flags.baseConfig.providerRegistryAddress,
			Service:          flags.baseConfig.serviceAddress,
			ServiceView:      flags.baseConfig.serviceViewAddress,
			Payments:         flags.baseConfig.paymentsAddress,
			PaymentToken:     flags.baseConfig.paymentTokenAddress,
		},
		ChainID:        flags.baseConfig.chainID,
		PayerAddress:   flags.baseConfig.payerAddress,
		PayeeAddress:   flags.payeeAddress,
		StorageTermsID: flags.baseConfig.storageTermsID,
		Aggregation:    config.DefaultAggregationConfig(),
	}
}

// generateConfig generates the final configuration for the user
func generateConfig(cfg *appcfg.AppConfig, flags *initFlags, ownerAddress common.Address, proofSetID uint64, indexerProof string, egressTrackerProof string) (config.FullServerConfig, error) {
	// Derive egress tracker receipts endpoint from URL if available
	egressTrackerReceiptsEndpoint := ""
	if flags.baseConfig.egressTrackerServiceURL != "" {
		parsed, err := url.Parse(flags.baseConfig.egressTrackerServiceURL)
		if err == nil {
			parsed.Path = "/receipts"
			egressTrackerReceiptsEndpoint = parsed.String()
		}
	}

	// Use network from preset if available, otherwise from base config
	network := string(flags.network)
	if network == "" && flags.baseConfig != nil {
		network = flags.baseConfig.network
	}

	// Build repo config with storage backend settings
	repoConfig := config.RepoConfig{
		DataDir: cfg.Storage.DataDir,
		TempDir: cfg.Storage.TempDir,
		BlobDir: flags.blobDir,
	}
	if flags.storage != nil {
		repoConfig.Database = flags.storage.database
		repoConfig.S3 = flags.storage.s3
	}

	return config.FullServerConfig{
		ConfigVersion: config.GeneratedConfigVersion,
		Network:       network,
		Identity:      config.IdentityConfig{KeyFile: flags.keyFile},
		Repo:          repoConfig,
		Server: config.ServerConfig{
			Port:      cfg.Server.Port,
			Host:      cfg.Server.Host,
			PublicURL: flags.publicURL.String(),
		},
		PDPService: initPDPServiceConfig(flags, ownerAddress),
		UCANService: config.UCANServiceConfig{
			InsecureDIDResolution: flags.insecureDIDResolution,
			Services: config.ServicesConfig{
				Indexer: config.IndexingServiceConfig{
					DID:   flags.baseConfig.indexingServiceDID,
					URL:   flags.baseConfig.indexingServiceURL,
					Proof: indexerProof,
				},
				EgressTracker: config.EgressTrackerServiceConfig{
					DID:               flags.baseConfig.egressTrackerServiceDID,
					URL:               flags.baseConfig.egressTrackerServiceURL,
					ReceiptsEndpoint:  egressTrackerReceiptsEndpoint,
					Proof:             egressTrackerProof,
					MaxBatchSizeBytes: config.DefaultMinimumEgressBatchSize,
				},
				Upload: config.UploadServiceConfig{
					DID: flags.baseConfig.uploadServiceDID.String(),
					URL: flags.baseConfig.uploadServiceURL,
				},
				Publisher: config.PublisherServiceConfig{
					AnnounceURLs: flags.baseConfig.ipniAnnounceURLs,
				},
			},
			ProofSetID:   proofSetID,
			PLCDirectory: flags.plcDirectory,
		},
		Telemetry: flags.baseConfig.telemetry,
	}, nil
}

func doInit(cmd *cobra.Command, _ []string) error {
	// Init normally runs near-silent so the [N/6] progress output stays readable.
	// Set PIRI_INIT_LOG_LEVEL (e.g. "info" or "debug") to surface the node's logs
	// — useful for debugging the PDP pipeline (chainsched/watchers) during init.
	initLevel := logging.LevelFatal
	if v := os.Getenv("PIRI_INIT_LOG_LEVEL"); v != "" {
		if lvl, err := logging.LevelFromString(v); err == nil {
			initLevel = lvl
		}
	}
	logging.SetAllLoggers(initLevel)
	ctx := context.Background()

	cmd.PrintErrln("🚀 Initializing your Piri node on the Forge Network...")
	cmd.PrintErrln()

	// Step 1: Parse and validate flags
	cmd.PrintErrln("[1/6] Validating configuration...")
	flags, err := parseAndValidateFlags(cmd)
	if err != nil {
		return err
	}
	cmd.PrintErrln("✅ Configuration validated")
	cmd.PrintErrln()

	// at this point printing the usage is not needed,
	//failures after here are unrelated to arguments and flags supplied.
	cmd.SilenceUsage = true
	// Step 2: Create and start node
	cmd.PrintErrln("[2/6] Creating Piri node...")
	fxApp, pdpSvc, cfg, ownerAddress, err := createNode(ctx, flags)
	if err != nil {
		return err
	}
	defer fxApp.Stop(ctx)
	cmd.PrintErrf("✅ Node created with DID: %s\n", cfg.Identity.Issuer.DID().String())
	cmd.PrintErrln()

	// Step 3: Register with the smart contract
	cmd.PrintErrln("[3/6] Registering provider with contract...")
	// A guarded run checks for the proof set before sending any transaction,
	// so one against the wrong database or wallet changes nothing on chain.
	if flags.requireExistingProofSet {
		if err := requireExistingProofSet(ctx, pdpSvc, cfg.Storage.Database.Postgres.URL); err != nil {
			return err
		}
		cmd.PrintErrln("✅ Found this node's proof set (--require-existing-proof-set)")
	}
	providerID, err := registerWithContract(ctx, cmd, cfg.Identity.Issuer, pdpSvc, flags.payeeAddress)
	if err != nil {
		return err
	}
	cmd.PrintErrf("✅ Node registered with contract ProviderID: %d\n", providerID)
	cmd.PrintErrln()

	// Step 4: Create or find proof set
	cmd.PrintErrln("[4/6] Setting up proof set...")
	proofSetID, err := setupProofSet(ctx, cmd, pdpSvc, proofSetPollInterval)
	if err != nil {
		return err
	}
	cmd.PrintErrln()

	// Step 5: Register with delegator service
	cmd.PrintErrln("[5/6] Registering with delegator service...")
	indexerProof, egressTrackerProof, err := registerWithDelegator(ctx, cmd, cfg, flags, ownerAddress, proofSetID)
	if err != nil {
		return err
	}
	cmd.PrintErrln()

	// Step 6: Generate configuration
	cmd.PrintErrln("[6/6] Generating configuration file...")
	userConfig, err := generateConfig(cfg, flags, ownerAddress, proofSetID, indexerProof, egressTrackerProof)
	if err != nil {
		return err
	}

	cfgData, err := toml.Marshal(userConfig)
	if err != nil {
		return fmt.Errorf("marshaling configuration: %w", err)
	}

	if err := writeFileAtomic(PiriConfigFileName, cfgData, 0o600); err != nil {
		return fmt.Errorf("writing configuration to %s: %w", PiriConfigFileName, err)
	}
	configPath := PiriConfigFileName
	if abs, err := filepath.Abs(PiriConfigFileName); err == nil {
		configPath = abs
	}
	cmd.PrintErrf("\n🎉 Initialization complete! Configuration saved to: %s\n", configPath)

	// The config holds secrets (the lotus auth token, database and S3
	// credentials), so it is not echoed to a terminal. Redirected or piped
	// stdout still gets it: `piri init ... > config.toml` is the documented way
	// to save it elsewhere.
	if out := cmd.OutOrStdout(); !isTerminal(out) {
		if _, err := out.Write(cfgData); err != nil {
			return fmt.Errorf("configuration saved to %s, but writing it to stdout failed: %w", configPath, err)
		}
	}
	return nil
}

// isTerminal reports whether w is a character device, such as a terminal.
// /dev/null counts too, which is harmless: nothing reads what goes there.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// writeFileAtomic writes data to path with mode perm by way of a temporary file
// in the same directory, so path holds either its old contents or all of data,
// never a partial write. If path is a symlink, the file it points to is
// replaced and the link kept.
func writeFileAtomic(path string, data []byte, perm os.FileMode) (err error) {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	// Persist the rename itself. Not every filesystem supports syncing a
	// directory, and the file is already complete, so a failure here is ignored.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
