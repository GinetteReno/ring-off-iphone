package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeAppleKey(t *testing.T, path string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestAppleSettingsAreAllOrNothing(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "AuthKey.p8")
	writeAppleKey(t, key)
	broken := filepath.Join(dir, "broken.p8")
	if err := os.WriteFile(broken, []byte("not a key"), 0600); err != nil {
		t.Fatal(err)
	}
	previous := defaultAppleKey
	t.Cleanup(func() { defaultAppleKey = previous })
	defaultAppleKey = filepath.Join(dir, "missing.p8")

	if p, err := newProvider("", "", "", ""); p != nil || err != nil {
		t.Fatalf("no settings should turn Apple push off, got %v %v", p, err)
	}
	p, err := newProvider("team", "key", "my.ringoff", key)
	if err != nil || p.teamID != "team" || p.keyID != "key" || p.bundleID != "my.ringoff" || p.key == nil || p.client == nil {
		t.Fatalf("full settings: %v %v", p, err)
	}
	for _, test := range []struct {
		name, team, keyID, bundle, file, wants string
	}{
		{"team only", "team", "", "", key, "set APNS_KEY_ID and APNS_BUNDLE_ID too"},
		{"no bundle", "team", "key", "", key, "set APNS_BUNDLE_ID too"},
		{"key file only", "", "", "", key, "APNS_KEY_FILE is set"},
		{"key missing", "team", "key", "my.ringoff", filepath.Join(dir, "typo.p8"), "could not read APNs signing key"},
		{"default key missing", "team", "key", "my.ringoff", "", "could not read APNs signing key"},
		{"not a key", "team", "key", "my.ringoff", broken, "invalid APNs PEM key"},
	} {
		t.Run(test.name, func(t *testing.T) {
			p, err := newProvider(test.team, test.keyID, test.bundle, test.file)
			if p != nil || err == nil || !strings.Contains(err.Error(), test.wants) {
				t.Fatalf("got %v %v, wanted an error about %q", p, err, test.wants)
			}
		})
	}
	// A key mounted where the relay looks for it, without the settings, is half a setup too.
	defaultAppleKey = key
	if p, err := newProvider("", "", "", ""); p != nil || err == nil || !strings.Contains(err.Error(), "found an APNs key at "+key) {
		t.Fatalf("got %v %v", p, err)
	}
}

func TestRelayWithoutApplePush(t *testing.T) {
	store, err := loadDevices(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	// A registration saved while the relay still had an Apple key.
	if err := store.save(device{Token: strings.Repeat("ab", 32), Environment: "production"}); err != nil {
		t.Fatal(err)
	}
	app := alertsTestRelay(t, func() (string, error) { return `{"auth_required":true,"authenticated":true}`, nil })
	app.devices, app.appleOff = store, true
	call := func(method, path, cookie, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if cookie != "" {
			r.Header.Set("Cookie", cookie)
		}
		r.Header.Set("Title", "Ring Off")
		w := httptest.NewRecorder()
		app.routes().ServeHTTP(w, r)
		return w
	}
	// RingPush.swift shows "iPhone notifications aren’t available on this Ring Off
	// server" for 404 from checkPushSupport, and never asks Apple for a token.
	registration := `{"token":"` + strings.Repeat("cd", 32) + `","environment":"production"}`
	for _, method := range []string{"HEAD", "PUT"} {
		for _, cookie := range []string{"", "ring_session=live"} {
			if w := call(method, "/v1/device", cookie, registration); w.Code != 404 {
				t.Fatalf("%s with %q: %d", method, cookie, w.Code)
			}
		}
	}
	if store.get().Token != strings.Repeat("ab", 32) {
		t.Fatal("registration changed")
	}

	// Nobody can receive the alert: the old iPhone registration does not count.
	w := call("POST", "/notify/publish", "", "Test notification — alerts are working.")
	if w.Code != 409 || !strings.Contains(w.Body.String(), "No phone is set up for alerts") || strings.Contains(w.Body.String(), "Pair an iPhone") {
		t.Fatalf("%d %q", w.Code, w.Body.String())
	}

	// A listening phone gets direct and ntfy alerts, and nothing goes to Apple (send is nil).
	events, leave := app.alerts.join()
	defer leave()
	if w := call("POST", "/notify/publish", "", "Test notification — alerts are working."); w.Code != 204 {
		t.Fatal(w.Code)
	}
	n := testNtfyListener(t)
	n.client.Transport = transportFunc(func(*http.Request) (*http.Response, error) {
		return upstreamStatus(200, `{"event":"message","topic":"private-topic","title":"Doorbell","message":"Doorbell rang at camera a1b2c3d4e5f6"}`), nil
	})
	n.read(context.Background(), app)
	for _, want := range []string{"Test notification", "Doorbell rang at Front Door"} {
		if event := <-events; !strings.Contains(event, want) {
			t.Fatalf("got %s", event)
		}
	}

	// An iPhone that was registered can still remove itself.
	w = call("DELETE", "/v1/device", "ring_session=live", `{"token":"`+strings.Repeat("ab", 32)+`","environment":"production"}`)
	if w.Code != 204 || store.get().Token != "" {
		t.Fatalf("%d %q", w.Code, store.get().Token)
	}
}
