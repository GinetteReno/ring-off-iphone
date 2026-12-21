package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Ring Off's alert texts (webapp main.py send_notification and the MQTT
// handlers that call send_device_alert) for the doorbell on the test Pi.
var ringOffAlerts = []struct{ title, body, named string }{
	{"Motion Detected", "Motion detected at camera a1b2c3d4e5f6", "Motion detected at Front Door"},
	{"Person Detected", "Person detected at camera a1b2c3d4e5f6", "Person detected at Front Door"},
	{"Doorbell", "Doorbell rang at camera a1b2c3d4e5f6", "Doorbell rang at Front Door"},
	{"Low Battery", "Battery at 15% on a1b2c3d4e5f6", "Battery at 15% on Front Door"},
	{"Device Offline", "Connection lost to device a1b2c3d4e5f6", "Connection lost to Front Door"},
}

// GET /api/cameras as the app receives it: the name comes from camera_names in
// Ring Off's settings, or from the go2rtc stream name when none is set.
const ringOffCameras = `[{"id":"front_door","name":"Front Door","stream":"front_door","device_id":"a1b2c3d4e5f6","has_snapshot":true},` +
	`{"id":"garage","name":"Garage","stream":"garage","device_id":null,"has_snapshot":false}]`

type pushed struct {
	CameraID *string `json:"camera_id"`
	APS      struct {
		Alert alert
		Sound string
	}
}

func decodePush(t *testing.T, payload []byte) pushed {
	t.Helper()
	var p pushed
	if err := json.Unmarshal(payload, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func must(t *testing.T) func([]byte, error) []byte {
	return func(b []byte, err error) []byte {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
}

func savedNames(t *testing.T, names map[string]string) *cameraNames {
	t.Helper()
	c := loadCameraNames(filepath.Join(t.TempDir(), "names.json"))
	if err := c.replace(names); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAlertTextNamesTheCameraButKeepsTheID(t *testing.T) {
	names := savedNames(t, map[string]string{"a1b2c3d4e5f6": "Front Door"})
	for _, a := range ringOffAlerts {
		for _, n := range []*cameraNames{names, nil} {
			p := decodePush(t, must(t)((alert{a.title, a.body}).payload(n)))
			want := a.named
			if n == nil {
				want = a.body
			}
			if p.APS.Alert != (alert{a.title, want}) || p.CameraID == nil || *p.CameraID != "a1b2c3d4e5f6" || p.APS.Sound != "default" {
				t.Fatalf("%s: got %#v", a.title, p)
			}
		}
	}
	// The app matches camera_id exactly, so its case must not change.
	p := decodePush(t, must(t)((alert{"Doorbell", "Doorbell rang at camera A1B2C3D4E5F6"}).payload(names)))
	if p.APS.Alert.Body != "Doorbell rang at Front Door" || *p.CameraID != "A1B2C3D4E5F6" {
		t.Fatalf("got %#v", p)
	}
	for _, a := range []alert{
		{"Doorbell", "Doorbell rang at camera ffffffffffff"},                 // No name known.
		{"Device Offline", "Connection lost to device a1b2c3d4e5f6 (chime)"}, // Not Ring Off's text.
		{"Ring Off", "Test notification — alerts are working."},
	} {
		if p := decodePush(t, must(t)(a.payload(names))); p.APS.Alert != a {
			t.Fatalf("changed %#v", p.APS.Alert)
		}
	}
	if p := decodePush(t, must(t)((alert{"Ring Off", "Test notification — alerts are working."}).payload(names))); p.CameraID != nil {
		t.Fatal("test alert must open without a camera ID")
	}
}

// Ring Off releases with device_label name the camera in the text, or write
// "camera <ID>" (and "chime <ID>") when it has no name.
func TestAlertTextThatNamesTheCameraStillOpensIt(t *testing.T) {
	names := savedNames(t, map[string]string{
		"a1b2c3d4e5f6": "Front Door", "aaaa11112222": "Back Door", "bbbb33334444": "Back Door",
		"cccc55556666": strings.Repeat("Ä", 70),
	})
	tests := []struct{ title, body, shown, id string }{
		{"Motion Detected", "Motion detected at Front Door", "", "a1b2c3d4e5f6"},
		{"Person Detected", "Person detected at Front Door", "", "a1b2c3d4e5f6"},
		{"Doorbell", "Doorbell rang at Front Door", "", "a1b2c3d4e5f6"},
		{"Doorbell", "Doorbell rang at Front  Door", "", "a1b2c3d4e5f6"},
		{"Low Battery", "Battery at 15% on Front Door", "", "a1b2c3d4e5f6"},
		{"Device Offline", "Connection lost to Front Door", "", "a1b2c3d4e5f6"},
		{"Doorbell", "Doorbell rang at " + strings.Repeat("Ä", 70), "", "cccc55556666"},
		{"Low Battery", "Battery at 15% on camera a1b2c3d4e5f6", "Battery at 15% on Front Door", "a1b2c3d4e5f6"},
		{"Device Offline", "Connection lost to camera a1b2c3d4e5f6", "Connection lost to Front Door", "a1b2c3d4e5f6"},
		{"Device Offline", "Connection lost to chime 0123456789ab", "", "0123456789ab"},
		{"Low Battery", "Battery at 80% on chime 0123456789ab", "", "0123456789ab"},
		{"Doorbell", "Doorbell rang at camera ffffffffffff", "", "ffffffffffff"},
		// Two cameras share the name, or none has it.
		{"Doorbell", "Doorbell rang at Back Door", "", ""},
		{"Motion Detected", "Motion detected at Shed", "", ""},
		{"Low Battery", "Battery at 15% on Shed", "", ""},
		{"Device Offline", "Connection lost to Shed", "", ""},
		{"Ring Off", "Test notification — alerts are working.", "", ""},
	}
	for _, test := range tests {
		shown := test.shown
		if shown == "" {
			shown = test.body
		}
		p := decodePush(t, must(t)((alert{test.title, test.body}).payload(names)))
		if p.APS.Alert != (alert{test.title, shown}) || (p.CameraID == nil) != (test.id == "") ||
			(p.CameraID != nil && *p.CameraID != test.id) {
			t.Fatalf("%q: got %#v", test.body, p)
		}
	}
}

func TestRegistrationLearnsNamesForDirectAndNtfyAlerts(t *testing.T) {
	var logs bytes.Buffer
	previousLog := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousLog) })

	dir := t.TempDir()
	devicePath, namesPath := filepath.Join(dir, "device.json"), filepath.Join(dir, "names.json")
	store, err := loadDevices(devicePath)
	if err != nil {
		t.Fatal(err)
	}
	cameraRequests := 0
	sessions := checkedSessions(t, func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Cookie") != "ring_session=phone-session-value" {
			t.Fatalf("unexpected cookies: %q", r.Header.Get("Cookie"))
		}
		switch r.URL.String() {
		case "http://webapp:8080/api/app/status":
			return upstreamStatus(200, `{"auth_required":true,"authenticated":true}`), nil
		case "http://webapp:8080/api/cameras":
			cameraRequests++
			if r.Method != http.MethodGet {
				t.Fatal(r.Method)
			}
			return upstreamStatus(200, ringOffCameras), nil
		}
		t.Fatalf("unexpected request to %s", r.URL)
		return nil, nil
	})
	app := relay{devices: store, names: loadCameraNames(namesPath), sessions: sessions, publishKey: "publish"}
	token := strings.Repeat("0a", 32)
	r := httptest.NewRequest("PUT", "/v1/device", strings.NewReader(`{"token":"`+token+`","environment":"production"}`))
	r.Header.Set("Cookie", "other=secret; ring_session=phone-session-value")
	w := httptest.NewRecorder()
	app.routes().ServeHTTP(w, r)
	if w.Code != 204 || cameraRequests != 1 {
		t.Fatalf("status %d, camera list requests %d", w.Code, cameraRequests)
	}
	info, err := os.Stat(namesPath)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("names were not saved privately", err)
	}
	data, _ := os.ReadFile(namesPath)
	if string(data) != `{"a1b2c3d4e5f6":"Front Door"}` {
		t.Fatalf("saved %s", data)
	}

	// After a restart, both delivery modes name the camera.
	store, err = loadDevices(devicePath)
	if err != nil {
		t.Fatal(err)
	}
	var sent [][]byte
	restarted := relay{devices: store, names: loadCameraNames(namesPath), publishKey: "publish",
		send: func(_ context.Context, d device, b []byte) error {
			if d.Token != token {
				t.Fatal("wrong phone")
			}
			sent = append(sent, b)
			return nil
		}}
	direct := httptest.NewRequest("POST", "/notify/publish", strings.NewReader("Doorbell rang at camera a1b2c3d4e5f6"))
	direct.Header.Set("Title", "Doorbell")
	w = httptest.NewRecorder()
	restarted.routes().ServeHTTP(w, direct)
	if w.Code != 204 {
		t.Fatal(w.Code)
	}
	n := testNtfyListener(t)
	n.client.Transport = transportFunc(func(*http.Request) (*http.Response, error) {
		return upstreamStatus(200, strings.Join([]string{
			`{"id":"hwQ2YpKdmg","time":1797814965,"expires":1797858165,"event":"open","topic":"private-topic"}`,
			`{"id":"sPs71M8A2T","time":1797814965,"expires":1797858165,"event":"message","topic":"private-topic","title":"Motion Detected","message":"Motion detected at camera a1b2c3d4e5f6"}`,
		}, "\n")), nil
	})
	n.read(context.Background(), &restarted)
	if len(sent) != 2 {
		t.Fatalf("sent %d pushes", len(sent))
	}
	for i, want := range []alert{{"Doorbell", "Doorbell rang at Front Door"}, {"Motion Detected", "Motion detected at Front Door"}} {
		p := decodePush(t, sent[i])
		if p.APS.Alert != want || p.CameraID == nil || *p.CameraID != "a1b2c3d4e5f6" {
			t.Fatalf("push %d: %#v", i, p)
		}
	}
	for _, private := range []string{"phone-session-value", "secret"} {
		if strings.Contains(logs.String(), private) || strings.Contains(string(data), private) {
			t.Fatal("cookie was logged or stored")
		}
	}
}

func TestLegacyPairingOnPasswordlessRingOffAlsoLearnsNames(t *testing.T) {
	store, err := loadDevices(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	names := loadCameraNames(filepath.Join(t.TempDir(), "names.json"))
	app := relay{devices: store, names: names, pairKey: "pair", sessions: checkedSessions(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "http://webapp:8080/api/cameras" || r.Header.Get("Cookie") != "" {
			t.Fatalf("unexpected request to %s with cookies %q", r.URL, r.Header.Get("Cookie"))
		}
		return upstreamStatus(200, ringOffCameras), nil
	})}
	r := httptest.NewRequest("PUT", "/v1/device", strings.NewReader(`{"token":"`+strings.Repeat("0b", 32)+`","environment":"sandbox"}`))
	r.Header.Set("Authorization", "Bearer pair")
	w := httptest.NewRecorder()
	app.routes().ServeHTTP(w, r)
	if name, _ := names.name("a1b2c3d4e5f6"); w.Code != 204 || name != "Front Door" {
		t.Fatalf("status %d, name %q", w.Code, name)
	}
}

func TestCameraNameFailuresNeverBlockRegistration(t *testing.T) {
	tests := []struct {
		name string
		code int
		body string
	}{
		{"signed out", 401, `{"detail":"Not authenticated"}`},
		{"server error", 500, ""},
		{"redirect refused", 302, ""},
		{"network error", 0, ""},
		{"timeout", -1, ""},
		{"invalid JSON", 200, ringOffCameras + "trailing"},
		{"wrong shape", 200, `{"device_id":"a1b2c3d4e5f6","name":"Wrong"}`},
		{"oversize", 200, ringOffCameras + strings.Repeat(" ", 64*1024)},
		{"go2rtc unavailable", 200, "[]"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			store, err := loadDevices(filepath.Join(dir, "device.json"))
			if err != nil {
				t.Fatal(err)
			}
			namesPath := filepath.Join(dir, "names.json")
			if err := loadCameraNames(namesPath).replace(map[string]string{"a1b2c3d4e5f6": "Front Door"}); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(namesPath)
			names := loadCameraNames(namesPath)
			cameraRequests := 0
			app := relay{devices: store, names: names, sessions: checkedSessions(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/api/app/status" {
					return upstreamStatus(200, `{"auth_required":true,"authenticated":true}`), nil
				}
				cameraRequests++
				if r.URL.String() != "http://webapp:8080/api/cameras" {
					t.Fatalf("followed to %s", r.URL)
				}
				switch test.code {
				case 0:
					return nil, errors.New("unavailable")
				case -1:
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				response := upstreamStatus(test.code, test.body)
				if test.code == 302 {
					response.Header.Set("Location", "https://redirect.invalid/api/cameras")
				}
				return response, nil
			})}
			r := httptest.NewRequest("PUT", "/v1/device", strings.NewReader(`{"token":"`+strings.Repeat("0c", 32)+`","environment":"production"}`))
			r.AddCookie(&http.Cookie{Name: "ring_session", Value: "phone"})
			w := httptest.NewRecorder()
			app.routes().ServeHTTP(w, r)
			after, _ := os.ReadFile(namesPath)
			if w.Code != 204 || store.get().Token == "" || cameraRequests != 1 || !bytes.Equal(before, after) {
				t.Fatalf("status %d, camera list requests %d, names %s", w.Code, cameraRequests, after)
			}
			if name, _ := names.name("a1b2c3d4e5f6"); name != "Front Door" {
				t.Fatal("lost the saved name")
			}
		})
	}
}

func TestSavedNamesAndExistingRegistrationLoad(t *testing.T) {
	dir := t.TempDir()
	// device.json exactly as relay v5 writes it.
	v5 := `{"token":"` + strings.Repeat("ab", 32) + `","environment":"production"}`
	if err := os.WriteFile(filepath.Join(dir, "device.json"), []byte(v5), 0600); err != nil {
		t.Fatal(err)
	}
	if d, err := loadDevices(filepath.Join(dir, "device.json")); err != nil || d.get().Token != strings.Repeat("ab", 32) {
		t.Fatal("existing registration did not load", err)
	}
	path := filepath.Join(dir, "names.json")
	if err := os.WriteFile(path, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadCameraNames(path).name("a1b2c3d4e5f6"); ok {
		t.Fatal("unreadable names must start empty")
	}
	names := loadCameraNames(path)
	if err := names.replace(map[string]string{
		// A line break becomes a space; a right-to-left override is dropped.
		"A1B2C3D4E5F6": "  Front\nDoor\xe2\x80\xae ", "bad id!": "Hidden", "empty": " \t",
		"side": strings.Repeat("Ä", 70),
	}); err != nil {
		t.Fatal(err)
	}
	reloaded := loadCameraNames(path)
	for id, want := range map[string]string{"a1b2c3d4e5f6": "Front Door", "side": strings.Repeat("Ä", 64)} {
		if got, _ := reloaded.name(id); got != want {
			t.Fatalf("%s: %q", id, got)
		}
	}
	for _, id := range []string{"bad id!", "empty"} {
		if _, ok := reloaded.name(id); ok {
			t.Fatalf("kept %q", id)
		}
	}
}

func TestCameraListAddressFollowsStatusAddress(t *testing.T) {
	for status, cameras := range map[string]string{
		"http://ring-webapp:8080/api/app/status":          "http://ring-webapp:8080/api/cameras",
		"https://home.example.com/ringoff/api/app/status": "https://home.example.com/ringoff/api/cameras",
		"http://webapp:8080/custom/status":                "",
	} {
		s, err := newRingSessions(status)
		if err != nil || s.camerasURL != cameras {
			t.Fatalf("%s: %q %v", status, s.camerasURL, err)
		}
	}
	s, _ := newRingSessions("http://webapp:8080/custom/status")
	s.client.Transport = transportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("no camera list address to ask")
		return nil, nil
	})
	if found, err := s.cameraNames(httptest.NewRequest("PUT", "/v1/device", nil)); found != nil || err != nil {
		t.Fatal("expected no names")
	}
}
