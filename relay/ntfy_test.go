package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testNtfyListener(t *testing.T) *ntfyListener {
	t.Helper()
	file := filepath.Join(t.TempDir(), "topic")
	if err := os.WriteFile(file, []byte("https://notify.example.com/private-topic\n"), 0600); err != nil {
		t.Fatal(err)
	}
	n, err := newNtfyListener(file)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestNtfyTopicFile(t *testing.T) {
	if n, err := newNtfyListener(""); n != nil || err != nil {
		t.Fatal("empty setting should disable listener")
	}
	for _, data := range []string{"http://notify.example.com/private-topic", "https://notify.example.com/private-topic?since=all", "https://user:pass@notify.example.com/private-topic", strings.Repeat("private-topic", 200)} {
		file := filepath.Join(t.TempDir(), "topic")
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		n, err := newNtfyListener(file)
		if n != nil || err == nil || strings.Contains(err.Error(), "private-topic") {
			t.Fatal("invalid configuration or exposed topic")
		}
	}
}

func TestNtfyStreamForwardsLiveAlertsToRegisteredPhone(t *testing.T) {
	n := testNtfyListener(t)
	var logs bytes.Buffer
	previousLog := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousLog) })
	stream := strings.Join([]string{
		`{"event":"open","topic":"private-topic"}`,
		`{"event":"keepalive","topic":"private-topic"}`,
		`{"event":"message","topic":"other","title":"Doorbell","message":"ignored"}`,
		`{"event":"poll_request","topic":"private-topic","title":"ignore","message":"ignore"}`,
		`{"event":"message","topic":"private-topic","title":"X","message":"` + strings.Repeat("x", 5000) + `"}`,
		`{"event":"message","topic":"private-topic","title":"Doorbell","message":"Doorbell rang at camera camera-123"}`,
	}, "\n")
	requests := 0
	n.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.Method != "GET" || r.URL.String() != "https://notify.example.com/private-topic/json" || r.Header.Get("X-Since") != "" || r.Header.Get("X-Poll") != "" {
			t.Fatal("expected live-only JSON stream")
		}
		return upstreamStatus(200, stream), nil
	})
	store, err := loadDevices(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	target := device{Token: strings.Repeat("ab", 32), Environment: "production"}
	var delivered int
	app := relay{devices: store, send: func(ctx context.Context, d device, b []byte) error {
		delivered++
		var payload struct {
			CameraID string `json:"camera_id"`
			APS      struct {
				Alert alert
				Sound string
			}
		}
		if json.Unmarshal(b, &payload) != nil || d != target || payload.CameraID != "camera-123" ||
			payload.APS.Alert != (alert{"Doorbell", "Doorbell rang at camera camera-123"}) || payload.APS.Sound != "default" {
			t.Fatal("invalid APNs payload or registration")
		}
		return errors.New("private-topic camera-123 " + target.Token)
	}}
	n.read(context.Background(), &app)
	if delivered != 0 {
		t.Fatal("forwarded before pairing")
	}
	if err := store.save(target); err != nil {
		t.Fatal(err)
	}
	n.read(context.Background(), &app)
	if delivered != 1 || requests != 2 {
		t.Fatalf("expected one alert on two connections, got %d / %d", delivered, requests)
	}
	for _, value := range []string{"private-topic", "camera-123", target.Token, "Doorbell"} {
		if strings.Contains(logs.String(), value) {
			t.Fatal("subscription details in logs")
		}
	}
	n.client.Transport = transportFunc(func(*http.Request) (*http.Response, error) {
		return upstreamStatus(200, strings.Repeat("x", 40*1024)+"\n"+stream), nil
	})
	n.read(context.Background(), &app)
	if delivered != 1 {
		t.Fatal("did not close oversized stream")
	}
}

type idleBody struct{ context.Context }

func (r idleBody) Read([]byte) (int, error) { <-r.Done(); return 0, r.Err() }
func (r idleBody) Close() error             { return nil }

func TestNtfyReconnectsWithoutFollowingRedirectOrReplaying(t *testing.T) {
	n := testNtfyListener(t)
	n.idleTimeout = 30 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	var starts []time.Time
	n.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "notify.example.com" || r.URL.RawQuery != "" {
			t.Fatal("unexpected redirect or cache request")
		}
		starts = append(starts, time.Now())
		switch len(starts) {
		case 1:
			response := upstreamStatus(302, "")
			response.Header.Set("Location", "https://redirect.invalid/other")
			return response, nil
		case 2:
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: idleBody{r.Context()}}, nil
		default:
			cancel()
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
	})
	n.run(ctx, &relay{})
	if len(starts) != 3 || starts[1].Sub(starts[0]) < time.Second || starts[2].Sub(starts[1]) < time.Second+n.idleTimeout {
		t.Fatal("expected backoff and idle reconnection")
	}
}
