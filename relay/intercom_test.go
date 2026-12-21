package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const testWSKey = "dGhlIHNhbXBsZSBub25jZQ=="

func intercomRequest(path string) *http.Request {
	r := httptest.NewRequest("GET", "http://camera.example"+path, nil)
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Connection", "keep-alive, Upgrade")
	r.Header.Set("Sec-WebSocket-Key", testWSKey)
	r.Header.Set("Sec-WebSocket-Version", "13")
	r.Header.Set("Cookie", "ring_session=live; other=sensitive")
	r.Header.Set("X-Forwarded-Proto", "https")
	return r
}

func TestIntercomRequiresHandshakeAndSession(t *testing.T) {
	const active = `{"auth_required":true,"authenticated":true}`
	tests := []struct {
		name, path, status string
		change             func(*http.Request)
		code               int
	}{
		{"no session", "cam", active, func(r *http.Request) { r.Header.Del("Cookie") }, 401},
		{"legacy bearer", "cam", active, func(r *http.Request) { r.Header.Del("Cookie"); r.Header.Set("Authorization", "Bearer legacy") }, 401},
		{"expired", "cam", `{"auth_required":true,"authenticated":false}`, nil, 401},
		{"passwordless", "cam", `{"auth_required":false,"authenticated":true}`, nil, 401},
		{"unreachable", "cam", "", nil, 503},
		{"cross origin", "cam", active, func(r *http.Request) {
			r.Header.Set("Origin", "https://other.example")
			r.Header.Set("X-Forwarded-Host", "other.example")
		}, 403},
		{"wrong scheme", "cam", active, func(r *http.Request) { r.Header.Set("Origin", "http://camera.example") }, 403},
		{"multiple origins", "cam", active, func(r *http.Request) {
			r.Header.Add("Origin", "https://camera.example")
			r.Header.Add("Origin", "https://other.example")
		}, 403},
		{"null origin", "cam", active, func(r *http.Request) { r.Header.Set("Origin", "null") }, 403},
		{"upper case", "Cam", active, nil, 404},
		{"too long", strings.Repeat("x", 81), active, nil, 404},
		{"encoded traversal", "%2e%2e%2fpeer", active, nil, 404},
		{"extra path", "cam/other", active, nil, 404},
		{"client-selected query", "cam?socket=other", active, nil, 404},
		{"missing upgrade", "cam", active, func(r *http.Request) { r.Header.Del("Connection") }, 400},
		{"bad version", "cam", active, func(r *http.Request) { r.Header.Set("Sec-WebSocket-Version", "12") }, 400},
		{"invalid challenge", "cam", active, func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", "not-16-bytes") }, 400},
		{"duplicate challenge", "cam", active, func(r *http.Request) { r.Header.Add("Sec-WebSocket-Key", testWSKey) }, 400},
		{"head", "cam", active, func(r *http.Request) { r.Method = "HEAD" }, 405},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := relay{pairKey: "legacy", sessions: checkedSessions(t, func(r *http.Request) (*http.Response, error) {
				if tc.status == "" {
					return nil, errors.New("unavailable")
				}
				return upstreamStatus(200, tc.status), nil
			}), intercomSockets: &intercomSockets{dir: "/private", dial: func(context.Context, string) (net.Conn, error) {
				t.Fatal("dialed unauthorized upstream")
				return nil, nil
			}}}
			r := intercomRequest("/v1/intercom/" + tc.path)
			if tc.change != nil {
				tc.change(r)
			}
			rec := httptest.NewRecorder()
			app.routes().ServeHTTP(rec, r)
			if rec.Code != tc.code {
				t.Fatalf("got %d, wanted %d", rec.Code, tc.code)
			}
		})
	}
	rec := httptest.NewRecorder()
	(&relay{}).routes().ServeHTTP(rec, intercomRequest("/v1/intercom/cam"))
	if rec.Code != 404 {
		t.Fatal("intercom exposed without configuration")
	}
	r := intercomRequest("/v1/intercom/cam")
	r.Header.Set("Origin", "https://camera.example")
	if !validIntercomOrigin(r) {
		t.Fatal("same-origin browser handshake rejected")
	}
}

type oneConnListener struct {
	conn   chan net.Conn
	closed chan struct{}
	once   sync.Once
	addr   net.Addr
}

func newOneConnListener(c net.Conn) *oneConnListener {
	l := &oneConnListener{conn: make(chan net.Conn, 1), closed: make(chan struct{}), addr: c.LocalAddr()}
	l.conn <- c
	return l
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conn:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *oneConnListener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *oneConnListener) Addr() net.Addr { return l.addr }

// Managed macOS sessions can open connected AF_UNIX sockets but prohibit bind(2).
func intercomTestBackend(t *testing.T, sockets *intercomSockets, path string) net.Listener {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err == nil {
		return ln
	}
	if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EACCES) {
		t.Fatal(err)
	}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	var pair [2]net.Conn
	for i, fd := range fds {
		file := os.NewFile(uintptr(fd), "intercom-test")
		pair[i], err = net.FileConn(file)
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pair[i].Close() })
	}
	sockets.dial = func(_ context.Context, requested string) (net.Conn, error) {
		if requested != path {
			return nil, errors.New("incorrect Unix socket path")
		}
		return pair[0], nil
	}
	return newOneConnListener(pair[1])
}

func TestIntercomProxyDuplexUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "ro-ws-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sockets, err := newIntercomSockets(dir)
	if err != nil {
		t.Fatal(err)
	}
	socketPath := filepath.Join(dir, "front-1.sock")
	upstream := intercomTestBackend(t, sockets, socketPath)
	defer upstream.Close()
	clientFrame := []byte{0x82, 0x83, 1, 2, 3, 4, 'm' ^ 1, 'i' ^ 2, 'c' ^ 3}
	speakerFrame := []byte{0x82, 3, 's', 'p', 'k'}
	checked := make(chan error, 1)
	backend := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.RequestURI() != "/" || r.Host != "localhost" {
			checked <- errors.New("wrong bridge target")
			return
		}
		for _, name := range []string{"Cookie", "Authorization", "Origin", "X-Forwarded-Proto", "X-Forwarded-User", "X-Private"} {
			if r.Header.Get(name) != "" {
				checked <- fmt.Errorf("forwarded %s", name)
				return
			}
		}
		w.Header().Set("Set-Cookie", "interim=private")
		w.WriteHeader(http.StatusEarlyHints)
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			checked <- err
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		// RFC 6455's published example key/accept pair.
		fmt.Fprint(buf, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\nSet-Cookie: upstream=private\r\nAuthorization: Bearer internal\r\n\r\n")
		if err := buf.Flush(); err != nil {
			checked <- err
			return
		}
		got := make([]byte, len(clientFrame))
		if _, err := io.ReadFull(buf, got); err != nil {
			checked <- err
			return
		}
		if !bytes.Equal(got, clientFrame) {
			checked <- errors.New("incorrect microphone frame")
			return
		}
		_, err = conn.Write(speakerFrame)
		checked <- err
	})}
	go backend.Serve(upstream)
	defer backend.Close()

	app := relay{sessions: checkedSessions(t, func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Cookie") != "ring_session=live" {
			return nil, errors.New("wrong status cookie")
		}
		return upstreamStatus(200, `{"auth_required":true,"authenticated":true}`), nil
	}), intercomSockets: sockets}
	client, server := net.Pipe()
	defer client.Close()
	frontend := newOneConnListener(server)
	defer frontend.Close()
	proxy := &http.Server{Handler: app.routes()}
	go proxy.Serve(frontend)
	defer proxy.Close()
	client.SetDeadline(time.Now().Add(5 * time.Second))
	req := intercomRequest("/v1/intercom/front-1")
	req.Header.Set("X-Private", "secret")
	req.Header.Set("X-Forwarded-User", "admin")
	req.Header.Set("Authorization", "Bearer unrelated")
	if err := req.Write(client); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(client)
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 101 || resp.Header.Get("Sec-WebSocket-Accept") != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" || resp.Header.Get("Set-Cookie") != "" || resp.Header.Get("Authorization") != "" {
		t.Fatalf("unexpected upgrade response %d", resp.StatusCode)
	}
	if _, err := client.Write(clientFrame); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(speakerFrame))
	if _, err := io.ReadFull(reader, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, speakerFrame) {
		t.Fatal("incorrect speaker frame")
	}
	if err := <-checked; err != nil {
		t.Fatal(err)
	}
}

func TestIntercomDialRejectsFileAndSymlink(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "front.sock")
	if err := os.WriteFile(file, []byte("not a socket"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "back.sock")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, link} {
		if _, err := dialIntercomSocket(context.Background(), path); err == nil || err.Error() != "expected an intercom Unix socket" {
			t.Fatalf("did not reject file or symlink: %v", err)
		}
	}
}
