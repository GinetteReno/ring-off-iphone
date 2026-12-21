package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
)

type device struct {
	Token       string `json:"token"`
	Environment string `json:"environment"`
}

func (d device) valid() bool {
	token, err := hex.DecodeString(d.Token)
	return err == nil && len(token) >= 16 && len(token) <= 256 &&
		(d.Environment == "sandbox" || d.Environment == "production")
}

// One paired phone, persisted across restarts. Renaming swaps old and new registrations atomically.
type devices struct {
	path    string
	mu      sync.RWMutex
	current device
}

func loadDevices(path string) (*devices, error) {
	d := &devices{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return d, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &d.current); err != nil || !d.current.valid() {
		return nil, errors.New("invalid saved registration")
	}
	return d, nil
}

func (d *devices) save(next device) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if next == d.current {
		return nil
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := writeAtomically(d.path, ".registration-*", data); err != nil {
		return err
	}
	d.current = next
	return nil
}

// writeAtomically replaces path with a private file holding data.
func writeAtomically(path, pattern string, data []byte) error {
	temp, err := os.CreateTemp(filepath.Dir(path), pattern)
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, writeErr := temp.Write(data)
	closeErr := temp.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(temp.Name(), path)
}

func (d *devices) get() device {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.current
}

func (d *devices) remove(match device) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if match != d.current {
		return nil
	}
	if err := os.Remove(d.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	d.current = device{}
	return nil
}

// The camera names the app shows, keyed by lower-case Ring device ID. Kept
// beside the registration so alerts stay named across restarts.
type cameraNames struct {
	path string
	mu   sync.RWMutex
	byID map[string]string
}

var cameraID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,80}$`)

// A missing or unreadable file only means alerts show IDs until the phone registers again.
func loadCameraNames(path string) *cameraNames {
	c := &cameraNames{path: path, byID: map[string]string{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c
	}
	var saved map[string]string
	if err != nil || json.Unmarshal(data, &saved) != nil {
		log.Print("Ignoring unreadable saved camera names")
		return c
	}
	c.byID = cleanCameraNames(saved)
	return c
}

func cleanCameraNames(names map[string]string) map[string]string {
	clean := map[string]string{}
	for id, name := range names {
		if name = cleanCameraName(name); cameraID.MatchString(id) && name != "" {
			clean[strings.ToLower(id)] = name
		}
	}
	return clean
}

func cleanCameraName(name string) string {
	name = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		switch {
		case unicode.Is(unicode.Cc, r):
			return ' '
		case unicode.Is(unicode.Cf, r): // Includes bidirectional overrides.
			return -1
		}
		return r
	}, name)), " ")
	if runes := []rune(name); len(runes) > 64 {
		name = strings.TrimSpace(string(runes[:64]))
	}
	return name
}

func (c *cameraNames) name(id string) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	name, ok := c.byID[strings.ToLower(id)]
	return name, ok
}

// id finds the camera with a name. A name two cameras share finds neither.
func (c *cameraNames) id(name string) (string, bool) {
	if c == nil {
		return "", false
	}
	name = cleanCameraName(name)
	c.mu.RLock()
	defer c.mu.RUnlock()
	found := ""
	for id, known := range c.byID {
		if known == name {
			if found != "" {
				return "", false
			}
			found = id
		}
	}
	return found, found != ""
}

func (c *cameraNames) replace(next map[string]string) error {
	next = cleanCameraNames(next)
	c.mu.Lock()
	defer c.mu.Unlock()
	if maps.Equal(next, c.byID) {
		return nil
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := writeAtomically(c.path, ".names-*", data); err != nil {
		return err
	}
	c.byID = next
	return nil
}

// Where the Apple key is mounted when APNS_KEY_FILE is not set.
var defaultAppleKey = "/run/secrets/apns.p8"

// newProvider reads the Apple push settings. With none of them and no key at the
// default path, Apple push is off and it returns nil. Some but not all of them is
// a mistake, so it names what is missing rather than turning iPhone alerts off.
func newProvider(teamID, keyID, bundleID, keyFile string) (*provider, error) {
	var missing []string
	for _, setting := range []struct{ name, value string }{
		{"APNS_TEAM_ID", teamID}, {"APNS_KEY_ID", keyID}, {"APNS_BUNDLE_ID", bundleID},
	} {
		if setting.value == "" {
			missing = append(missing, setting.name)
		}
	}
	named := keyFile != ""
	if !named {
		keyFile = defaultAppleKey
	}
	switch {
	case len(missing) == 3 && named:
		return nil, errors.New("APNS_KEY_FILE is set: also set APNS_TEAM_ID, APNS_KEY_ID and APNS_BUNDLE_ID, or unset it to run without iPhone notifications")
	case len(missing) == 3:
		if _, err := os.Stat(keyFile); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("found an APNs key at %s: set APNS_TEAM_ID, APNS_KEY_ID and APNS_BUNDLE_ID, or remove the key to run without iPhone notifications", keyFile)
	case len(missing) > 0:
		return nil, fmt.Errorf("set %s too, or none of the APNs settings to run without iPhone notifications", strings.Join(missing, " and "))
	}
	p := &provider{teamID: teamID, keyID: keyID, bundleID: bundleID, client: &http.Client{Timeout: 6 * time.Second}}
	data, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("could not read APNs signing key: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("invalid APNs PEM key")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("invalid APNs PKCS#8 key")
	}
	var ok bool
	if p.key, ok = key.(*ecdsa.PrivateKey); !ok || p.key.Curve != elliptic.P256() {
		return nil, errors.New("expected an APNs P-256 key")
	}
	return p, nil
}

type provider struct {
	teamID, keyID, bundleID string
	key                     *ecdsa.PrivateKey
	client                  *http.Client
	mu                      sync.Mutex
	cachedJWT               string
	signedAt                time.Time
}

func (p *provider) bearer(now time.Time) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cachedJWT != "" && !now.Before(p.signedAt) && now.Sub(p.signedAt) < 45*time.Minute {
		return p.cachedJWT, nil
	}
	header, err := json.Marshal(map[string]string{"alg": "ES256", "kid": p.keyID})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(map[string]any{"iss": p.teamID, "iat": now.Unix()})
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	unsigned := encode(header) + "." + encode(claims)
	hash := sha256.Sum256([]byte(unsigned))
	r, s, err := ecdsa.Sign(rand.Reader, p.key, hash[:])
	if err != nil {
		return "", err
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	p.cachedJWT = unsigned + "." + encode(signature)
	p.signedAt = now
	return p.cachedJWT, nil
}

type alert struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// Ring Off's alert texts by title. Group 1 is the device: the camera's name
// from Ring Off releases that name cameras, or its ID in one of the forms below.
var alertPlaces = map[string]*regexp.Regexp{
	"Doorbell":        regexp.MustCompile(`^Doorbell rang at (.+)$`),
	"Person Detected": regexp.MustCompile(`^Person detected at (.+)$`),
	"Motion Detected": regexp.MustCompile(`^Motion detected at (.+)$`),
	"Low Battery":     regexp.MustCompile(`^Battery at [0-9.]+% on (.+)$`),
	"Device Offline":  regexp.MustCompile(`^Connection lost to (.+)$`),
}

var (
	unnamedDevice = regexp.MustCompile(`^(?:camera|chime|device) ([a-zA-Z0-9_-]+)$`)
	// Older low battery alerts give the ID alone. Ring's IDs are hex or UUIDs,
	// so a single word without a digit is a name the relay has not learned.
	bareDeviceID = regexp.MustCompile(`^[a-zA-Z0-9_-]*[0-9][a-zA-Z0-9_-]*$`)
)

// named returns the alert as a person reads it, with a known name in place of
// an ID, and the ID of the camera it is about. The app opens that camera, so an
// ID from the text keeps its case, and a name that no camera or several
// cameras have gives no ID.
func (a alert) named(names *cameraNames) (alert, string) {
	pattern := alertPlaces[a.Title]
	if pattern == nil {
		return a, ""
	}
	m := pattern.FindStringSubmatchIndex(a.Body)
	if m == nil {
		return a, ""
	}
	place := a.Body[m[2]:m[3]]
	if id, ok := names.id(place); ok {
		return a, id
	}
	var id string
	if found := unnamedDevice.FindStringSubmatch(place); found != nil {
		id = found[1]
	} else if a.Title == "Low Battery" && bareDeviceID.MatchString(place) {
		id = place
	} else {
		return a, ""
	}
	if name, ok := names.name(id); ok {
		a.Body = a.Body[:m[2]] + name + a.Body[m[3]:]
	}
	return a, id
}

func (a alert) payload(names *cameraNames) ([]byte, error) {
	shown, id := a.named(names)
	payload := map[string]any{"aps": map[string]any{"alert": shown, "sound": "default"}}
	if id != "" {
		payload["camera_id"] = id
	}
	return json.Marshal(payload)
}

func (p *provider) send(ctx context.Context, target device, payload []byte) error {
	jwt, err := p.bearer(time.Now())
	if err != nil {
		return errors.New("could not sign push")
	}
	host := "https://api.push.apple.com"
	if target.Environment == "sandbox" {
		host = "https://api.sandbox.push.apple.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"/3/device/"+target.Token, bytes.NewReader(payload))
	if err != nil {
		return errors.New("invalid push request")
	}
	req.Header.Set("authorization", "bearer "+jwt)
	req.Header.Set("apns-topic", p.bundleID)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("apns-priority", "10")
	req.Header.Set("apns-expiration", fmt.Sprint(time.Now().Add(2*time.Minute).Unix()))
	req.Header.Set("content-type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return errors.New("could not reach Apple push service")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	var result struct{ Reason string }
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&result)
	return fmt.Errorf("Apple returned %d %s", resp.StatusCode, result.Reason)
}

type relay struct {
	devices             *devices
	names               *cameraNames
	pairKey, publishKey string
	sessions            *ringSessions
	intercomSockets     *intercomSockets
	alerts              *alertListeners
	// Without Apple push iPhones cannot register, and alerts reach only the
	// phones listening on /v1/alerts.
	appleOff bool
	send     func(context.Context, device, []byte) error
	google   *googlePush // Nil without Google push.
}

func (s *relay) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("HEAD /v1/device", s.registration)
	mux.HandleFunc("PUT /v1/device", s.registration)
	mux.HandleFunc("DELETE /v1/device", s.registration)
	mux.HandleFunc("POST /notify/{key}", s.publish)
	if s.intercomSockets != nil {
		mux.HandleFunc("GET /v1/intercom/{id}", s.intercom)
	}
	if s.alerts != nil {
		mux.HandleFunc("GET /v1/alerts", s.alertStream)
	}
	mux.HandleFunc("GET /v1/push/android", s.androidPush)
	mux.HandleFunc("PUT /v1/push/android", s.androidPush)
	mux.HandleFunc("DELETE /v1/push/android", s.androidPush)
	return mux
}

func (s *relay) registration(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// An iPhone could register here but never hear anything. The app reads 404
	// as "not available on this server". Removing an old registration still works.
	if s.appleOff && r.Method != http.MethodDelete {
		http.Error(w, "iPhone notifications are off on this relay", http.StatusNotFound)
		return
	}
	legacyPair := r.Method == http.MethodPut && s.pairKey != "" &&
		subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.pairKey)) == 1
	if !legacyPair {
		ok, err := s.sessions.authenticated(r)
		if err != nil {
			http.Error(w, "Could not verify Ring Off session", http.StatusServiceUnavailable)
			return
		}
		if !ok {
			http.Error(w, "Sign in to Ring Off to manage notifications", http.StatusUnauthorized)
			return
		}
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var d device
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2048))
	if err != nil || json.Unmarshal(data, &d) != nil || !d.valid() {
		http.Error(w, "Invalid device registration", http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodDelete {
		err = s.devices.remove(d)
	} else {
		err = s.devices.save(d)
	}
	if err != nil {
		log.Print("Could not update device registration")
		http.Error(w, "Could not update registration", http.StatusInternalServerError)
		return
	}
	if r.Method == http.MethodPut {
		s.refreshCameraNames(r)
	}
	w.WriteHeader(http.StatusNoContent)
}

// The app registers each time it opens, so a renamed camera follows on the next
// visit. Any failure keeps the saved names and never fails the registration.
func (s *relay) refreshCameraNames(r *http.Request) {
	if s.names == nil || s.sessions == nil {
		return
	}
	found, err := s.sessions.cameraNames(r)
	if err != nil {
		log.Print("Could not refresh camera names from Ring Off")
		return
	}
	if len(found) == 0 {
		return
	}
	if err := s.names.replace(found); err != nil {
		log.Print("Could not save camera names")
	}
}

func (s *relay) publish(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.PathValue("key")), []byte(s.publishKey)) != 1 {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil {
		http.Error(w, "Alert body too large", http.StatusRequestEntityTooLarge)
		return
	}
	title := strings.TrimSpace(r.Header.Get("Title"))
	message := strings.TrimSpace(string(body))
	if title == "" || message == "" {
		http.Error(w, "Missing alert title or body", http.StatusBadRequest)
		return
	}
	a := alert{Title: title, Body: message}
	payload, err := a.payload(s.names)
	if err != nil || len(payload) > 4096 {
		http.Error(w, "Alert too large", http.StatusRequestEntityTooLarge)
		return
	}
	id := newAlertID()
	listening := s.share(a, id) + s.google.push(a, id, s.names)
	d := s.devices.get()
	if d.Token == "" || s.appleOff {
		if listening > 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// Ring Off shows this to whoever sent a test notification.
		http.Error(w, "No phone is set up for alerts. Turn on notifications in Ring Off on an iPhone, or Alerts in Ring Off on an Android phone.", http.StatusConflict)
		return
	}
	if err := s.send(r.Context(), d, payload); err != nil {
		log.Printf("Notification failed: %v", err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func run() error {
	listener, err := newNtfyListener(os.Getenv("NTFY_TOPIC_URL_FILE"))
	if err != nil {
		return err
	}
	pairKey, publishKey := os.Getenv("PAIRING_KEY"), os.Getenv("PUBLISH_KEY")
	sockets, err := newIntercomSockets(os.Getenv("INTERCOM_SOCKET_DIR"))
	if err != nil {
		return err
	}
	sessions, err := newRingSessions(os.Getenv("RINGOFF_STATUS_URL"))
	if err != nil {
		return err
	}
	if sessions == nil && pairKey == "" {
		return errors.New("set RINGOFF_STATUS_URL or a legacy PAIRING_KEY")
	}
	// Use URL-safe keys: a slash or an accidental /message path changes Ring Off's wire format.
	validKey := regexp.MustCompile(`^[a-zA-Z0-9_-]{32,128}$`)
	if (pairKey != "" && !validKey.MatchString(pairKey)) || !validKey.MatchString(publishKey) ||
		pairKey == publishKey || strings.HasPrefix(publishKey, "message") {
		return errors.New("use a URL-safe random PUBLISH_KEY (32–128 characters, hex recommended) and a distinct valid PAIRING_KEY if enabled")
	}
	p, err := newProvider(os.Getenv("APNS_TEAM_ID"), os.Getenv("APNS_KEY_ID"), os.Getenv("APNS_BUNDLE_ID"), os.Getenv("APNS_KEY_FILE"))
	if err != nil {
		return err
	}
	google, err := newGooglePush(os.Getenv("GOOGLE_SERVICE_ACCOUNT_FILE"), os.Getenv("GOOGLE_SERVICES_FILE"))
	if err != nil {
		return err
	}
	dir := os.Getenv("DATA_DIR")
	if dir == "" {
		dir = "/data"
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	store, err := loadDevices(filepath.Join(dir, "device.json"))
	if err != nil {
		return err
	}
	names := loadCameraNames(filepath.Join(dir, "names.json"))
	app := relay{devices: store, names: names, pairKey: pairKey, publishKey: publishKey, sessions: sessions, intercomSockets: sockets, alerts: newAlertListeners()}
	if google != nil {
		google.phones = loadAndroidPhones(filepath.Join(dir, "android.json"))
		app.google = google
		log.Printf("Google push is on (%d Android phones registered)", len(google.phones.list()))
	}
	if p != nil {
		app.send = p.send
	} else {
		app.appleOff = true
		log.Print("Apple push is off (no APNs settings): iPhones cannot register, alerts go to phones listening on /v1/alerts")
		// Most likely the Apple settings were left out of a redeploy.
		if store.get().Token != "" {
			log.Print("An iPhone is registered but gets no notifications until the APNs settings are back")
		}
	}
	address := os.Getenv("LISTEN_ADDR")
	if address == "" {
		address = ":8787"
	}
	server := http.Server{Addr: address, Handler: app.routes(), ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 8192}
	if listener != nil {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go listener.run(ctx, &app)
	}
	log.Print("Ring Off push relay ready")
	return server.ListenAndServe()
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
