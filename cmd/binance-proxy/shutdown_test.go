package main

import (
	"binance-proxy/internal/handler"
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// In-memory listeners let both real HTTP servers drain under the test clock.
type pipeListener struct {
	incoming chan net.Conn
	closed   chan struct{}
	once     sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{incoming: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.incoming:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) request(t *testing.T, path string, status int, body string) {
	t.Helper()
	client, server := net.Pipe()
	defer client.Close()
	select {
	case l.incoming <- server:
	case <-l.closed:
		server.Close()
		t.Error("listener closed before request")
		return
	}
	req, err := http.NewRequest(http.MethodPost, "http://proxy"+path, nil)
	if err != nil {
		t.Error(err)
		return
	}
	req.Header.Set("Authorization", "Bearer test-token")
	if err := req.Write(client); err != nil {
		t.Error(err)
		return
	}
	resp, err := http.ReadResponse(bufio.NewReader(client), req)
	if err != nil {
		t.Error(err)
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != status || string(data) != body {
		t.Errorf("%s returned HTTP %d, body %q, error %v", path, resp.StatusCode, data, err)
	}
}

func TestSimultaneousRestartsDrainBothListeners(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		restart := handler.NewRestart("test-token")
		startRestart := make(chan struct{})
		finishWork := make(chan struct{})
		entered := make(chan struct{}, 4)
		mux := http.NewServeMux()
		mux.HandleFunc("/restart", func(w http.ResponseWriter, r *http.Request) {
			entered <- struct{}{}
			<-startRestart
			restart.ServeHTTP(w, r)
		})
		mux.HandleFunc("/work", func(w http.ResponseWriter, r *http.Request) {
			entered <- struct{}{}
			select {
			case <-finishWork:
				_, _ = io.WriteString(w, "finished")
			case <-r.Context().Done():
				t.Error("drain interrupted a request")
			}
		})
		listeners := []*pipeListener{newPipeListener(), newPipeListener()}
		var proxies []proxyListener
		for _, l := range listeners {
			proxies = append(proxies, proxyListener{newProxyServer(":0", mux, io.Discard), l})
		}
		done := make(chan error, 1)
		go func() { done <- serveProxies(context.Background(), restart.Requested(), proxies) }()
		for _, l := range listeners {
			go l.request(t, "/work", http.StatusOK, "finished")
			go l.request(t, "/restart", http.StatusAccepted, `{"status":"restart_requested"}`)
		}
		for range 4 {
			<-entered
		}
		close(startRestart)
		synctest.Wait()
		for i, l := range listeners {
			select {
			case <-l.closed:
			default:
				t.Errorf("listener %d still accepting during drain", i)
			}
		}
		time.Sleep(time.Second)
		select {
		case err := <-done:
			t.Fatalf("shutdown returned with active requests: %v", err)
		default:
		}
		close(finishWork)
		if err := <-done; !errors.Is(err, errRestart) {
			t.Fatalf("shutdown result = %v, want supervisor restart", err)
		}
	})
}

func TestSignalShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		listener := newPipeListener()
		srv := newProxyServer(":0", http.NotFoundHandler(), io.Discard)
		done := make(chan error, 1)
		go func() { done <- serveProxies(ctx, nil, []proxyListener{{srv, listener}}) }()
		synctest.Wait()
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("normal shutdown returned %v", err)
		}
		select {
		case <-listener.closed:
		default:
			t.Fatal("signal left the listener open")
		}
	})
}

func TestDrainDeadlineClosesStalledConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener()
		entered := make(chan struct{})
		srv := newProxyServer(":0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-r.Context().Done()
		}), io.Discard)
		restart := make(chan struct{})
		done := make(chan error, 1)
		go func() { done <- serveProxies(context.Background(), restart, []proxyListener{{srv, listener}}) }()

		client, server := net.Pipe()
		defer client.Close()
		listener.incoming <- server
		if _, err := io.WriteString(client, "GET /work HTTP/1.1\r\nHost: proxy\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		<-entered
		start := time.Now()
		close(restart)
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != proxyShutdownTimeout {
			t.Fatalf("shutdown returned %v after %s", err, time.Since(start))
		}
		if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("connection remained open after shutdown: %v", err)
		}
	})
}
