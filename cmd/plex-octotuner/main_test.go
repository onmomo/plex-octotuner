package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"plex-octotuner/internal/channels"
	"plex-octotuner/internal/config"
	"plex-octotuner/internal/discovery"
	"plex-octotuner/internal/logging"
)

type discoveryStartCall struct {
	runtime discovery.Runtime
	options discovery.DiscoveryServerOptions
}

func TestStartDiscoveryUsesBridgeRuntime(t *testing.T) {
	cfg, err := config.Load(map[string]string{
		"M3U_URL":             "http://octopus.local/playlist.m3u",
		"ADVERTISED_BASE_URL": "http://192.168.1.50:34400",
	})
	if err != nil {
		t.Fatalf("config load: %v", err)
	}

	logger := logging.New()
	store := channels.NewStore(logger)
	store.ReplaceFromRaw("#EXTM3U\n#EXTINF:-1,Channel One\nhttp://example.com/stream/1\n")

	var captured discoveryStartCall
	handle, err := startDiscovery(cfg, logger, store, func(runtime discovery.Runtime, options discovery.DiscoveryServerOptions) (discovery.Handle, error) {
		captured = discoveryStartCall{runtime: runtime, options: options}
		return discoveryHandleStub{}, nil
	})
	if err != nil {
		t.Fatalf("startDiscovery() error = %v", err)
	}
	if handle == nil {
		t.Fatal("expected a discovery handle")
	}
	if captured.runtime.Config.DeviceID != cfg.DeviceID {
		t.Fatalf("device id = %q, want %q", captured.runtime.Config.DeviceID, cfg.DeviceID)
	}
	if captured.runtime.Logger != logger {
		t.Fatal("expected discovery runtime to reuse the startup logger")
	}
	if captured.options.BindAddress != "" {
		t.Fatalf("bind address = %q, want empty default", captured.options.BindAddress)
	}
}

func TestStartDiscoveryReturnsStartupError(t *testing.T) {
	cfg, err := config.Load(map[string]string{
		"M3U_URL":             "http://octopus.local/playlist.m3u",
		"ADVERTISED_BASE_URL": "http://192.168.1.50:34400",
	})
	if err != nil {
		t.Fatalf("config load: %v", err)
	}

	logger := logging.New()
	store := channels.NewStore(logger)
	expectedErr := errors.New("boom")

	_, err = startDiscovery(cfg, logger, store, func(runtime discovery.Runtime, options discovery.DiscoveryServerOptions) (discovery.Handle, error) {
		return nil, expectedErr
	})
	if !errors.Is(err, expectedErr) {
		t.Fatalf("error = %v, want %v", err, expectedErr)
	}
}

func TestStartBridgeServicesBindsHTTPBeforeDiscovery(t *testing.T) {
	cfg, err := config.Load(map[string]string{
		"M3U_URL":             "http://octopus.local/playlist.m3u",
		"ADVERTISED_BASE_URL": "http://192.168.1.50:34400",
	})
	if err != nil {
		t.Fatalf("config load: %v", err)
	}

	logger := logging.New()
	store := channels.NewStore(logger)
	store.ReplaceFromRaw("#EXTM3U\n#EXTINF:-1,Channel One\nhttp://example.com/stream/1\n")

	listener := newStubListener()
	httpBound := false
	httpServeStarted := false
	discoverySawReadyHTTP := false

	handle, server, boundListener, err := startBridgeServices(
		context.Background(),
		cfg,
		logger,
		store,
		func(network, address string) (net.Listener, error) {
			httpBound = true
			return listener, nil
		},
		func(server *http.Server, listener net.Listener) {
			if !httpBound {
				t.Fatal("serve started before HTTP bind")
			}
			httpServeStarted = true
		},
		func(runtime discovery.Runtime, options discovery.DiscoveryServerOptions) (discovery.Handle, error) {
			discoverySawReadyHTTP = httpBound && httpServeStarted
			return discoveryHandleStub{}, nil
		},
	)
	if err != nil {
		t.Fatalf("startBridgeServices() error = %v", err)
	}
	if !discoverySawReadyHTTP {
		t.Fatal("expected discovery startup to happen after HTTP bind and serve start")
	}
	if handle == nil {
		t.Fatal("expected discovery handle")
	}
	if server == nil {
		t.Fatal("expected http server")
	}
	if boundListener != listener {
		t.Fatal("expected returned listener to match the bound listener")
	}

	_ = handle.Stop()
	_ = boundListener.Close()
}

func TestStartBridgeServicesClosesBoundListenerWhenDiscoveryStartupFails(t *testing.T) {
	cfg, err := config.Load(map[string]string{
		"M3U_URL":             "http://octopus.local/playlist.m3u",
		"ADVERTISED_BASE_URL": "http://192.168.1.50:34400",
	})
	if err != nil {
		t.Fatalf("config load: %v", err)
	}

	logger := logging.New()
	store := channels.NewStore(logger)
	listener := newStubListener()
	expectedErr := errors.New("discovery failed")

	_, _, _, err = startBridgeServices(
		context.Background(),
		cfg,
		logger,
		store,
		func(network, address string) (net.Listener, error) {
			return listener, nil
		},
		func(server *http.Server, listener net.Listener) {},
		func(runtime discovery.Runtime, options discovery.DiscoveryServerOptions) (discovery.Handle, error) {
			return nil, expectedErr
		},
	)
	if !errors.Is(err, expectedErr) {
		t.Fatalf("error = %v, want %v", err, expectedErr)
	}
	if !listener.isClosed() {
		t.Fatal("expected listener to be closed on discovery startup failure")
	}
}

func TestStartBridgeServicesUsesCancellableBaseContext(t *testing.T) {
	cfg, err := config.Load(map[string]string{
		"M3U_URL":             "http://octopus.local/playlist.m3u",
		"ADVERTISED_BASE_URL": "http://192.168.1.50:34400",
	})
	if err != nil {
		t.Fatalf("config load: %v", err)
	}

	logger := logging.New()
	store := channels.NewStore(logger)
	store.ReplaceFromRaw("#EXTM3U\n#EXTINF:-1,Channel One\nhttp://example.com/stream/1\n")

	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	listener := newStubListener()

	_, server, _, err := startBridgeServices(
		baseCtx,
		cfg,
		logger,
		store,
		func(network, address string) (net.Listener, error) {
			return listener, nil
		},
		func(server *http.Server, listener net.Listener) {},
		func(runtime discovery.Runtime, options discovery.DiscoveryServerOptions) (discovery.Handle, error) {
			return discoveryHandleStub{}, nil
		},
	)
	if err != nil {
		t.Fatalf("startBridgeServices() error = %v", err)
	}
	if server.BaseContext == nil {
		t.Fatal("expected http server to use a base context so running requests can be cancelled")
	}
	requestCtx := server.BaseContext(listener)
	cancel()
	if requestCtx.Err() == nil {
		t.Fatal("expected request contexts to be cancelled with the base context")
	}
}

func TestStopHTTPServerWaitsForRunningRequests(t *testing.T) {
	originalTimeout := shutdownTimeout
	shutdownTimeout = 200 * time.Millisecond
	defer func() { shutdownTimeout = originalTimeout }()

	baseCtx, cancelBaseContext := context.WithCancel(context.Background())
	defer cancelBaseContext()

	handlerStarted := make(chan struct{})
	handlerFinished := make(chan struct{})
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(handlerStarted)
			<-r.Context().Done()
			close(handlerFinished)
		}),
		BaseContext: func(net.Listener) context.Context { return baseCtx },
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	go func() { _ = server.Serve(listener) }()

	go func() {
		response, err := http.Get("http://" + listener.Addr().String() + "/")
		if err == nil {
			response.Body.Close()
		}
	}()

	<-handlerStarted
	cancelBaseContext()

	done := make(chan error, 1)
	go func() { done <- stopHTTPServer(server) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stopHTTPServer() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stopHTTPServer did not return within 2s")
	}

	select {
	case <-handlerFinished:
	default:
		t.Fatal("expected the running request to finish after shutdown")
	}
}

func TestStartRefreshLoopRefreshesStoreAndKeepsLastGoodLineupOnFailure(t *testing.T) {
	cfg, err := config.Load(map[string]string{
		"M3U_URL":                  "http://octopus.local/playlist.m3u",
		"ADVERTISED_BASE_URL":      "http://192.168.1.50:34400",
		"PLAYLIST_REFRESH_SECONDS": "1",
	})
	if err != nil {
		t.Fatalf("config load: %v", err)
	}

	logger := logging.New()
	store := channels.NewStore(logger)
	store.ReplaceFromRaw("#EXTM3U\n#EXTINF:-1,Initial\nhttp://example.com/initial\n")

	refreshCalls := 0
	ticks := make(chan time.Time, 2)
	stop := startRefreshLoop(
		cfg,
		logger,
		store,
		func(rawURL string) (string, error) {
			refreshCalls++
			switch refreshCalls {
			case 1:
				return "#EXTM3U\n#EXTINF:-1,Updated\nhttp://example.com/updated\n", nil
			default:
				return "#EXTM3U\n#EXTINF:-1,Broken\n", nil
			}
		},
		ticks,
	)
	defer stop()

	ticks <- time.Now()
	waitForCondition(t, func() bool {
		return len(store.GetChannels()) == 1 && store.GetChannels()[0].Name == "Updated"
	})

	ticks <- time.Now()
	waitForCondition(t, func() bool {
		return strings.Contains(strings.Join(logger.Sink, "\n"), "playlist refresh failed")
	})

	channels := store.GetChannels()
	if len(channels) != 1 || channels[0].Name != "Updated" {
		t.Fatalf("expected last good lineup to be retained, got %#v", channels)
	}
}

func TestFetchM3URejectsNonSuccessStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no playlist here", http.StatusNotFound)
	}))
	defer server.Close()

	body, err := fetchM3U(server.URL)
	if err == nil {
		t.Fatalf("expected error for non-2xx status, got body %q", body)
	}
}

func TestFetchM3UHonorsClientTimeout(t *testing.T) {
	originalTimeout := playlistHTTPClient.Timeout
	playlistHTTPClient.Timeout = 100 * time.Millisecond
	defer func() { playlistHTTPClient.Timeout = originalTimeout }()

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.Write([]byte("#EXTM3U\n"))
	}))
	defer server.Close()
	defer close(release)

	resultCh := make(chan error, 1)
	go func() {
		_, err := fetchM3U(server.URL)
		resultCh <- err
	}()

	select {
	case err := <-resultCh:
		if err == nil {
			t.Fatal("expected timeout error for hanging playlist server")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fetchM3U did not return within 2s")
	}
}

func TestFetchM3URejectsOversizedBody(t *testing.T) {
	originalLimit := maxPlaylistBodyBytes
	maxPlaylistBodyBytes = 64
	defer func() { maxPlaylistBodyBytes = originalLimit }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("#EXTM3U\n" + strings.Repeat("x", 200)))
	}))
	defer server.Close()

	body, err := fetchM3U(server.URL)
	if err == nil {
		t.Fatalf("expected error for oversized body, got %d bytes", len(body))
	}
}

func TestStartRefreshLoopStopDoesNotWaitForInFlightFetch(t *testing.T) {
	cfg, err := config.Load(map[string]string{
		"M3U_URL":                  "http://octopus.local/playlist.m3u",
		"ADVERTISED_BASE_URL":      "http://192.168.1.50:34400",
		"PLAYLIST_REFRESH_SECONDS": "1",
	})
	if err != nil {
		t.Fatalf("config load: %v", err)
	}

	logger := logging.New()
	store := channels.NewStore(logger)
	store.ReplaceFromRaw("#EXTM3U\n#EXTINF:-1,Initial\nhttp://example.com/initial\n")

	fetchStarted := make(chan struct{})
	release := make(chan struct{})
	ticks := make(chan time.Time, 2)
	stop := startRefreshLoop(
		cfg,
		logger,
		store,
		func(rawURL string) (string, error) {
			close(fetchStarted)
			<-release
			return "#EXTM3U\n#EXTINF:-1,Updated\nhttp://example.com/updated\n", nil
		},
		ticks,
	)

	ticks <- time.Now()
	<-fetchStarted

	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("stop() waited for the in-flight fetch")
	}

	close(release)
}

type discoveryHandleStub struct{}

func (discoveryHandleStub) Stop() error { return nil }

type stubListener struct {
	closed chan struct{}
}

func newStubListener() *stubListener {
	return &stubListener{closed: make(chan struct{})}
}

func (l *stubListener) Accept() (net.Conn, error) {
	<-l.closed
	return nil, net.ErrClosed
}

func (l *stubListener) Close() error {
	select {
	case <-l.closed:
	default:
		close(l.closed)
	}
	return nil
}

func (l *stubListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4zero, Port: 34400}
}

func (l *stubListener) isClosed() bool {
	select {
	case <-l.closed:
		return true
	default:
		return false
	}
}

var _ net.Listener = (*stubListener)(nil)
var _ http.Handler = http.NewServeMux()

func waitForCondition(t *testing.T, condition func() bool) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatal("condition was not met before timeout")
}
