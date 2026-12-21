package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRingOffAlertToApple(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("24", 32)
	delivered := 0
	apple := &provider{teamID: "team", keyID: "key", bundleID: "my.ringoff", key: key}
	apple.client = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		delivered++
		if r.URL.Host != "api.push.apple.com" || r.URL.Path != "/3/device/"+token ||
			r.Header.Get("apns-topic") != "my.ringoff" || r.Header.Get("apns-push-type") != "alert" {
			t.Fatalf("incorrect APNs request to %s", r.URL)
		}
		verifyAppleSignature(t, r.Header.Get("Authorization"), key)
		var p struct {
			APS struct {
				Alert alert
				Sound string
			}
			CameraID string `json:"camera_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Fatal(err)
		}
		if p.APS.Alert.Title != "Doorbell" || p.APS.Alert.Body != "Doorbell rang at camera cam_1" ||
			p.CameraID != "cam_1" || p.APS.Sound != "default" {
			t.Fatalf("unexpected push %#v", p)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})}
	path := filepath.Join(t.TempDir(), "device.json")
	d, err := loadDevices(path)
	if err != nil {
		t.Fatal(err)
	}
	s := &relay{devices: d, pairKey: "pair", publishKey: "publish", send: apple.send}
	call := func(method, url string, headers map[string]string, body string) int {
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, r)
		return w.Code
	}
	notification := map[string]string{"Title": "Doorbell"}
	message := "Doorbell rang at camera cam_1"
	if status := call("POST", "/notify/publish", notification, message); status != 409 {
		t.Fatal(status)
	}
	registration := `{"token":"` + token + `","environment":"production"}`
	if status := call("PUT", "/v1/device", nil, registration); status != 401 {
		t.Fatal(status)
	}
	if status := call("PUT", "/v1/device", map[string]string{"Authorization": "Bearer pair"}, registration); status != 204 {
		t.Fatal(status)
	}
	s.devices, err = loadDevices(path) // Simulate a relay restart before the alert.
	if err != nil {
		t.Fatal(err)
	}
	if status := call("POST", "/notify/pair", notification, message); status != 404 {
		t.Fatal(status)
	}
	if status := call("POST", "/notify/publish", notification, message); status != 204 {
		t.Fatal(status)
	}
	if delivered != 1 {
		t.Fatalf("sent %d pushes", delivered)
	}
}

func verifyAppleSignature(t *testing.T, bearer string, key *ecdsa.PrivateKey) {
	t.Helper()
	parts := strings.Split(strings.TrimPrefix(bearer, "bearer "), ".")
	if len(parts) != 3 {
		t.Fatal("expected signed provider token")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		t.Fatal("invalid signature encoding")
	}
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(&key.PublicKey, hash[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("invalid provider signature")
	}
	claims, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Iss string
		Iat int64
	}
	if err := json.Unmarshal(claims, &c); err != nil || c.Iss != "team" || time.Since(time.Unix(c.Iat, 0)) > time.Minute {
		t.Fatal("incorrect token claims")
	}
}

func TestSandboxAndExpiredRegistration(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	apple := &provider{key: key, client: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.sandbox.push.apple.com" {
			t.Fatal(r.URL.Host)
		}
		return &http.Response{StatusCode: 410, Body: io.NopCloser(strings.NewReader(`{"reason":"Unregistered"}`))}, nil
	})}}
	payload, err := (alert{"Ring Off", "Test notification — alerts are working."}).payload(nil)
	if err != nil || bytes.Contains(payload, []byte("camera_id")) {
		t.Fatal("test alert must open without a camera ID")
	}
	err = apple.send(context.Background(), device{Token: strings.Repeat("ff", 32), Environment: "sandbox"}, payload)
	if err == nil || !strings.Contains(err.Error(), "Unregistered") {
		t.Fatal("APNs error was lost", err)
	}
}
