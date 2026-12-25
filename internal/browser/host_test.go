package browser

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"
)

func TestHostReportsMissingEntryAsset(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	fake := &routeService{}
	_, err = newHost(listener, fake, fake, fstest.MapFS{}, Preview)
	if !errors.Is(err, ErrAssetsUnavailable) {
		t.Fatalf("missing entry: %v", err)
	}
}

func TestHostSeparatesLaunchModeRoutes(t *testing.T) {
	for _, test := range []struct {
		name                    string
		mode                    Mode
		entry, other, api, deny string
	}{
		{"preview", Preview, "/", "/demo", "/api/status", "/demo/api/status"},
		{"shared demo", SharedDemo, "/demo", "/", "/demo/api/status", "/api/status"},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			fake := &routeService{}
			assets := fstest.MapFS{"index.html": {Data: []byte("entry")}, "assets/app.js": {Data: []byte("script")}}
			host, err := newHost(listener, fake, fake, assets, test.mode)
			if err != nil {
				_ = listener.Close()
				t.Fatal(err)
			}
			go func() { _ = host.Serve() }()
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := host.Shutdown(ctx); err != nil {
					t.Error(err)
				}
			})
			// Route assertions use independent requests. Graceful shutdown is tested separately.
			client := &http.Client{
				Timeout:   5 * time.Second,
				Transport: &http.Transport{DisableKeepAlives: true},
			}
			for path, expected := range map[string]int{
				test.entry: http.StatusOK, test.other: http.StatusNotFound,
				test.api: http.StatusConflict, test.deny: http.StatusNotFound,
				"/assets/app.js": http.StatusOK,
			} {
				response, err := client.Get("http://" + listener.Addr().String() + path)
				if err != nil {
					t.Fatal(err)
				}
				_, readErr := io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
				if readErr != nil {
					t.Fatalf("%s: %v", path, readErr)
				}
				if response.StatusCode != expected {
					t.Errorf("%s: got %d, want %d", path, response.StatusCode, expected)
				}
			}
		})
	}
}

func TestHostShutdownBoundsStalledChannelClose(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	blocked := &delayedCloseListener{Listener: listener, entered: make(chan struct{}), release: make(chan struct{})}
	fake := &routeService{}
	host, err := newHost(blocked, fake, fake, fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("demo")}}, Preview)
	if err != nil {
		_ = listener.Close()
		t.Fatal(err)
	}
	serveDone := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	var conn *websocket.Conn
	var shutdownDone <-chan struct{}
	t.Cleanup(func() {
		close(blocked.release)
		cancel()
		if shutdownDone != nil {
			cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			select {
			case <-shutdownDone:
			case <-cleanup.Done():
				t.Error("first shutdown caller did not finish during cleanup")
				return
			}
		}
		// The first Shutdown intentionally has an expired deadline and may not
		// have joined revocation. Confirm shutdown with a fresh context.
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := host.Shutdown(cleanup); err != nil {
			t.Errorf("cleanup after release: %v", err)
			return
		}
		if conn != nil {
			_ = conn.CloseNow()
		}
		select {
		case err := <-serveDone:
			if err != nil {
				t.Error(err)
			}
		case <-cleanup.Done():
			t.Error("host Serve did not finish during cleanup")
		}
	})
	go func() { serveDone <- host.Serve() }()
	base := "http://" + listener.Addr().String()
	headers := http.Header{"Origin": []string{base}}
	conn, _, err = websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/api/session/stream", &websocket.DialOptions{HTTPHeader: headers, Subprotocols: []string{"gk80-v1"}})
	if err != nil {
		t.Fatal(err)
	}
	_, body, err := conn.Read(ctx)
	if err != nil || !json.Valid(body) {
		t.Fatal("channel not admitted")
	}
	blocked.armed.Store(true)
	deadline, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	result := make(chan error, 1)
	done := make(chan struct{})
	shutdownDone = done
	go func() {
		defer close(done)
		result <- host.Shutdown(deadline)
	}()
	select {
	case <-blocked.entered:
	case <-ctx.Done():
		t.Fatal("channel close did not start")
	}
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("stalled shutdown was reported as confirmed")
		}
	case <-ctx.Done():
		t.Fatal("shutdown exceeded its deadline")
	}
}

type blockedAssets struct {
	fs.FS
	entered chan struct{}
	release chan struct{}
}

func (a blockedAssets) Open(name string) (fs.File, error) {
	if name == "slow.js" {
		a.entered <- struct{}{}
		<-a.release
	}
	return a.FS.Open(name)
}

func TestHostBoundsConcurrentAssetReads(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	assets := blockedAssets{FS: fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("demo")}, "slow.js": &fstest.MapFile{Data: []byte("script")}}, entered: make(chan struct{}, 4), release: make(chan struct{})}
	fake := &routeService{}
	host, err := newHost(listener, fake, fake, assets, Preview)
	if err != nil {
		_ = listener.Close()
		t.Fatal(err)
	}
	serveDone := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	completed := make(chan struct{}, 4)
	launched := 0
	t.Cleanup(func() {
		close(assets.release)
		cancel()
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := host.Shutdown(cleanup); err != nil {
			t.Error(err)
		}
		for range launched {
			select {
			case <-completed:
			case <-cleanup.Done():
				t.Error("asset request did not finish during cleanup")
				return
			}
		}
		select {
		case err := <-serveDone:
			if err != nil {
				t.Error(err)
			}
		case <-cleanup.Done():
			t.Error("host Serve did not finish during cleanup")
		}
	})
	go func() { serveDone <- host.Serve() }()
	url := "http://" + listener.Addr().String() + "/slow.js"
	for range 4 {
		launched++
		go func() {
			defer func() { completed <- struct{}{} }()
			r, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if response, err := http.DefaultClient.Do(r); err == nil {
				_ = response.Body.Close()
			}
		}()
	}
	for range 4 {
		select {
		case <-assets.entered:
		case <-ctx.Done():
			t.Fatal("asset requests did not start")
		}
	}
	r, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("asset admission: %d", response.StatusCode)
	}
}

func TestHostServesOnlyAssetsAndBoundApplicationRoutes(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fake := &routeService{}
	assets := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("demo entry")}, "assets/app.js": &fstest.MapFile{Data: []byte("demo script")}}
	host, err := newHost(listener, fake, fake, assets, Preview)
	if err != nil {
		t.Fatal(err)
	}
	serve := make(chan error, 1)
	go func() { serve <- host.Serve() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer func() {
		if err := host.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()
	base := "http://" + listener.Addr().String()
	request := func(method, path, hostHeader string) (int, string) {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, method, base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if hostHeader != "" {
			r.Host = hostHeader
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(data)
	}
	if code, body := request(http.MethodGet, "/", ""); code != 200 || body != "demo entry" {
		t.Fatalf("entry: %d %q", code, body)
	}
	if code, _ := request(http.MethodGet, "/api/status", ""); code != http.StatusConflict {
		t.Fatalf("unbound API: %d", code)
	}
	if code, _ := request(http.MethodGet, "/", "other.invalid"); code != http.StatusForbidden {
		t.Fatalf("host mismatch: %d", code)
	}
	if code, body := request(http.MethodGet, "/assets/", ""); code != http.StatusNotFound || strings.Contains(body, "app.js") {
		t.Fatalf("directory listing: %d", code)
	}
	if code, _ := request(http.MethodPost, "/", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("asset POST: %d", code)
	}
	if err := host.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-serve:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("host did not stop")
	}
}
