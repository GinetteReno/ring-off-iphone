package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"sync"
	"time"
)

// Phones without Apple's push service hold GET /v1/alerts open and get each
// alert as a Server-Sent Event. Nothing is kept for a phone that is not
// listening, and Apple delivery never waits for one that is.
type alertListeners struct {
	heartbeat time.Duration // A comment this often keeps proxies and NAT from closing a quiet stream.
	recheck   time.Duration // How often a listening phone's Ring Off session is checked again.
	mu        sync.Mutex
	joined    uint64
	listening map[chan string]uint64
}

const (
	alertBacklog = 16 // Alerts a phone may fall behind before its stream is dropped.
	maxListeners = 32 // Beyond this the oldest stream makes way; phones that changed network leave stale ones.
)

func newAlertListeners() *alertListeners {
	return &alertListeners{heartbeat: 45 * time.Second, recheck: 10 * time.Minute, listening: map[chan string]uint64{}}
}

func (l *alertListeners) join() (<-chan string, func()) {
	events := make(chan string, alertBacklog)
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.listening) >= maxListeners {
		var oldest chan string
		for c, joined := range l.listening {
			if oldest == nil || joined < l.listening[oldest] {
				oldest = c
			}
		}
		l.drop(oldest)
	}
	l.joined++
	l.listening[events] = l.joined
	return events, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.drop(events)
	}
}

// drop ends a phone's stream. The caller holds mu.
func (l *alertListeners) drop(events chan string) {
	if _, ok := l.listening[events]; ok {
		delete(l.listening, events)
		close(events)
	}
}

// broadcast offers an event to every listening phone without waiting and
// reports how many took it.
func (l *alertListeners) broadcast(event string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	taken := 0
	for events := range l.listening {
		select {
		case events <- event:
			taken++
		default:
			log.Print("Alerts: dropped a phone that fell behind")
			l.drop(events)
		}
	}
	return taken
}

// share hands an alert, worded as on the iPhone, to the phones listening on
// /v1/alerts and reports how many took it.
func (s *relay) share(a alert, id string) int {
	if s.alerts == nil {
		return 0
	}
	shown, cameraID := a.named(s.names)
	event, err := json.Marshal(struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		Body     string `json:"body"`
		CameraID string `json:"camera_id,omitempty"`
	}{id, shown.Title, shown.Body, cameraID})
	if err != nil {
		return 0
	}
	return s.alerts.broadcast(string(event))
}

func (s *relay) alertStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Alerts stream over GET", http.StatusMethodNotAllowed)
		return
	}
	authorized, err := s.sessions.authenticated(r)
	if err != nil {
		log.Printf("Alerts: could not verify the Ring Off session: %v", err)
		http.Error(w, "Could not verify Ring Off session", http.StatusServiceUnavailable)
		return
	}
	if !authorized {
		http.Error(w, "Sign in to Ring Off to receive alerts", http.StatusUnauthorized)
		return
	}
	// A phone without Apple's push service never registers, so this is where
	// the relay learns the camera names that newer alert texts carry.
	s.refreshCameraNames(r)
	// The server's write timeout suits short requests. This one lasts until
	// the phone leaves, so each write gets a deadline of its own.
	control := http.NewResponseController(w)
	send := func(text string) bool {
		_ = control.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, err := io.WriteString(w, text)
		return err == nil && control.Flush() == nil
	}
	events, leave := s.alerts.join()
	defer leave()
	started := time.Now()
	log.Print("Alerts: a phone is listening")
	defer func() {
		log.Printf("Alerts: a phone stopped listening after %s", time.Since(started).Round(time.Second))
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no") // nginx would otherwise hold events back.
	if !send(": listening\n\n") {
		return
	}
	heartbeat := time.NewTicker(s.alerts.heartbeat)
	defer heartbeat.Stop()
	recheck := time.NewTicker(s.alerts.recheck)
	defer recheck.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case event, ok := <-events:
			if !ok || !send("event: alert\ndata: "+event+"\n\n") {
				return
			}
		case <-heartbeat.C:
			if !send(": keepalive\n\n") {
				return
			}
		case <-recheck.C:
			// Ending the stream sends the phone back to sign in. An unreachable
			// Ring Off is not a reason to.
			if ok, err := s.sessions.authenticated(r); err == nil && !ok {
				return
			}
		}
	}
}
