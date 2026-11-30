// Package pprof serves Go's runtime profiles on a listener of their own, apart
// from the node's public HTTP server. Profiles expose stack traces and the
// contents of memory, so the listener is off unless server.pprof_address is
// set, and config parsing refuses an address other than a loopback one.
package pprof

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	httppprof "net/http/pprof"
	"time"

	logging "github.com/ipfs/go-log/v2"
	"go.uber.org/fx"

	"github.com/fil-forge/piri/pkg/config/app"
)

var log = logging.Logger("pprof")

// Module starts the pprof listener when server.pprof_address is set.
var Module = fx.Module("pprof",
	fx.Invoke(registerListener),
)

func registerListener(cfg app.ServerConfig, lc fx.Lifecycle) {
	if cfg.PprofAddress == "" {
		return
	}

	server := &http.Server{
		Handler:           NewHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			// Listen here rather than in the goroutine, so a malformed or busy
			// address stops the node from starting instead of being logged
			// and forgotten.
			listener, err := net.Listen("tcp", cfg.PprofAddress)
			if err != nil {
				return fmt.Errorf("starting pprof listener on %s: %w", cfg.PprofAddress, err)
			}
			log.Infow("serving pprof", "address", listener.Addr().String())

			go func() {
				if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
					log.Errorw("pprof listener failed", "error", err)
				}
			}()
			return nil
		},
		OnStop: func(ctx context.Context) error {
			return server.Shutdown(ctx)
		},
	})
}

// NewHandler routes /debug/pprof/ to the net/http/pprof handlers on a mux of
// its own. Importing net/http/pprof also registers them on
// http.DefaultServeMux, which nothing in piri serves.
func NewHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", httppprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", httppprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", httppprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", httppprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", httppprof.Trace)
	return mux
}
