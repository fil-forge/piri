package pprof

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"

	"github.com/fil-forge/piri/pkg/config/app"
)

func TestHandlerServesProfiles(t *testing.T) {
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/heap", "/debug/pprof/allocs", "/debug/pprof/goroutine"} {
		t.Run(path, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			NewHandler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
			require.Equal(t, http.StatusOK, recorder.Code)
		})
	}
}

func TestModuleServesHeapProfileOnConfiguredAddress(t *testing.T) {
	address := freeLoopbackAddress(t)
	startApp(t, app.ServerConfig{PprofAddress: address})

	response, err := http.Get("http://" + address + "/debug/pprof/heap")
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
}

func TestModuleFailsStartWhenAddressIsTaken(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { busy.Close() })

	fxApp := fxtest.New(t,
		fx.Supply(app.ServerConfig{PprofAddress: busy.Addr().String()}),
		Module,
	)
	require.ErrorContains(t, fxApp.Start(context.Background()), "starting pprof listener")
}

func TestModuleStartsNoListenerWhenAddressIsEmpty(t *testing.T) {
	fxApp := fxtest.New(t,
		fx.Supply(app.ServerConfig{}),
		Module,
	)
	require.NoError(t, fxApp.Start(context.Background()))
	t.Cleanup(func() { fxApp.RequireStop() })
}

func startApp(t *testing.T, cfg app.ServerConfig) {
	t.Helper()
	fxApp := fxtest.New(t, fx.Supply(cfg), Module)
	fxApp.RequireStart()
	t.Cleanup(func() { fxApp.RequireStop() })
}

func freeLoopbackAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return address
}
