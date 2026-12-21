package main

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var intercomCameraID = regexp.MustCompile(`^[a-z0-9_-]{1,80}$`)

type intercomSockets struct {
	dir  string
	dial func(context.Context, string) (net.Conn, error)
}

func newIntercomSockets(dir string) (*intercomSockets, error) {
	if dir == "" {
		return nil, nil
	}
	if !filepath.IsAbs(dir) {
		return nil, errors.New("INTERCOM_SOCKET_DIR must be an absolute directory")
	}
	return &intercomSockets{dir: filepath.Clean(dir), dial: dialIntercomSocket}, nil
}

func dialIntercomSocket(ctx context.Context, socketPath string) (net.Conn, error) {
	info, err := os.Lstat(socketPath)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return nil, errors.New("expected an intercom Unix socket")
	}
	dialer := net.Dialer{Timeout: 3 * time.Second}
	return dialer.DialContext(ctx, "unix", socketPath)
}

func isUpgradeConnection(h http.Header) bool {
	for _, header := range h.Values("Connection") {
		for _, token := range strings.Split(header, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

func intercomHandshake(r *http.Request) (string, bool) {
	if r.ProtoMajor != 1 || r.ProtoMinor != 1 || !isUpgradeConnection(r.Header) ||
		len(r.Header.Values("Upgrade")) != 1 || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		len(r.Header.Values("Sec-WebSocket-Version")) != 1 || r.Header.Get("Sec-WebSocket-Version") != "13" ||
		len(r.Header.Values("Sec-WebSocket-Key")) != 1 || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		return "", false
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	nonce, err := base64.StdEncoding.Strict().DecodeString(key)
	return key, err == nil && len(nonce) == 16
}

func validIntercomOrigin(r *http.Request) bool {
	values := r.Header.Values("Origin")
	if len(values) == 0 {
		return true // URLSession on iOS can omit Origin.
	}
	if len(values) != 1 {
		return false
	}
	origin, err := url.Parse(values[0])
	if err != nil || origin.Host == "" || origin.User != nil || origin.Path != "" ||
		origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" {
		return false
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return origin.Scheme == scheme && strings.EqualFold(origin.Host, r.Host)
}

// RFC 6455 uses SHA-1 for the handshake challenge.
func websocketAccept(key string) string {
	hash := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(hash[:])
}

// ReverseProxy can forward interim headers before ModifyResponse runs.
// Only the final WebSocket handshake belongs on this route.
type intercomResponse struct{ http.ResponseWriter }

func (w intercomResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w intercomResponse) WriteHeader(status int) {
	if status >= 200 || status == http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(status)
	}
}

func (s *relay) intercom(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "WebSocket upgrade requires GET", http.StatusMethodNotAllowed)
		return
	}
	id := r.PathValue("id")
	if !intercomCameraID.MatchString(id) || r.URL.Path != "/v1/intercom/"+id || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	key, ok := intercomHandshake(r)
	if !ok {
		log.Printf("Intercom %s: refused a request without a WebSocket upgrade", id)
		http.Error(w, "WebSocket upgrade required", http.StatusBadRequest)
		return
	}
	if !validIntercomOrigin(r) {
		log.Printf("Intercom %s: refused a request from another origin", id)
		http.Error(w, "Invalid origin", http.StatusForbidden)
		return
	}
	authorized, err := s.sessions.authenticated(r)
	if err != nil {
		log.Printf("Intercom %s: could not verify the Ring Off session: %v", id, err)
		http.Error(w, "Could not verify Ring Off session", http.StatusServiceUnavailable)
		return
	}
	if !authorized {
		log.Printf("Intercom %s: refused a request without a signed-in Ring Off session", id)
		http.Error(w, "Sign in to Ring Off to use the intercom", http.StatusUnauthorized)
		return
	}
	// One line per stage, so a failed call shows which hop stopped it.
	started := time.Now()
	connected := false
	socketPath := filepath.Join(s.intercomSockets.dir, id+".sock")
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return s.intercomSockets.dial(ctx, socketPath)
		},
		DisableKeepAlives: true, DisableCompression: true,
		ResponseHeaderTimeout: 5 * time.Second, MaxResponseHeaderBytes: 8192,
	}
	defer transport.CloseIdleConnections()
	proxy := httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(preq *httputil.ProxyRequest) {
			preq.Out.URL = &url.URL{Scheme: "http", Host: "localhost", Path: "/"}
			preq.Out.Host = preq.Out.URL.Host
			// The private bridge only needs the opening handshake.
			preq.Out.Header = make(http.Header)
			preq.Out.Header.Set("Connection", "Upgrade")
			preq.Out.Header.Set("Upgrade", "websocket")
			preq.Out.Header.Set("Sec-WebSocket-Version", "13")
			preq.Out.Header.Set("Sec-WebSocket-Key", key)
			preq.Out.Trailer = nil
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode != http.StatusSwitchingProtocols || !isUpgradeConnection(resp.Header) ||
				!strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
				resp.Header.Get("Sec-WebSocket-Accept") != websocketAccept(key) ||
				resp.Header.Get("Sec-WebSocket-Protocol") != "" || resp.Header.Get("Sec-WebSocket-Extensions") != "" {
				return errors.New("intercom bridge refused the WebSocket handshake")
			}
			connected = true
			log.Printf("Intercom %s: phone connected to the camera", id)
			resp.Header = make(http.Header)
			resp.Header.Set("Connection", "Upgrade")
			resp.Header.Set("Upgrade", "websocket")
			resp.Header.Set("Sec-WebSocket-Accept", websocketAccept(key))
			resp.Trailer = nil
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			log.Printf("Intercom %s: camera bridge unavailable: %v", id, err)
			http.Error(w, "Intercom unavailable", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(intercomResponse{w}, r)
	if connected {
		log.Printf("Intercom %s: call closed after %s", id, time.Since(started).Round(time.Second))
	}
}
