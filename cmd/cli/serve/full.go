package serve

import (
	"context"
	"fmt"
	"strconv"

	"github.com/fil-forge/ucantone/did"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"
	"go.uber.org/zap/zapcore"

	"github.com/fil-forge/piri/cmd/cli/setup"
	"github.com/fil-forge/piri/cmd/cliutil"
	"github.com/fil-forge/piri/pkg/config"
	appconfig "github.com/fil-forge/piri/pkg/config/app"
	"github.com/fil-forge/piri/pkg/curiopdp"
	"github.com/fil-forge/piri/pkg/fx/app"
	"github.com/fil-forge/piri/pkg/presets"
	"github.com/fil-forge/piri/pkg/telemetry"
)

var (
	FullCmd = &cobra.Command{
		Use:   "full",
		Short: "Start the full piri server!",
		Args:  cobra.NoArgs,
		RunE:  fullServer,
	}
)

func init() {
	FullCmd.Flags().String(
		"pdp-server-url",
		"",
		"URL used to connect to pdp server",
	)
	cobra.CheckErr(viper.BindPFlag("pdp_server_url", FullCmd.Flags().Lookup("pdp-server-url")))

	FullCmd.Flags().Uint64(
		"proof-set",
		0,
		"Proofset to use with PDP",
	)
	cobra.CheckErr(viper.BindPFlag("ucan.proof_set", FullCmd.Flags().Lookup("proof-set")))
	// backwards compatibility
	cobra.CheckErr(viper.BindEnv("ucan.proof_set", "PIRI_PROOF_SET"))

	// Developer only: enable HTTP (instead of HTTPS) for did:web resolution
	cobra.CheckErr(viper.BindEnv("ucan.insecure_did_resolution", "PIRI_INSECURE_DID_RESOLUTION"))

	// The flag default is intentionally empty: an omitted or empty value falls
	// back to the default PLC directory (https://plc.directory), so did:plc
	// resolution is always available. Set a non-empty value to override it.
	FullCmd.Flags().String(
		"plc-directory",
		"",
		"did:plc directory URL used to resolve did:plc identities (defaults to https://plc.directory)",
	)
	cobra.CheckErr(viper.BindPFlag("ucan.plc_directory", FullCmd.Flags().Lookup("plc-directory")))
	cobra.CheckErr(viper.BindEnv("ucan.plc_directory", "PIRI_PLC_DIRECTORY"))

	// viper.AutomaticEnv does not make a key visible to Unmarshal unless the
	// key is otherwise registered, so a telemetry.environment set only in the
	// environment would be silently dropped. Bind it explicitly, as the keys
	// above are.
	cobra.CheckErr(viper.BindEnv("telemetry.environment", "PIRI_TELEMETRY_ENVIRONMENT"))
	cobra.CheckErr(viper.BindEnv("server.pprof_address", "PIRI_SERVER_PPROF_ADDRESS"))
	cobra.CheckErr(viper.BindEnv("repo.s3.upload_part_concurrency", "PIRI_REPO_S3_UPLOAD_PART_CONCURRENCY"))
	cobra.CheckErr(viper.BindEnv("repo.s3.upload_part_size", "PIRI_REPO_S3_UPLOAD_PART_SIZE"))
	cobra.CheckErr(viper.BindEnv("pdp.contracts.payment_token", "PIRI_PDP_CONTRACTS_PAYMENT_TOKEN"))
	// Deprecated alias of pdp.contracts.payment_token.
	cobra.CheckErr(viper.BindEnv("pdp.contracts.usdfc_token", "PIRI_PDP_CONTRACTS_USDFC_TOKEN"))

	FullCmd.Flags().String(
		"network",
		"",
		fmt.Sprintf("Network the node will operate on. This will set default values for service URLs and DIDs and contract addresses. Available values are: %q", presets.AvailableNetworks),
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("network"))
	cobra.CheckErr(viper.BindPFlag("network", FullCmd.Flags().Lookup("network")))

	FullCmd.Flags().String(
		"indexing-service-proof",
		"",
		"A delegation that allows the node to cache claims with the indexing service",
	)
	cobra.CheckErr(viper.BindPFlag("ucan.services.indexer.proof", FullCmd.Flags().Lookup("indexing-service-proof")))
	// backwards compatibility
	cobra.CheckErr(viper.BindEnv("ucan.services.indexer.proof", "PIRI_INDEXING_SERVICE_PROOF"))

	FullCmd.Flags().String(
		"indexing-service-did",
		"",
		"[Advanced] DID of the indexing service. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("indexing-service-did"))
	cobra.CheckErr(viper.BindPFlag("ucan.services.indexer.did", FullCmd.Flags().Lookup("indexing-service-did")))
	// backwards compatibility
	cobra.CheckErr(viper.BindEnv("ucan.services.indexer.did", "PIRI_INDEXING_SERVICE_DID"))

	FullCmd.Flags().String(
		"indexing-service-url",
		"",
		"[Advanced] URL of the indexing service. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("indexing-service-url"))
	cobra.CheckErr(viper.BindPFlag("ucan.services.indexer.url", FullCmd.Flags().Lookup("indexing-service-url")))
	// backwards compatibility
	cobra.CheckErr(viper.BindEnv("ucan.services.indexer.url", "PIRI_INDEXING_SERVICE_URL"))

	FullCmd.Flags().String(
		"egress-tracker-service-proof",
		"",
		"A delegation that allows the node to track egress with the egress tracker service",
	)
	cobra.CheckErr(viper.BindPFlag("ucan.services.etracker.proof", FullCmd.Flags().Lookup("egress-tracker-service-proof")))

	FullCmd.Flags().String(
		"egress-tracker-service-did",
		"",
		"[Advanced] DID of the egress tracker service. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("egress-tracker-service-did"))
	cobra.CheckErr(viper.BindPFlag("ucan.services.etracker.did", FullCmd.Flags().Lookup("egress-tracker-service-did")))

	FullCmd.Flags().String(
		"egress-tracker-service-url",
		"",
		"[Advanced] URL of the egress tracker service. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("egress-tracker-service-url"))
	cobra.CheckErr(viper.BindPFlag("ucan.services.etracker.url", FullCmd.Flags().Lookup("egress-tracker-service-url")))

	FullCmd.Flags().String(
		"egress-tracker-service-receipts-endpoint",
		"",
		"[Advanced] URL of the egress tracker service receipts endpoint. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("egress-tracker-service-receipts-endpoint"))
	cobra.CheckErr(viper.BindPFlag("ucan.services.etracker.receipts_endpoint", FullCmd.Flags().Lookup("egress-tracker-service-receipts-endpoint")))

	FullCmd.Flags().Int64(
		"egress-tracker-service-max-batch-size-bytes",
		config.DefaultMinimumEgressBatchSize,
		"Maximum batch size in bytes for egress tracker service, between 10MiB and 1GiB. An explicit 0 selects the retrieval journal's built-in default (100MiB) rather than this flag's default; it does not disable egress tracking (leave the egress tracker DID/URL empty to disable).",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("egress-tracker-service-max-batch-size-bytes"))
	cobra.CheckErr(viper.BindPFlag("ucan.services.etracker.max_batch_size_bytes", FullCmd.Flags().Lookup("egress-tracker-service-max-batch-size-bytes")))

	FullCmd.Flags().String(
		"upload-service-did",
		"",
		"[Advanced] DID of the upload service. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("upload-service-did"))
	cobra.CheckErr(viper.BindPFlag("ucan.services.upload.did", FullCmd.Flags().Lookup("upload-service-did")))
	// backwards compatibility
	cobra.CheckErr(viper.BindEnv("ucan.services.upload.did", "PIRI_UPLOAD_SERVICE_DID"))

	FullCmd.Flags().String(
		"upload-service-url",
		"",
		"[Advanced] URL of the upload service. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("upload-service-url"))
	cobra.CheckErr(viper.BindPFlag("ucan.services.upload.url", FullCmd.Flags().Lookup("upload-service-url")))
	// backwards compatibility
	cobra.CheckErr(viper.BindEnv("ucan.services.upload.url", "PIRI_UPLOAD_SERVICE_URL"))

	FullCmd.Flags().StringSlice(
		"ipni-announce-urls",
		[]string{},
		"[Advanced] A list of IPNI announce URLs. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("ipni-announce-urls"))
	cobra.CheckErr(viper.BindPFlag("ucan.services.publisher.ipni_announce_urls", FullCmd.Flags().Lookup("ipni-announce-urls")))
	// backwards compatibility
	cobra.CheckErr(viper.BindEnv("ucan.services.publisher.ipni_announce_urls", "PIRI_IPNI_ANNOUNCE_URLS"))

	FullCmd.Flags().StringToString(
		"service-principal-mapping",
		map[string]string{},
		"[Advanced] Mapping of service DIDs to principal DIDs. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("service-principal-mapping"))
	cobra.CheckErr(viper.BindPFlag("ucan.services.principal_mapping", FullCmd.Flags().Lookup("service-principal-mapping")))
	// backwards compatibility
	cobra.CheckErr(viper.BindEnv("ucan.services.principal_mapping", "PIRI_SERVICE_PRINCIPAL_MAPPING"))

	FullCmd.Flags().String(
		"lotus-url",
		"",
		"A websocket url for lotus node",
	)
	cobra.CheckErr(viper.BindPFlag("pdp.lotus_endpoint", FullCmd.Flags().Lookup("lotus-url")))

	// Auth token for the lotus endpoint. Config file or env var only: a token
	// on the command line would land in shell history and ps output.
	cobra.CheckErr(viper.BindEnv("pdp.lotus_auth_token", "PIRI_PDP_LOTUS_AUTH_TOKEN"))

	FullCmd.Flags().String(
		"owner-address",
		"",
		"The ethereum address to submit PDP Proofs with (must be in piri wallet - see `piri wallet` command for help)",
	)
	cobra.CheckErr(viper.BindPFlag("pdp.owner_address", FullCmd.Flags().Lookup("owner-address")))

	FullCmd.Flags().String(
		"payee-address",
		"",
		"The ethereum address that receives this node's storage payments (default: the owner address). Applies only when the node first registers",
	)
	cobra.CheckErr(viper.BindPFlag("pdp.payee_address", FullCmd.Flags().Lookup("payee-address")))

	FullCmd.Flags().String(
		"verifier-address",
		"",
		"[Advanced] PDP Verifier contract address. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("verifier-address"))
	cobra.CheckErr(viper.BindPFlag("pdp.contracts.verifier", FullCmd.Flags().Lookup("verifier-address")))

	FullCmd.Flags().String(
		"provider-registry-address",
		"",
		"[Advanced] Provider Registry contract address. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("provider-registry-address"))
	cobra.CheckErr(viper.BindPFlag("pdp.contracts.provider_registry", FullCmd.Flags().Lookup("provider-registry-address")))

	FullCmd.Flags().String(
		"service-address",
		"",
		"[Advanced] PDP Service contract address. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("service-address"))
	cobra.CheckErr(viper.BindPFlag("pdp.contracts.service", FullCmd.Flags().Lookup("service-address")))

	FullCmd.Flags().String(
		"service-view-address",
		"",
		"[Advanced] Service View contract address. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("service-view-address"))
	cobra.CheckErr(viper.BindPFlag("pdp.contracts.service_view", FullCmd.Flags().Lookup("service-view-address")))

	FullCmd.Flags().String(
		"chain-id",
		"",
		"[Advanced] Filecoin chain ID (314 for mainnet, 314159 for calibration). Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("chain-id"))
	cobra.CheckErr(viper.BindPFlag("pdp.chain_id", FullCmd.Flags().Lookup("chain-id")))

	FullCmd.Flags().String(
		"payer-address",
		"",
		"[Advanced] Address of the wallet that pays SPs. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("payer-address"))
	cobra.CheckErr(viper.BindPFlag("pdp.payer_address", FullCmd.Flags().Lookup("payer-address")))

	FullCmd.Flags().String(
		"storage-terms-id",
		"",
		"[Advanced] FWSS storage terms ID (0x and 64 hex digits) that new proof sets are created under. Unset creates them under the legacy USDFC terms",
	)
	cobra.CheckErr(FullCmd.Flags().MarkHidden("storage-terms-id"))
	cobra.CheckErr(viper.BindPFlag("pdp.storage_terms_id", FullCmd.Flags().Lookup("storage-terms-id")))

	FullCmd.Flags().String(
		"contract-address",
		"",
		"The ethereum address of the PDP Contract",
	)
	cobra.CheckErr(FullCmd.Flags().MarkDeprecated("contract-address", "The contract-address flag is deprecated. Use --verifier-address instead."))

	FullCmd.Flags().String(
		"contract-signing-service-did",
		"",
		"[Advanced] DID of the contract signing service. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(viper.BindPFlag("pdp.signing_service.did", FullCmd.Flags().Lookup("contract-signing-service-did")))
	cobra.CheckErr(FullCmd.Flags().MarkHidden("contract-signing-service-did"))

	FullCmd.Flags().String(
		"contract-signing-service-url",
		"",
		"[Advanced] URL of the contract signing service. Only change if you know what you're doing. Use --network flag to set proper defaults.",
	)
	cobra.CheckErr(viper.BindPFlag("pdp.signing_service.url", FullCmd.Flags().Lookup("contract-signing-service-url")))
	cobra.CheckErr(FullCmd.Flags().MarkHidden("contract-signing-service-url"))
}

func loadPresets() error {
	networkStr := viper.GetString("network")
	if networkStr == "" {
		// No network specified - all values must come from config/env/flags
		return nil
	}

	network, err := presets.ParseNetwork(networkStr)
	if err != nil {
		return err
	}

	preset, err := presets.GetPreset(network)
	if err != nil {
		return err
	}

	// given the network, set the _default_ configuration values. These values will apply iff other config: flag, envvar,
	// file are not provided. This allows users to selectively apply the changes they want via config sources, while
	// using the remaining defaults for the provided network
	urls := make([]string, len(preset.Services.IPNIAnnounceURLs))
	for i, u := range preset.Services.IPNIAnnounceURLs {
		urls[i] = u.String()
	}
	viper.SetDefault("ucan.services.publisher.ipni_announce_urls", urls)
	viper.SetDefault("ucan.services.principal_mapping", preset.Services.PrincipalMapping)

	viper.SetDefault("ucan.services.indexer.url", preset.Services.IndexingServiceURL.String())
	viper.SetDefault("ucan.services.indexer.did", preset.Services.IndexingServiceDID.String())
	viper.SetDefault("ucan.services.etracker.url", preset.Services.EgressTrackerServiceURL.String())
	viper.SetDefault("ucan.services.etracker.did", preset.Services.EgressTrackerServiceDID.String())
	viper.SetDefault("ucan.services.etracker.receipts_endpoint", preset.Services.EgressTrackerServiceURL.JoinPath("/receipts").String())
	viper.SetDefault("ucan.services.upload.url", preset.Services.UploadServiceURL.String())
	viper.SetDefault("ucan.services.upload.did", preset.Services.UploadServiceDID.String())

	// the registrar and the signing service are not present in all environments
	if preset.Services.SigningServiceURL != nil {
		viper.SetDefault("pdp.signing_service.url", preset.Services.SigningServiceURL.String())
	}
	if preset.Services.SigningServiceDID != did.Undef {
		viper.SetDefault("pdp.signing_service.did", preset.Services.SigningServiceDID.String())
	}
	if preset.Services.RegistrarServiceURL != nil {
		viper.SetDefault("pdp.registrar_service.url", preset.Services.RegistrarServiceURL.String())
	}

	// smart contract defaults
	viper.SetDefault("pdp.contracts.verifier", preset.SmartContracts.Verifier.String())
	viper.SetDefault("pdp.contracts.provider_registry", preset.SmartContracts.ProviderRegistry.String())
	viper.SetDefault("pdp.contracts.service", preset.SmartContracts.Service.String())
	viper.SetDefault("pdp.contracts.service_view", preset.SmartContracts.ServiceView.String())
	viper.SetDefault("pdp.contracts.payments", preset.SmartContracts.Payments.String())
	// A node that still sets the deprecated usdfc_token gets no preset
	// payment_token, so the two keys cannot disagree only because one of them
	// holds the preset. usdfc_token has no default, so IsSet means the
	// operator set it.
	if !viper.IsSet("pdp.contracts.usdfc_token") {
		viper.SetDefault("pdp.contracts.payment_token", preset.SmartContracts.PaymentToken.String())
	}
	viper.SetDefault("pdp.chain_id", preset.SmartContracts.ChainID.String())
	viper.SetDefault("pdp.payer_address", preset.SmartContracts.PayerAddress.String())

	return nil
}

func fullServer(cmd *cobra.Command, _ []string) error {
	// Apply network presets before loading config, but only for flags that weren't explicitly set
	if err := loadPresets(); err != nil {
		return fmt.Errorf("loading presets: %w", err)
	}

	userCfg, err := config.Load[config.FullServerConfig]()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	// Zero means the config was not written by an init that records a version.
	if v := userCfg.ConfigVersion; v > 0 && v != config.GeneratedConfigVersion {
		log.Warnw("config was generated by a piri init that writes a different config; re-run piri init to regenerate it",
			"config_version", v, "generated_config_version", config.GeneratedConfigVersion)
	}

	appCfg, err := userCfg.ToAppConfig()
	if err != nil {
		return fmt.Errorf("parsing config: %w", err)
	}

	// Install Curio's PDP contract addresses from config before building the fx app;
	// the pdpv0 task constructors resolve them eagerly during fx construction.
	curiopdp.SetContractAddresses(appCfg.PDPService)

	if err := initTelemetry(
		cmd.Context(),
		appCfg.Identity.Issuer.DID().String(),
		userCfg.Network,
		appCfg.Storage.DataDir,
		appCfg.Telemetry,
	); err != nil {
		return fmt.Errorf("initializing telemetry: %w", err)
	}
	// build our beloved Piri node
	piri := fx.New(
		// if a panic occurs during operation, recover from it and exit (somewhat) gracefully.
		fx.RecoverFromPanics(),

		// provide fx with our logger for its events logged at debug level.
		// any fx errors will still be logged at the error level.
		fx.WithLogger(func() fxevent.Logger {
			el := &fxevent.ZapLogger{Logger: log.Desugar()}
			el.UseLogLevel(zapcore.DebugLevel)
			return el
		}),

		fx.StopTimeout(setup.PiriServerShutdownTimeout),

		// the complete full-server dependency graph:
		//   - server mode for health checks
		//   - common dependencies (identity, http server, databases & datastores)
		//   - ucan service dependencies (http handlers, blob/claim/publisher/etc. services)
		//   - pdp service dependencies (lotus/eth/contract clients, aggregator,
		//     schedulers, http handlers, address wallet)
		app.FullServerModule(appCfg),

		// Post-startup operations: print server info and record telemetry
		fx.Invoke(func(lc fx.Lifecycle) {
			lc.Append(fx.Hook{
				OnStart: func(ctx context.Context) error {
					// Print server startup information
					cliutil.PrintHero(cmd.OutOrStdout(), appCfg.Identity.Issuer.DID())
					cmd.Println("Piri Running on: " + appCfg.Server.Host + ":" + strconv.Itoa(int(appCfg.Server.Port)))
					cmd.Println("Piri Public Endpoint: " + appCfg.Server.PublicURL.String())

					// Record server metadata
					if err := telemetry.RecordServerInfo(otel.GetMeterProvider().Meter("github."+
						"com/fil-forge/piri/cli/serve"),
						ctx,
						"full",
						attribute.String("did", appCfg.Identity.Issuer.DID().String()),
						attribute.String("owner_address", appCfg.PDPService.OwnerAddress.String()),
						attribute.String("public_url", appCfg.Server.PublicURL.String()),
						attribute.Int64("proof_set", int64(appCfg.UCANService.ProofSetID)),
					); err != nil {
						log.Warnw("Failed to record server info", "error", err)
					}
					return nil
				},
				OnStop: func(ctx context.Context) error {
					log.Infof("Shutting down piri...this may take up to %s", setup.PiriServerShutdownTimeout)
					return nil
				},
			})
		}),
	)

	// valid the app was built successfully, an error here means a missing dep, i.e. a developer error (we never write errors...)
	if err := piri.Err(); err != nil {
		return fmt.Errorf("building piri: %w", err)
	}

	// run the app, when an interrupt signal is sent to the process, this method ends.
	// any errors encountered during shutdown will be exposed via logs
	piri.Run()

	return nil
}

func initTelemetry(ctx context.Context, instanceID, network string, dataDir string, cfg appconfig.TelemetryConfig) error {
	// No collectors configured, so nothing to export to
	if len(cfg.Metrics) == 0 && len(cfg.Traces) == 0 {
		return nil
	}

	t, err := telemetry.Setup(ctx, network, instanceID, cfg)
	if err != nil {
		return fmt.Errorf("setting up telemetry: %w", err)
	}

	if err := telemetry.StartHostMetrics(
		ctx,
		t.Metrics.Meter("github.com/fil-forge/piri/cli/serve"),
		dataDir,
	); err != nil {
		return fmt.Errorf("setting up telemetry host metrics: %w", err)
	}
	return nil
}
