package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func checkedSessions(t *testing.T, transport transportFunc) *ringSessions {
	t.Helper()
	sessions, err := newRingSessions("http://webapp:8080/api/app/status")
	if err != nil {
		t.Fatal(err)
	}
	sessions.client.Transport = transport
	return sessions
}

func upstreamStatus(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestSessionRegistrationUsesOnlyTrustedStatus(t *testing.T) {
	const bothTrue = `{"auth_required":true,"authenticated":true}`
	tests := []struct {
		name, cookie, response string
		code, calls, expected  int
	}{
		{"signed in", "other=secret; ring_session=session", bothTrue, 200, 1, 204},
		{"no session", "other=session", bothTrue, 200, 0, 401},
		{"blank session", "ring_session=", bothTrue, 200, 0, 401},
		{"ambiguous cookies", "ring_session=session; ring_session=other", bothTrue, 200, 0, 401},
		{"expired or spoofed session", "ring_session=session", `{"auth_required":true,"authenticated":false}`, 200, 1, 401},
		{"passwordless server", "ring_session=session", `{"auth_required":false,"authenticated":true}`, 200, 1, 401},
		{"missing password flag", "ring_session=session", `{"authenticated":true}`, 200, 1, 401},
		{"missing auth flag", "ring_session=session", `{"auth_required":true}`, 200, 1, 401},
		{"unauthorized", "ring_session=session", bothTrue, 401, 1, 401},
		{"forbidden", "ring_session=session", bothTrue, 403, 1, 401},
		{"redirect refused", "ring_session=session", bothTrue, 302, 1, 503},
		{"backend error", "ring_session=session", bothTrue, 500, 1, 503},
		{"network error", "ring_session=session", "", 0, 1, 503},
		{"invalid JSON", "ring_session=session", bothTrue + "trailing", 200, 1, 503},
		{"oversize body", "ring_session=session", bothTrue + strings.Repeat(" ", 4096), 200, 1, 503},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, err := loadDevices(filepath.Join(t.TempDir(), "device.json"))
			if err != nil {
				t.Fatal(err)
			}
			calls, cameraCalls := 0, 0
			names := loadCameraNames(filepath.Join(t.TempDir(), "names.json"))
			app := relay{devices: store, names: names, sessions: checkedSessions(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.String() == "http://webapp:8080/api/cameras" {
					// Only a registration that was accepted asks for camera names.
					cameraCalls++
					if r.Method != http.MethodGet || r.Header.Get("Cookie") != "ring_session=session" {
						t.Fatal("incorrect camera list request")
					}
					return upstreamStatus(200, "[]"), nil
				}
				calls++
				if r.Method != http.MethodGet || r.URL.String() != "http://webapp:8080/api/app/status" {
					t.Fatal("incorrect status request")
				}
				if r.Header.Get("Cookie") != "ring_session=session" {
					t.Fatalf("unexpected cookies: %q", r.Header.Get("Cookie"))
				}
				for _, untrusted := range []string{"Authorization", "X-Forwarded-User", "X-Forwarded-Host", "X-RingOff-Status-URL"} {
					if r.Header.Get(untrusted) != "" {
						t.Fatalf("forwarded %s", untrusted)
					}
				}
				if test.code == 0 {
					return nil, errors.New("upstream unavailable")
				}
				response := upstreamStatus(test.code, test.response)
				if test.code == 302 {
					response.Header.Set("Location", "https://redirect.invalid/")
				}
				return response, nil
			})}
			data := `{"token":"` + strings.Repeat("01", 32) + `","environment":"production","auth_required":true,"authenticated":true}`
			r := httptest.NewRequest("PUT", "/v1/device?authenticated=true&status_url=https://untrusted.invalid", strings.NewReader(data))
			r.Header.Set("Cookie", test.cookie)
			r.Header.Set("Authorization", "Bearer spoofed")
			r.Header.Set("X-Forwarded-User", "admin")
			r.Header.Set("X-Forwarded-Host", "untrusted.invalid")
			r.Header.Set("X-RingOff-Status-URL", "https://untrusted.invalid")
			w := httptest.NewRecorder()
			app.routes().ServeHTTP(w, r)
			if w.Code != test.expected || calls != test.calls || (cameraCalls == 1) != (test.expected == 204) || cameraCalls > 1 {
				t.Fatalf("status %d, calls %d, camera list calls %d", w.Code, calls, cameraCalls)
			}
			if (store.get().Token != "") != (test.expected == 204) {
				t.Fatal("unexpected stored registration")
			}
		})
	}
}

func TestRegistrationAvailabilityAndConditionalRemoval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device.json")
	store, err := loadDevices(path)
	if err != nil {
		t.Fatal(err)
	}
	current := device{Token: strings.Repeat("ac", 32), Environment: "production"}
	if err := store.save(current); err != nil {
		t.Fatal(err)
	}
	app := relay{devices: store, pairKey: "legacy", sessions: checkedSessions(t, func(r *http.Request) (*http.Response, error) {
		return upstreamStatus(200, `{"authenticated":true,"auth_required":true}`), nil
	})}
	routes := app.routes()
	call := func(method string, d device, session bool, expected int) {
		t.Helper()
		body, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, "/v1/device", strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer legacy")
		if session {
			r.AddCookie(&http.Cookie{Name: "ring_session", Value: "active"})
		}
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("%s returned %d", method, w.Code)
		}
		if expected == 204 && w.Body.Len() != 0 {
			t.Fatal("unexpected device data")
		}
	}
	call("HEAD", device{}, false, 401)
	call("HEAD", device{}, true, 204)
	call("DELETE", current, false, 401)
	call("DELETE", device{}, true, 400)
	call("DELETE", device{Token: strings.Repeat("cd", 32), Environment: current.Environment}, true, 204)
	call("DELETE", device{Token: current.Token, Environment: "sandbox"}, true, 204)
	stored, err := loadDevices(path)
	if err != nil || stored.get() != current || store.get() != current {
		t.Fatal("current registration was lost")
	}
	call("DELETE", current, true, 204)
	call("DELETE", current, true, 204)
	stored, err = loadDevices(path)
	if err != nil || stored.get() != (device{}) || store.get() != (device{}) {
		t.Fatal("registration still exists")
	}
}
