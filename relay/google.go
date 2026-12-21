package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Google push (Firebase Cloud Messaging) is optional, like Apple push. It uses
// the server owner's own Firebase project: its service-account key to send, and
// its google-services.json for the values a phone needs to register. Android
// phones with Google Play services register their Firebase installation ID (FID)
// here and get each alert as a data message; the others keep the /v1/alerts stream.
type googlePush struct {
	projectID string
	apps      map[string]androidApp // By Android package name.
	sendURL   string
	tokenURL  string
	email     string
	keyID     string
	key       *rsa.PrivateKey
	client    *http.Client
	phones    *androidPhones
	retry     time.Duration // First wait before retrying a send Google could not take.

	mu      sync.Mutex
	access  string
	renewAt time.Time

	sending sync.WaitGroup
}

// The public values a phone needs to register with the project, as the
// google-services Gradle plugin would have built them into an app.
type androidApp struct {
	ProjectID     string `json:"project_id"`
	ApplicationID string `json:"application_id"`
	APIKey        string `json:"api_key"`
	SenderID      string `json:"sender_id"`
}

// Where the two Firebase files are mounted when no environment variable names them.
var (
	defaultGoogleKey    = "/run/secrets/google-service-account.json"
	defaultGoogleConfig = "/run/secrets/google-services.json"
)

// newGooglePush reads the Firebase service-account key and google-services.json.
// With neither of them Google push is off and it returns nil. One without the
// other, or either unreadable, is a mistake and stops the relay.
func newGooglePush(keyFile, configFile string) (*googlePush, error) {
	keyNamed, configNamed := keyFile != "", configFile != ""
	if !keyNamed {
		keyFile = defaultGoogleKey
	}
	if !configNamed {
		configFile = defaultGoogleConfig
	}
	hasKey := keyNamed || exists(keyFile)
	hasConfig := configNamed || exists(configFile)
	switch {
	case !hasKey && !hasConfig:
		return nil, nil
	case !hasConfig:
		return nil, fmt.Errorf("found a Firebase service account key at %s but no google-services.json: mount it at %s or set GOOGLE_SERVICES_FILE, or remove the key to run without Google push", keyFile, defaultGoogleConfig)
	case !hasKey:
		return nil, fmt.Errorf("found google-services.json at %s but no Firebase service account key: mount it at %s or set GOOGLE_SERVICE_ACCOUNT_FILE, or remove google-services.json to run without Google push", configFile, defaultGoogleKey)
	}
	g, err := readServiceAccount(keyFile)
	if err != nil {
		return nil, err
	}
	projectID, apps, err := readGoogleServices(configFile)
	if err != nil {
		return nil, err
	}
	if projectID != g.projectID {
		return nil, fmt.Errorf("the Firebase service account key is for project %q but google-services.json is for %q: download both from the same project", g.projectID, projectID)
	}
	g.apps = apps
	g.sendURL = "https://fcm.googleapis.com/v1/projects/" + url.PathEscape(projectID) + "/messages:send"
	g.client = &http.Client{Timeout: 10 * time.Second}
	g.retry = time.Second
	return g, nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, os.ErrNotExist)
}

func readServiceAccount(path string) (*googlePush, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("could not read the Firebase service account key: %w", err)
	}
	var account struct {
		Type         string `json:"type"`
		ProjectID    string `json:"project_id"`
		PrivateKeyID string `json:"private_key_id"`
		PrivateKey   string `json:"private_key"`
		ClientEmail  string `json:"client_email"`
		TokenURI     string `json:"token_uri"`
	}
	if json.Unmarshal(data, &account) != nil || account.Type != "service_account" ||
		account.ProjectID == "" || account.ClientEmail == "" {
		return nil, errors.New("the Firebase service account key is not a service account JSON key (Project settings, Service accounts, Generate new private key)")
	}
	block, _ := pem.Decode([]byte(account.PrivateKey))
	if block == nil {
		return nil, errors.New("the Firebase service account key has no readable private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := parsed.(*rsa.PrivateKey)
	if err != nil || !ok {
		return nil, errors.New("the Firebase service account key has no RSA private key")
	}
	token, err := url.Parse(account.TokenURI)
	if err != nil || token.Scheme != "https" || token.Host == "" {
		return nil, errors.New("the Firebase service account key has no HTTPS token_uri")
	}
	return &googlePush{projectID: account.ProjectID, tokenURL: token.String(), email: account.ClientEmail, keyID: account.PrivateKeyID, key: key}, nil
}

var androidPackage = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*(\.[a-zA-Z][a-zA-Z0-9_]*)+$`)

func readGoogleServices(path string) (string, map[string]androidApp, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", nil, fmt.Errorf("could not read google-services.json: %w", err)
	}
	var config struct {
		ProjectInfo struct {
			ProjectNumber string `json:"project_number"`
			ProjectID     string `json:"project_id"`
		} `json:"project_info"`
		Client []struct {
			ClientInfo struct {
				AppID   string `json:"mobilesdk_app_id"`
				Android struct {
					PackageName string `json:"package_name"`
				} `json:"android_client_info"`
			} `json:"client_info"`
			APIKey []struct {
				CurrentKey string `json:"current_key"`
			} `json:"api_key"`
		} `json:"client"`
	}
	invalid := errors.New("google-services.json is not a Firebase Android config file (Project settings, Your apps, google-services.json)")
	if json.Unmarshal(data, &config) != nil || config.ProjectInfo.ProjectID == "" {
		return "", nil, invalid
	}
	if _, err := strconv.ParseUint(config.ProjectInfo.ProjectNumber, 10, 64); err != nil {
		return "", nil, invalid
	}
	apps := map[string]androidApp{}
	for _, client := range config.Client {
		name := client.ClientInfo.Android.PackageName
		if !androidPackage.MatchString(name) || client.ClientInfo.AppID == "" ||
			len(client.APIKey) == 0 || client.APIKey[0].CurrentKey == "" {
			continue
		}
		apps[name] = androidApp{config.ProjectInfo.ProjectID, client.ClientInfo.AppID, client.APIKey[0].CurrentKey, config.ProjectInfo.ProjectNumber}
	}
	if len(apps) == 0 {
		return "", nil, errors.New("google-services.json has no Android app: add the Ring Off app (package io.github.ginettereno.ringoff) to the Firebase project and download the file again")
	}
	return config.ProjectInfo.ProjectID, apps, nil
}

// accessToken signs a JWT with the service account's key and trades it at
// Google's token endpoint. The token is kept until shortly before it expires.
func (g *googlePush) accessToken(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if g.access != "" && now.Before(g.renewAt) {
		return g.access, nil
	}
	assertion, err := g.assertion(now)
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.client.Do(req)
	if err != nil {
		return "", errors.New("could not reach Google's token endpoint")
	}
	defer resp.Body.Close()
	var token struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		Error       string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&token)
	if resp.StatusCode != http.StatusOK || token.AccessToken == "" || token.ExpiresIn <= 0 {
		return "", fmt.Errorf("Google refused the service account (HTTP %d %s)", resp.StatusCode, token.Error)
	}
	lifetime := time.Duration(token.ExpiresIn) * time.Second
	g.access, g.renewAt = token.AccessToken, now.Add(lifetime-min(5*time.Minute, lifetime/2))
	return g.access, nil
}

func (g *googlePush) forgetAccessToken() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.access = ""
}

func (g *googlePush) assertion(now time.Time) (string, error) {
	header, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": g.keyID})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(map[string]any{
		"iss": g.email, "scope": "https://www.googleapis.com/auth/firebase.messaging",
		"aud": g.tokenURL, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	unsigned := encode(header) + "." + encode(claims)
	hash := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, g.key, crypto.SHA256, hash[:])
	if err != nil {
		return "", errors.New("could not sign for Google")
	}
	return unsigned + "." + encode(signature), nil
}

// push hands an alert to Google for every registered Android phone, in the
// background so nothing else waits for Google, and reports how many phones it
// went to.
func (g *googlePush) push(a alert, id string, names *cameraNames) int {
	if g == nil {
		return 0
	}
	phones := g.phones.list()
	shown, cameraID := a.named(names)
	data := map[string]string{"id": id, "title": shown.Title, "body": shown.Body}
	if cameraID != "" {
		data["camera_id"] = cameraID
	}
	for _, fid := range phones {
		g.sending.Add(1)
		go func() {
			defer g.sending.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			g.deliver(ctx, fid, data)
		}()
	}
	return len(phones)
}

// A doorbell alert that arrives an hour late is only noise.
const googleTTL = "3600s"

func (g *googlePush) deliver(ctx context.Context, fid string, data map[string]string) {
	body, err := json.Marshal(map[string]any{"message": map[string]any{
		"fid": fid, "data": data,
		"android": map[string]string{"priority": "high", "ttl": googleTTL},
	}})
	if err != nil {
		return
	}
	wait := g.retry
	for attempt := 1; ; attempt++ {
		result := g.send(ctx, body)
		switch {
		case result.problem == "":
			return
		case result.gone:
			if g.phones.remove(fid) == nil {
				log.Print("Google push: removed a phone Google no longer knows")
			}
			return
		case !result.retry || attempt == 3:
			log.Printf("Google push failed: %s", result.problem)
			return
		}
		wait = max(wait, result.after)
		if wait > 10*time.Second {
			log.Printf("Google push failed: %s, and Google asked to wait too long", result.problem)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait *= 2
	}
}

type sendResult struct {
	problem string        // Empty when Google took the message.
	gone    bool          // The phone's registration will never work again.
	retry   bool          // Worth another try,
	after   time.Duration // and not before this.
}

type fieldViolation struct {
	Field string `json:"field"`
}

// send makes one messages:send call.
func (g *googlePush) send(ctx context.Context, body []byte) sendResult {
	access, err := g.accessToken(ctx)
	if err != nil {
		return sendResult{problem: err.Error(), retry: true}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.sendURL, bytes.NewReader(body))
	if err != nil {
		return sendResult{problem: err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.client.Do(req)
	if err != nil {
		return sendResult{problem: "could not reach Google", retry: true}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return sendResult{}
	}
	var failure struct {
		Error struct {
			Status  string `json:"status"`
			Details []struct {
				ErrorCode  string           `json:"errorCode"`
				Violations []fieldViolation `json:"fieldViolations"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&failure)
	code := failure.Error.Status
	invalidTarget := false
	for _, detail := range failure.Error.Details {
		if detail.ErrorCode != "" {
			code = detail.ErrorCode
		}
		// INVALID_ARGUMENT also covers bad payloads; it names the target field when
		// the phone's registration is what is wrong.
		invalidTarget = invalidTarget || slices.ContainsFunc(detail.Violations, func(v fieldViolation) bool {
			return v.Field == "message.fid" || v.Field == "message.token"
		})
	}
	result := sendResult{problem: fmt.Sprintf("HTTP %d %s", resp.StatusCode, code)}
	switch {
	case code == "UNREGISTERED" || code == "SENDER_ID_MISMATCH" || invalidTarget:
		result.gone = true
	case resp.StatusCode == http.StatusUnauthorized:
		g.forgetAccessToken()
		result.retry = true
	case resp.StatusCode == http.StatusInternalServerError || resp.StatusCode == http.StatusServiceUnavailable:
		seconds, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		result.retry, result.after = true, time.Duration(seconds)*time.Second
	}
	return result
}

// The installation IDs of the Android phones registered for Google push,
// oldest first, saved beside the other relay files.
type androidPhones struct {
	path string
	mu   sync.Mutex
	ids  []string
}

// Enough for a household; beyond it the phone that registered longest ago makes way.
const maxAndroidPhones = 20

// FIDs are 22 characters of base64url; the looser rule also takes a registration
// token, which Google accepts in the same place for now.
var installationIDChars = regexp.MustCompile(`^[a-zA-Z0-9_:.-]+$`)

func validInstallationID(id string) bool {
	return len(id) >= 20 && len(id) <= 4096 && installationIDChars.MatchString(id)
}

// A missing or unreadable file only means phones register again when their app next opens.
func loadAndroidPhones(path string) *androidPhones {
	p := &androidPhones{path: path}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return p
	}
	var saved []string
	if err != nil || json.Unmarshal(data, &saved) != nil {
		log.Print("Ignoring unreadable saved Android phones")
		return p
	}
	for _, id := range saved {
		if validInstallationID(id) && !slices.Contains(p.ids, id) {
			p.ids = append(p.ids, id)
		}
	}
	return p
}

func (p *androidPhones) list() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.ids)
}

func (p *androidPhones) add(id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	next := append(slices.DeleteFunc(slices.Clone(p.ids), func(known string) bool { return known == id }), id)
	if len(next) > maxAndroidPhones {
		next = next[len(next)-maxAndroidPhones:]
	}
	return p.save(next)
}

func (p *androidPhones) remove(id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !slices.Contains(p.ids, id) {
		return errors.New("not registered")
	}
	return p.save(slices.DeleteFunc(slices.Clone(p.ids), func(known string) bool { return known == id }))
}

// save writes next and adopts it. The caller holds mu.
func (p *androidPhones) save(next []string) error {
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := writeAtomically(p.path, ".android-*", data); err != nil {
		return err
	}
	p.ids = next
	return nil
}

// androidPush serves GET /v1/push/android, the values a phone needs to register
// with the Firebase project, and PUT and DELETE, which add and remove its FID.
func (s *relay) androidPush(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// The app reads 404 as "no Google push here" and keeps the /v1/alerts stream.
	if s.google == nil {
		http.Error(w, "Google push is off on this relay", http.StatusNotFound)
		return
	}
	authorized, err := s.sessions.authenticated(r)
	if err != nil {
		log.Printf("Google push: could not verify the Ring Off session: %v", err)
		http.Error(w, "Could not verify Ring Off session", http.StatusServiceUnavailable)
		return
	}
	if !authorized {
		http.Error(w, "Sign in to Ring Off to receive alerts", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		app, ok := s.google.apps[r.URL.Query().Get("package")]
		if !ok {
			http.Error(w, "This relay's Firebase project has no Android app with that package name", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(app)
		return
	}
	var phone struct {
		FID string `json:"fid"`
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
	if err != nil || json.Unmarshal(data, &phone) != nil || !validInstallationID(phone.FID) {
		http.Error(w, "Invalid push registration", http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodDelete {
		_ = s.google.phones.remove(phone.FID)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := s.google.phones.add(phone.FID); err != nil {
		log.Print("Could not save an Android push registration")
		http.Error(w, "Could not save registration", http.StatusInternalServerError)
		return
	}
	s.refreshCameraNames(r)
	w.WriteHeader(http.StatusNoContent)
}

// newAlertID names one alert, so a phone that gets it both from the stream and
// from Google while it switches between them shows it once.
func newAlertID() string {
	var id [8]byte
	_, _ = rand.Read(id[:])
	return fmt.Sprintf("%x", id)
}
