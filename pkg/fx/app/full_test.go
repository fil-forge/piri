package app_test

import (
	"testing"

	"go.uber.org/fx"

	"github.com/fil-forge/piri/pkg/config/app"
	fxapp "github.com/fil-forge/piri/pkg/fx/app"
	"github.com/fil-forge/piri/pkg/internal/testutil"
	"github.com/stretchr/testify/require"
)

// storageVariants exercises each branch of store.StorageModule, which picks a
// different set of storage modules at wiring time based on the config. Missing
// a dependency in any branch is a developer error we want to catch here rather
// than at server startup.
var storageVariants = map[string]testutil.TestConfigOption{
	"in-memory stores": func(_ *testing.T, cfg *app.AppConfig) {
		cfg.Storage.DataDir = ""
		cfg.Storage.S3 = nil
	},
	"filesystem stores": func(t *testing.T, cfg *app.AppConfig) {
		cfg.Storage.DataDir = t.TempDir()
		cfg.Storage.S3 = nil
	},
	"s3 stores": func(t *testing.T, cfg *app.AppConfig) {
		cfg.Storage.DataDir = t.TempDir()
		cfg.Storage.S3 = &app.S3Config{
			Endpoint:     "localhost:9000",
			BucketPrefix: "piri-test-",
		}
	},
	"s3 stores in a folder of a bucket": func(t *testing.T, cfg *app.AppConfig) {
		cfg.Storage.DataDir = t.TempDir()
		cfg.Storage.S3 = &app.S3Config{
			Endpoint: "localhost:9000",
			Path:     "piri-test/piri-0/",
		}
	},
}

// TestFullServerModule_ValidateApp ensures the full piri server's dependency
// graph is complete and wireable. fx.ValidateApp validates the graph without
// running any constructors, so no network endpoints are dialed.
func TestFullServerModule_ValidateApp(t *testing.T) {
	for name, withStorage := range storageVariants {
		t.Run(name, func(t *testing.T) {
			cfg := testutil.NewTestConfig(t, withStorage)

			err := fx.ValidateApp(
				fx.NopLogger,
				fxapp.FullServerModule(cfg),
			)

			require.NoError(t, err)
		})
	}
}

// TestFullServerModule_ValidateAppWithPprof covers the graph with the pprof
// listener configured, which the storage variants above leave off.
func TestFullServerModule_ValidateAppWithPprof(t *testing.T) {
	cfg := testutil.NewTestConfig(t, func(_ *testing.T, cfg *app.AppConfig) {
		cfg.Server.PprofAddress = "127.0.0.1:6060"
	})

	err := fx.ValidateApp(
		fx.NopLogger,
		fxapp.FullServerModule(cfg),
	)

	require.NoError(t, err)
}

// TestInitModule_ValidateApp ensures the graph `piri register` runs with,
// the PDP half without the UCAN services, is complete on its own. A provider
// placed in the PDP module that depends on a UCAN-side type passes the full
// server's validation and still fails the node at registration.
func TestInitModule_ValidateApp(t *testing.T) {
	for name, withStorage := range storageVariants {
		t.Run(name, func(t *testing.T) {
			cfg := testutil.NewTestConfig(t, withStorage)

			err := fx.ValidateApp(
				fx.NopLogger,
				fxapp.InitModule(cfg),
			)

			require.NoError(t, err)
		})
	}
}
