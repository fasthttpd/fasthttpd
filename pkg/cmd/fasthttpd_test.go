package cmd

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/fasthttpd/fasthttpd/pkg/config"
	"github.com/fasthttpd/fasthttpd/pkg/logger"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

func TestFastHttpd_ValidateFullYAML(t *testing.T) {
	// Loads the reference config that exercises every built-in
	// handler/filter type and ensures the registered schemas accept it.
	ms, err := config.LoadTreeMaps("../config/testdata/full.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := config.ValidateTreeMaps(ms); err != nil {
		t.Fatalf("ValidateTreeMaps(full.yaml) returned %v, want nil", err)
	}
}

func TestFastHttpd(t *testing.T) {
	t.Parallel()

	ln := fasthttputil.NewInmemoryListener()
	defer ln.Close()

	netListenOrg := netListen
	defer func() { netListen = netListenOrg }()

	netListen = func(listen string) (net.Listener, error) {
		return ln, nil
	}

	d := NewFastHttpd()
	defer d.Shutdown() //nolint:errcheck
	args := []string{"fasthttpd", "-e", "root=."}

	go func() {
		if err := d.Main(args); err != nil {
			t.Error(err)
		}
	}()

	c, err := ln.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err = c.Write([]byte("GET /fasthttpd.go HTTP/1.1\r\nHost: localhost\r\n\r\n")); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(c)
	var resp fasthttp.Response
	if err := resp.Read(br); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode() != http.StatusOK {
		t.Fatalf("unexpected status code %d; want %d", resp.StatusCode(), http.StatusOK)
	}

	info, err := os.Stat("fasthttpd.go")
	if err != nil {
		t.Fatal(err)
	}
	if resp.Header.ContentLength() != int(info.Size()) {
		t.Errorf("unexpected content length %d; want %d", resp.Header.ContentLength(), info.Size())
	}
}

func TestFastHttpd_HandleHUP(t *testing.T) {
	// Note: no t.Parallel — this test sends SIGHUP to the whole test process.

	// Keep an unhandled SIGHUP from killing the test process.
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGHUP)
	defer signal.Stop(guard)

	testCases := []struct {
		caseName string
		draining bool
	}{
		{caseName: "running", draining: false},
		{caseName: "draining", draining: true},
	}

	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			tmpDir := t.TempDir()
			rotator, err := logger.SharedRotator(filepath.Join(tmpDir, "hup.log"), config.Rotation{
				MaxSize:    1,
				MaxBackups: 2,
				MaxAge:     3,
				LocalTime:  true,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer rotator.Close()

			if _, err := rotator.Write([]byte("before rotate\n")); err != nil {
				t.Fatal(err)
			}

			ln := fasthttputil.NewInmemoryListener()
			defer ln.Close()

			entered := make(chan struct{})
			release := make(chan struct{})
			server := &fasthttp.Server{
				Handler: func(ctx *fasthttp.RequestCtx) {
					close(entered)
					<-release
				},
			}
			d := &FastHttpd{servers: []listeningServer{{server: server, ln: ln}}}
			d.handleHUP()

			serveDone := make(chan error, 1)
			go func() { serveDone <- server.Serve(ln) }()

			shutdownDone := make(chan error, 1)
			shutdown := func() { shutdownDone <- d.Shutdown() }
			defer func() {
				close(release)
				if !tc.draining {
					go shutdown()
				}
				if err := <-shutdownDone; err != nil {
					t.Errorf("Shutdown() returned %v; want nil", err)
				}
			}()

			if tc.draining {
				c, err := ln.Dial()
				if err != nil {
					go shutdown()
					t.Fatal(err)
				}
				defer c.Close()

				if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")); err != nil {
					go shutdown()
					t.Fatal(err)
				}
				<-entered
				go shutdown()
				<-serveDone // Serve returns once shutdown has started
			}

			if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
				t.Fatal(err)
			}

			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				entries, err := os.ReadDir(tmpDir)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) >= 2 {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Fatal("rotation did not happen within deadline")
		})
	}
}

func TestFastHttpd_Shutdown(t *testing.T) {
	testCases := []struct {
		caseName       string
		timeout        time.Duration
		blockHandler   bool
		wantErrIs      error
		wantMaxElapsed time.Duration
	}{
		{
			caseName:       "no_open_connections_returns_fast",
			timeout:        0,
			blockHandler:   false,
			wantErrIs:      nil,
			wantMaxElapsed: 500 * time.Millisecond,
		},
		{
			caseName:       "timeout_elapses_with_blocked_handler",
			timeout:        100 * time.Millisecond,
			blockHandler:   true,
			wantErrIs:      context.DeadlineExceeded,
			wantMaxElapsed: 500 * time.Millisecond,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			t.Parallel()

			ln := fasthttputil.NewInmemoryListener()
			defer ln.Close()

			blockCh := make(chan struct{})
			defer close(blockCh)

			server := &fasthttp.Server{
				Handler: func(ctx *fasthttp.RequestCtx) {
					if tc.blockHandler {
						<-blockCh
					}
				},
			}

			serveDone := make(chan struct{})
			go func() {
				_ = server.Serve(ln)
				close(serveDone)
			}()

			if tc.blockHandler {
				c, err := ln.Dial()
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()

				if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")); err != nil {
					t.Fatal(err)
				}
				time.Sleep(50 * time.Millisecond)
			}

			d := &FastHttpd{
				servers: []listeningServer{{server, ln, tc.timeout}},
			}

			start := time.Now()
			err := d.Shutdown()
			elapsed := time.Since(start)

			if tc.wantErrIs == nil {
				if err != nil {
					t.Errorf("Shutdown() returned %v; want nil", err)
				}
			} else if !errors.Is(err, tc.wantErrIs) {
				t.Errorf("Shutdown() returned %v; want errors.Is(%v)", err, tc.wantErrIs)
			}
			if elapsed > tc.wantMaxElapsed {
				t.Errorf("Shutdown() took %v; want <= %v", elapsed, tc.wantMaxElapsed)
			}
		})
	}
}

func TestFastHttpd_Shutdown_beforeServe(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	server := &fasthttp.Server{}
	d := &FastHttpd{servers: []listeningServer{{server: server, ln: ln}}}
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- server.Serve(ln) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve() returned %v; want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve() kept running after Shutdown()")
	}
}

func TestFastHttpd_Main_shutdownDuringStartup(t *testing.T) {
	// Note: no t.Parallel — this test replaces netListen.
	netListenOrg := netListen
	defer func() { netListen = netListenOrg }()

	d := NewFastHttpd()
	netListen = func(string) (net.Listener, error) {
		if err := d.Shutdown(); err != nil {
			t.Error(err)
		}
		return net.Listen("tcp4", "127.0.0.1:0")
	}

	done := make(chan error, 1)
	go func() { done <- d.Main([]string{"fasthttpd", "-e", "root=."}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Main() returned %v; want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Main() kept running after Shutdown()")
	}
}

func TestFastHttpd_Main_waitsForInFlightRequest(t *testing.T) {
	// Note: no t.Parallel — this test replaces netListen and sends SIGTERM to the whole test process.
	entered := make(chan struct{})
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		_, _ = w.Write([]byte("done"))
	}))
	defer backend.Close()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	netListenOrg := netListen
	defer func() { netListen = netListenOrg }()

	netListen = func(string) (net.Listener, error) { return ln, nil }

	mainDone := make(chan error, 1)
	go func() {
		mainDone <- NewFastHttpd().Main([]string{
			"fasthttpd",
			"-e", "handlers.backend.type=proxy",
			"-e", "handlers.backend.url=" + backend.URL,
			"-e", "routes[0].handler=backend",
		})
	}()

	type result struct {
		status int
		body   string
		err    error
	}
	resCh := make(chan result, 1)
	go func() {
		status, body, err := fasthttp.Get(nil, "http://"+ln.Addr().String()+"/")
		resCh <- result{status, string(body), err}
	}()

	select {
	case <-entered:
	case err := <-mainDone:
		t.Fatalf("Main() returned %v before the request", err)
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reach the backend")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-mainDone:
		close(release)
		t.Fatalf("Main() returned %v with a request in flight", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)

	if res := <-resCh; res.err != nil || res.status != http.StatusOK || res.body != "done" {
		t.Errorf("response = %+v; want 200 done", res)
	}
	select {
	case err := <-mainDone:
		if err != nil {
			t.Errorf("Main() returned %v; want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Main() did not return after the request finished")
	}
}

// stubServerHandler is a handler.ServerHandler with a fixed config and logger.
type stubServerHandler struct {
	cfg    config.Server
	logger logger.Logger
}

func (h *stubServerHandler) Config() config.Server                           { return h.cfg }
func (h *stubServerHandler) Logger() logger.Logger                           { return h.logger }
func (h *stubServerHandler) Handle(ctx *fasthttp.RequestCtx)                 {}
func (h *stubServerHandler) HandleError(ctx *fasthttp.RequestCtx, err error) {}
func (h *stubServerHandler) Close() error                                    { return nil }

func TestFastHttpd_newServer_streamRequestBody(t *testing.T) {
	testCases := []struct {
		caseName string
		stream   bool
		wantLog  bool
	}{
		{caseName: "unset", stream: false, wantLog: false},
		{caseName: "set", stream: true, wantLog: true},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			var logs []string
			h := &stubServerHandler{
				cfg: config.Server{StreamRequestBody: tc.stream},
				logger: &logger.LoggerDelegator{PrintfFunc: func(format string, args ...any) {
					logs = append(logs, format)
				}},
			}
			s, err := (&FastHttpd{}).newServer(h)
			if err != nil {
				t.Fatal(err)
			}
			if s.StreamRequestBody {
				t.Error("StreamRequestBody applied to fasthttp.Server")
			}
			if got := len(logs) > 0; got != tc.wantLog {
				t.Errorf("logged = %v (%q), want %v", got, logs, tc.wantLog)
			}
		})
	}
}
