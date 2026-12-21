package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type streamed struct {
	Title    string  `json:"title"`
	Body     string  `json:"body"`
	CameraID *string `json:"camera_id"`
}

// listen opens /v1/alerts as the Android app does and returns a reader of its events.
func listen(t *testing.T, server *httptest.Server, cookie string) (*http.Response, func() (event string, comments int)) {
	t.Helper()
	req, err := http.NewRequest("GET", server.URL+"/v1/alerts", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	lines := bufio.NewReader(resp.Body)
	return resp, func() (string, int) {
		t.Helper()
		var name, data string
		comments := 0
		for {
			line, err := lines.ReadString('\n')
			if err != nil {
				return "", comments
			}
			switch line = strings.TrimSuffix(line, "\n"); {
			case line == "" && data != "":
				if name != "alert" {
					t.Fatalf("event %q", name)
				}
				return data, comments
			case line == "":
			case strings.HasPrefix(line, ":"):
				comments++
			case strings.HasPrefix(line, "event: "):
				name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				data = strings.TrimPrefix(line, "data: ")
			default:
				t.Fatalf("unexpected line %q", line)
			}
		}
	}
}

func decodeStreamed(t *testing.T, event string) streamed {
	t.Helper()
	var a streamed
	if err := json.Unmarshal([]byte(event), &a); err != nil {
		t.Fatalf("%v: %q", err, event)
	}
	return a
}

func alertsTestRelay(t *testing.T, status func() (string, error)) *relay {
	t.Helper()
	store, err := loadDevices(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	listeners := newAlertListeners()
	listeners.heartbeat, listeners.recheck = 40*time.Millisecond, time.Hour
	return &relay{devices: store, names: savedNames(t, map[string]string{"a1b2c3d4e5f6": "Front Door"}), publishKey: "publish",
		alerts: listeners, sessions: checkedSessions(t, func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Cookie") != "ring_session=live" {
				t.Fatalf("unexpected cookies %q", r.Header.Get("Cookie"))
			}
			if r.URL.String() == "http://webapp:8080/api/cameras" {
				return upstreamStatus(200, ringOffCameras), nil
			}
			if r.URL.String() != "http://webapp:8080/api/app/status" {
				t.Fatalf("unexpected request to %s", r.URL)
			}
			body, err := status()
			if err != nil {
				return nil, err
			}
			return upstreamStatus(200, body), nil
		})}
}

func startAlertsServer(t *testing.T, app *relay) *httptest.Server {
	t.Helper()
	// The relay's server timeouts, shortened: a stream outlives them.
	server := httptest.NewUnstartedServer(app.routes())
	server.Config.ReadTimeout, server.Config.WriteTimeout = 100*time.Millisecond, 100*time.Millisecond
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func notify(t *testing.T, server *httptest.Server, title, body string) int {
	t.Helper()
	req, err := http.NewRequest("POST", server.URL+"/notify/publish", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Title", title)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func waitForListeners(t *testing.T, app *relay, n int) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		app.alerts.mu.Lock()
		count := len(app.alerts.listening)
		app.alerts.mu.Unlock()
		if count == n {
			return
		}
	}
	t.Fatalf("expected %d listeners", n)
}

func TestAlertStreamCarriesDirectAndNtfyAlertsToEveryPhone(t *testing.T) {
	app := alertsTestRelay(t, func() (string, error) { return `{"auth_required":true,"authenticated":true}`, nil })
	var pushed [][]byte
	app.send = func(_ context.Context, _ device, payload []byte) error {
		pushed = append(pushed, payload)
		return nil
	}
	server := startAlertsServer(t, app)
	if status := notify(t, server, "Doorbell", "Doorbell rang at camera a1b2c3d4e5f6"); status != 409 {
		t.Fatalf("no phone at all: %d", status)
	}
	first, nextFirst := listen(t, server, "ring_session=live")
	second, nextSecond := listen(t, server, "other=secret; ring_session=live")
	for _, resp := range []*http.Response{first, second} {
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("status %d, headers %v", resp.StatusCode, resp.Header)
		}
	}
	waitForListeners(t, app, 2)
	// Longer than the server's read and write timeouts: the stream stays and heartbeats arrive.
	time.Sleep(300 * time.Millisecond)

	if status := notify(t, server, "Doorbell", "Doorbell rang at camera a1b2c3d4e5f6"); status != 204 {
		t.Fatalf("listening phones without an iPhone: %d", status)
	}
	for _, next := range []func() (string, int){nextFirst, nextSecond} {
		event, comments := next()
		a := decodeStreamed(t, event)
		if a.Title != "Doorbell" || a.Body != "Doorbell rang at Front Door" || a.CameraID == nil || *a.CameraID != "a1b2c3d4e5f6" {
			t.Fatalf("got %#v", a)
		}
		if comments < 3 {
			t.Fatalf("expected the opening comment and heartbeats, got %d comments", comments)
		}
	}
	if len(pushed) != 0 {
		t.Fatal("pushed without an iPhone")
	}

	// A phone that joins later gets nothing from before it listened.
	_, nextLate := listen(t, server, "ring_session=live")
	waitForListeners(t, app, 3)
	if err := app.devices.save(device{Token: strings.Repeat("ab", 32), Environment: "production"}); err != nil {
		t.Fatal(err)
	}
	n := testNtfyListener(t)
	n.client.Transport = transportFunc(func(*http.Request) (*http.Response, error) {
		return upstreamStatus(200, `{"event":"message","topic":"private-topic","title":"Motion Detected","message":"Motion detected at Front Door"}`), nil
	})
	n.read(context.Background(), app)
	if status := notify(t, server, "Ring Off", "Test notification — alerts are working."); status != 204 {
		t.Fatal(status)
	}
	for _, next := range []func() (string, int){nextFirst, nextSecond, nextLate} {
		motion, _ := next()
		if a := decodeStreamed(t, motion); a.Body != "Motion detected at Front Door" || a.CameraID == nil || *a.CameraID != "a1b2c3d4e5f6" {
			t.Fatalf("got %#v", a)
		}
		test, _ := next()
		if a := decodeStreamed(t, test); a.Title != "Ring Off" || a.CameraID != nil {
			t.Fatalf("got %#v", a)
		}
	}
	if len(pushed) != 2 {
		t.Fatalf("Apple got %d pushes", len(pushed))
	}
	if p := decodePush(t, pushed[0]); p.APS.Alert.Body != "Motion detected at Front Door" || *p.CameraID != "a1b2c3d4e5f6" {
		t.Fatalf("got %#v", p)
	}
}

func TestListeningPhoneTeachesTheRelayCameraNames(t *testing.T) {
	app := alertsTestRelay(t, func() (string, error) { return `{"auth_required":true,"authenticated":true}`, nil })
	app.names = loadCameraNames(filepath.Join(t.TempDir(), "names.json"))
	server := startAlertsServer(t, app)
	_, next := listen(t, server, "ring_session=live")
	waitForListeners(t, app, 1)
	if status := notify(t, server, "Motion Detected", "Motion detected at Front Door"); status != 204 {
		t.Fatal(status)
	}
	event, _ := next()
	if a := decodeStreamed(t, event); a.CameraID == nil || *a.CameraID != "a1b2c3d4e5f6" {
		t.Fatalf("got %#v", a)
	}
}

func TestAlertStreamRequiresSession(t *testing.T) {
	const active = `{"auth_required":true,"authenticated":true}`
	tests := []struct {
		name, cookie, status, method string
		code                         int
	}{
		{"no session", "", active, "GET", 401},
		{"ambiguous cookies", "ring_session=live; ring_session=other", active, "GET", 401},
		{"expired", "ring_session=live", `{"auth_required":true,"authenticated":false}`, "GET", 401},
		{"passwordless", "ring_session=live", `{"auth_required":false,"authenticated":true}`, "GET", 401},
		{"unreachable", "ring_session=live", "", "GET", 503},
		{"head", "ring_session=live", active, "HEAD", 405},
		{"post", "ring_session=live", active, "POST", 405},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := alertsTestRelay(t, func() (string, error) {
				if tc.status == "" {
					return "", errors.New("unavailable")
				}
				return tc.status, nil
			})
			r := httptest.NewRequest(tc.method, "/v1/alerts", nil)
			if tc.cookie != "" {
				r.Header.Set("Cookie", tc.cookie)
			}
			w := httptest.NewRecorder()
			app.routes().ServeHTTP(w, r)
			if w.Code != tc.code || len(app.alerts.listening) != 0 {
				t.Fatalf("got %d, wanted %d", w.Code, tc.code)
			}
		})
	}
	w := httptest.NewRecorder()
	(&relay{}).routes().ServeHTTP(w, httptest.NewRequest("GET", "/v1/alerts", nil))
	if w.Code != 404 {
		t.Fatal("alerts exposed without configuration")
	}
}

func TestAlertStreamEndsWhenTheSessionDoes(t *testing.T) {
	var signedOut atomic.Bool
	app := alertsTestRelay(t, func() (string, error) {
		if signedOut.Load() {
			return `{"auth_required":true,"authenticated":false}`, nil
		}
		return `{"auth_required":true,"authenticated":true}`, nil
	})
	app.alerts.recheck = 30 * time.Millisecond
	var unreachable atomic.Bool
	app.sessions.client.Transport = func(next http.RoundTripper) transportFunc {
		return func(r *http.Request) (*http.Response, error) {
			if unreachable.Load() {
				return nil, errors.New("Ring Off restarting")
			}
			return next.RoundTrip(r)
		}
	}(app.sessions.client.Transport)
	server := startAlertsServer(t, app)
	_, next := listen(t, server, "ring_session=live")
	waitForListeners(t, app, 1)
	// A Ring Off that cannot answer for a while is no reason to end the stream.
	unreachable.Store(true)
	time.Sleep(150 * time.Millisecond)
	waitForListeners(t, app, 1)
	unreachable.Store(false)
	signedOut.Store(true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if event, _ := next(); event != "" {
			t.Errorf("unexpected event %q", event)
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stream outlived the session")
	}
	waitForListeners(t, app, 0)
}

func TestSlowPhonesAreDroppedWithoutHoldingUpAlerts(t *testing.T) {
	listeners := newAlertListeners()
	stuck, _ := listeners.join()
	reading, leave := listeners.join()
	for i := 0; i < alertBacklog; i++ {
		if taken := listeners.broadcast("event"); taken != 2 {
			t.Fatalf("alert %d reached %d phones", i, taken)
		}
		<-reading
	}
	if taken := listeners.broadcast("one too many"); taken != 1 {
		t.Fatalf("reached %d phones", taken)
	}
	for range alertBacklog {
		<-stuck
	}
	if _, open := <-stuck; open {
		t.Fatal("a phone that fell behind kept its stream")
	}
	if event := <-reading; event != "one too many" {
		t.Fatal(event)
	}
	leave()
	leave()
	if _, open := <-reading; open || len(listeners.listening) != 0 {
		t.Fatal("stream not closed")
	}

	// Beyond the limit the oldest stream makes way for the newest.
	first, _ := listeners.join()
	for range maxListeners {
		listeners.join()
	}
	if _, open := <-first; open || len(listeners.listening) != maxListeners {
		t.Fatal("expected the oldest stream to close")
	}

	// Apple delivery never waits for a phone that is not reading.
	app := alertsTestRelay(t, func() (string, error) { return "", nil })
	app.alerts.join()
	if err := app.devices.save(device{Token: strings.Repeat("ab", 32), Environment: "production"}); err != nil {
		t.Fatal(err)
	}
	pushed := 0
	app.send = func(context.Context, device, []byte) error { pushed++; return nil }
	for range alertBacklog * 2 {
		r := httptest.NewRequest("POST", "/notify/publish", strings.NewReader("Doorbell rang at camera a1b2c3d4e5f6"))
		r.Header.Set("Title", "Doorbell")
		w := httptest.NewRecorder()
		app.routes().ServeHTTP(w, r)
		if w.Code != 204 {
			t.Fatal(w.Code)
		}
	}
	if pushed != alertBacklog*2 {
		t.Fatalf("Apple got %d pushes", pushed)
	}
}
