package main

import (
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
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Made-up values in the shape of a Firebase project's files.
const (
	testProject = "ringoff-example"
	testPackage = "io.github.ginettereno.ringoff"
	testAppID   = "1:123456789012:android:0123456789abcdef"
	testAPIKey  = "AIzaSyMadeUpKeyForTests000000000000000"
)

var testRSAKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
})

func serviceAccountJSON(t *testing.T, project string) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(testRSAKey())
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]string{
		"type": "service_account", "project_id": project, "private_key_id": "0123456789abcdef0123456789abcdef01234567",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email": "ringoff-relay@" + project + ".iam.gserviceaccount.com", "client_id": "100000000000000000000",
		"auth_uri": "https://accounts.google.com/o/oauth2/auth", "token_uri": "https://oauth2.googleapis.com/token",
	})
	return data
}

func googleServicesJSON(project string, packages ...string) []byte {
	clients := []any{}
	for _, name := range packages {
		clients = append(clients, map[string]any{
			"client_info":  map[string]any{"mobilesdk_app_id": testAppID, "android_client_info": map[string]string{"package_name": name}},
			"oauth_client": []any{}, "api_key": []any{map[string]string{"current_key": testAPIKey}},
			"services": map[string]any{"appinvite_service": map[string]any{"other_platform_oauth_client": []any{}}},
		})
	}
	data, _ := json.Marshal(map[string]any{
		"project_info": map[string]string{"project_number": "123456789012", "project_id": project, "storage_bucket": project + ".firebasestorage.app"},
		"client":       clients, "configuration_version": "1",
	})
	return data
}

func writeFile(t *testing.T, path string, data []byte) string {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// googleStandIn answers for oauth2.googleapis.com and fcm.googleapis.com.
type googleStandIn struct {
	t         *testing.T
	mu        sync.Mutex
	exchanges int
	sent      []map[string]any
	answer    func(fid string, attempt int) (int, string, http.Header)
	attempts  map[string]int
	hold      chan struct{} // When set, sends wait for it to close.
}

func (g *googleStandIn) RoundTrip(r *http.Request) (*http.Response, error) {
	reply := func(code int, body string, header http.Header) *http.Response {
		if header == nil {
			header = http.Header{}
		}
		return &http.Response{StatusCode: code, Header: header, Body: io.NopCloser(strings.NewReader(body))}
	}
	switch r.URL.String() {
	case "https://oauth2.googleapis.com/token":
		data, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(data))
		if r.Method != "POST" || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
			form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
			g.t.Errorf("bad token request %s %v", r.Method, form)
		}
		verifyGoogleJWT(g.t, form.Get("assertion"))
		g.mu.Lock()
		g.exchanges++
		n := g.exchanges
		g.mu.Unlock()
		return reply(200, fmt.Sprintf(`{"access_token":"ya29.made-up-%d","expires_in":3599,"token_type":"Bearer"}`, n), nil), nil
	case "https://fcm.googleapis.com/v1/projects/" + testProject + "/messages:send":
		if g.hold != nil {
			<-g.hold
		}
		var body struct {
			Message map[string]any `json:"message"`
		}
		if r.Method != "POST" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ya29.made-up-") ||
			json.NewDecoder(r.Body).Decode(&body) != nil {
			g.t.Errorf("bad send request")
		}
		fid, _ := body.Message["fid"].(string)
		g.mu.Lock()
		g.sent = append(g.sent, body.Message)
		if g.attempts == nil {
			g.attempts = map[string]int{}
		}
		g.attempts[fid]++
		attempt := g.attempts[fid]
		g.mu.Unlock()
		if g.answer != nil {
			code, text, header := g.answer(fid, attempt)
			return reply(code, text, header), nil
		}
		return reply(200, `{"name":"projects/`+testProject+`/messages/0:1"}`, nil), nil
	}
	g.t.Errorf("unexpected request to %s", r.URL)
	return nil, errors.New("unexpected")
}

func verifyGoogleJWT(t *testing.T, jwt string) {
	t.Helper()
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatal("expected a signed JWT")
	}
	decode := func(i int) []byte {
		data, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	var header map[string]string
	var claims struct {
		Iss, Scope, Aud string
		Iat, Exp        int64
	}
	if json.Unmarshal(decode(0), &header) != nil || json.Unmarshal(decode(1), &claims) != nil {
		t.Fatal("unreadable JWT")
	}
	if header["alg"] != "RS256" || header["typ"] != "JWT" || header["kid"] != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("header %v", header)
	}
	if claims.Iss != "ringoff-relay@"+testProject+".iam.gserviceaccount.com" ||
		claims.Scope != "https://www.googleapis.com/auth/firebase.messaging" ||
		claims.Aud != "https://oauth2.googleapis.com/token" || claims.Exp-claims.Iat != 3600 ||
		time.Since(time.Unix(claims.Iat, 0)) > time.Minute {
		t.Fatalf("claims %+v", claims)
	}
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&testRSAKey().PublicKey, crypto.SHA256, hash[:], decode(2)) != nil {
		t.Fatal("JWT not signed with the service account key")
	}
}

func testGooglePush(t *testing.T, dir string) (*googlePush, *googleStandIn) {
	t.Helper()
	g, err := newGooglePush(writeFile(t, filepath.Join(dir, "key.json"), serviceAccountJSON(t, testProject)),
		writeFile(t, filepath.Join(dir, "google-services.json"), googleServicesJSON(testProject, testPackage)))
	if err != nil || g == nil {
		t.Fatal("could not load the made-up project", err)
	}
	standIn := &googleStandIn{t: t}
	g.client.Transport = standIn
	g.retry = time.Millisecond
	g.phones = loadAndroidPhones(filepath.Join(dir, "android.json"))
	return g, standIn
}

// A made-up Firebase installation ID: 22 characters of base64url.
func phoneID(n int) string {
	return fmt.Sprintf("cMadeUpFid%012d", n)
}

func TestGoogleSettingsAreAllOrNothing(t *testing.T) {
	dir := t.TempDir()
	key := writeFile(t, filepath.Join(dir, "key.json"), serviceAccountJSON(t, testProject))
	config := writeFile(t, filepath.Join(dir, "google-services.json"), googleServicesJSON(testProject, "com.example.other", testPackage))
	previousKey, previousConfig := defaultGoogleKey, defaultGoogleConfig
	t.Cleanup(func() { defaultGoogleKey, defaultGoogleConfig = previousKey, previousConfig })
	defaultGoogleKey, defaultGoogleConfig = filepath.Join(dir, "missing-key.json"), filepath.Join(dir, "missing-config.json")

	if g, err := newGooglePush("", ""); g != nil || err != nil {
		t.Fatalf("no files should leave Google push off, got %v %v", g, err)
	}
	g, err := newGooglePush(key, config)
	if err != nil || g.projectID != testProject || g.sendURL != "https://fcm.googleapis.com/v1/projects/ringoff-example/messages:send" ||
		g.apps[testPackage] != (androidApp{testProject, testAppID, testAPIKey, "123456789012"}) || len(g.apps) != 2 {
		t.Fatalf("got %+v %v", g, err)
	}
	for _, test := range []struct {
		name, key, config, wants string
	}{
		{"key only", key, "", "no google-services.json"},
		{"config only", "", config, "no Firebase service account key"},
		{"key file missing", filepath.Join(dir, "typo.json"), config, "could not read the Firebase service account key"},
		{"config file missing", key, filepath.Join(dir, "typo.json"), "could not read google-services.json"},
		{"key swapped for config", config, config, "not a service account JSON key"},
		{"config swapped for key", key, key, "not a Firebase Android config file"},
		{"other project", writeFile(t, filepath.Join(dir, "other.json"), serviceAccountJSON(t, "another-example")), config,
			`the Firebase service account key is for project "another-example" but google-services.json is for "ringoff-example"`},
		{"no Android app", key, writeFile(t, filepath.Join(dir, "web.json"), googleServicesJSON(testProject)), "has no Android app"},
		{"not JSON", writeFile(t, filepath.Join(dir, "broken.json"), []byte("{")), config, "not a service account JSON key"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if g, err := newGooglePush(test.key, test.config); g != nil || err == nil || !strings.Contains(err.Error(), test.wants) {
				t.Fatalf("got %v %v, wanted an error about %q", g, err, test.wants)
			}
		})
	}
	// Files mounted at the default paths count, and half a pair is refused.
	defaultGoogleKey = key
	if _, err := newGooglePush("", ""); err == nil || !strings.Contains(err.Error(), "found a Firebase service account key at "+key) {
		t.Fatal(err)
	}
	defaultGoogleConfig = config
	if g, err := newGooglePush("", ""); g == nil || err != nil {
		t.Fatal(err)
	}
}

func TestGooglePushSendsSignedDataMessages(t *testing.T) {
	g, google := testGooglePush(t, t.TempDir())
	for _, n := range []int{1, 2} {
		if err := g.phones.add(phoneID(n)); err != nil {
			t.Fatal(err)
		}
	}
	names := savedNames(t, map[string]string{"a1b2c3d4e5f6": "Front Door"})
	if n := g.push(alert{"Doorbell", "Doorbell rang at camera a1b2c3d4e5f6"}, "0123456789abcdef", names); n != 2 {
		t.Fatal(n)
	}
	g.sending.Wait()
	if google.exchanges != 1 || len(google.sent) != 2 {
		t.Fatalf("%d token exchanges, %d messages", google.exchanges, len(google.sent))
	}
	ids := []string{}
	for _, message := range google.sent {
		ids = append(ids, message["fid"].(string))
		data, _ := json.Marshal(message["data"])
		android, _ := json.Marshal(message["android"])
		if string(data) != `{"body":"Doorbell rang at Front Door","camera_id":"a1b2c3d4e5f6","id":"0123456789abcdef","title":"Doorbell"}` ||
			string(android) != `{"priority":"high","ttl":"3600s"}` || len(message) != 3 {
			t.Fatalf("message %v", message)
		}
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{phoneID(1), phoneID(2)}) {
		t.Fatal(ids)
	}
	// The access token is kept, then renewed when it is due.
	g.push(alert{"Ring Off", "Test notification — alerts are working."}, "1", names)
	g.sending.Wait()
	if google.exchanges != 1 || len(google.sent) != 4 {
		t.Fatalf("%d token exchanges, %d messages", google.exchanges, len(google.sent))
	}
	if _, ok := google.sent[3]["data"].(map[string]any)["camera_id"]; ok {
		t.Fatal("test alert must not name a camera")
	}
	if g.renewAt.Before(time.Now().Add(50*time.Minute)) || g.renewAt.After(time.Now().Add(55*time.Minute)) {
		t.Fatalf("renews at %v", g.renewAt)
	}
	g.renewAt = time.Now().Add(-time.Second)
	g.push(alert{"Motion Detected", "Motion detected at Front Door"}, "2", names)
	g.sending.Wait()
	if google.exchanges != 2 || len(google.sent) != 6 {
		t.Fatalf("%d token exchanges, %d messages", google.exchanges, len(google.sent))
	}
}

func TestGooglePushDropsPhonesGoogleRefuses(t *testing.T) {
	dir := t.TempDir()
	g, google := testGooglePush(t, dir)
	failure := func(code int, status, detail string) string {
		return fmt.Sprintf(`{"error":{"code":%d,"message":"made up","status":%q,"details":[%s]}}`, code, status, detail)
	}
	fcmError := func(code string) string {
		return `{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"` + code + `"}`
	}
	badTarget := `{"@type":"type.googleapis.com/google.rpc.BadRequest","fieldViolations":[{"field":"message.fid","description":"Invalid installation ID"}]}`
	answers := map[string]func(int) (int, string, http.Header){
		phoneID(1): func(int) (int, string, http.Header) {
			return 404, failure(404, "NOT_FOUND", fcmError("UNREGISTERED")), nil
		},
		phoneID(2): func(int) (int, string, http.Header) {
			return 400, failure(400, "INVALID_ARGUMENT", fcmError("INVALID_ARGUMENT")+","+badTarget), nil
		},
		phoneID(3): func(int) (int, string, http.Header) {
			return 403, failure(403, "PERMISSION_DENIED", fcmError("SENDER_ID_MISMATCH")), nil
		},
		// A payload problem is not the phone's fault.
		phoneID(4): func(int) (int, string, http.Header) {
			return 400, failure(400, "INVALID_ARGUMENT", fcmError("INVALID_ARGUMENT")), nil
		},
		phoneID(5): func(attempt int) (int, string, http.Header) {
			if attempt == 1 {
				return 503, failure(503, "UNAVAILABLE", fcmError("UNAVAILABLE")), http.Header{"Retry-After": {"0"}}
			}
			return 200, "{}", nil
		},
		phoneID(6): func(int) (int, string, http.Header) { return 500, failure(500, "INTERNAL", fcmError("INTERNAL")), nil },
		phoneID(7): func(attempt int) (int, string, http.Header) {
			if attempt == 1 {
				return 401, failure(401, "UNAUTHENTICATED", ""), nil
			}
			return 200, "{}", nil
		},
		phoneID(8): func(int) (int, string, http.Header) {
			return 503, failure(503, "UNAVAILABLE", fcmError("UNAVAILABLE")), http.Header{"Retry-After": {"60"}}
		},
	}
	google.answer = func(fid string, attempt int) (int, string, http.Header) { return answers[fid](attempt) }
	for n := 1; n <= 8; n++ {
		if err := g.phones.add(phoneID(n)); err != nil {
			t.Fatal(err)
		}
	}
	g.push(alert{"Doorbell", "Doorbell rang at Front Door"}, "1", nil)
	g.sending.Wait()
	kept := []string{phoneID(4), phoneID(5), phoneID(6), phoneID(7), phoneID(8)}
	if !slices.Equal(g.phones.list(), kept) || !slices.Equal(loadAndroidPhones(filepath.Join(dir, "android.json")).list(), kept) {
		t.Fatalf("kept %v", g.phones.list())
	}
	for n, want := range map[int]int{1: 1, 2: 1, 3: 1, 4: 1, 5: 2, 6: 3, 7: 2, 8: 1} {
		if google.attempts[phoneID(n)] != want {
			t.Fatalf("phone %d: %d attempts, wanted %d", n, google.attempts[phoneID(n)], want)
		}
	}
	// The 401 threw the access token away and fetched another.
	if google.exchanges != 2 {
		t.Fatalf("%d token exchanges", google.exchanges)
	}
}

func TestGoogleNeverHoldsUpAppleOrTheStream(t *testing.T) {
	app := alertsTestRelay(t, func() (string, error) { return `{"auth_required":true,"authenticated":true}`, nil })
	g, google := testGooglePush(t, t.TempDir())
	app.google = g
	if err := g.phones.add(phoneID(1)); err != nil {
		t.Fatal(err)
	}
	if err := app.devices.save(device{Token: strings.Repeat("ab", 32), Environment: "production"}); err != nil {
		t.Fatal(err)
	}
	pushed := 0
	appleFails := false
	app.send = func(context.Context, device, []byte) error {
		pushed++
		if appleFails {
			return errors.New("Apple returned 500")
		}
		return nil
	}
	events, leave := app.alerts.join()
	defer leave()
	publish := func() int {
		r := httptest.NewRequest("POST", "/notify/publish", strings.NewReader("Doorbell rang at camera a1b2c3d4e5f6"))
		r.Header.Set("Title", "Doorbell")
		w := httptest.NewRecorder()
		app.routes().ServeHTTP(w, r)
		return w.Code
	}
	// Google hangs: Apple and the stream are not kept waiting.
	google.hold = make(chan struct{})
	start := time.Now()
	if code := publish(); code != 204 || pushed != 1 || time.Since(start) > time.Second {
		t.Fatalf("status %d, Apple pushes %d, after %s", code, pushed, time.Since(start))
	}
	var streamed struct {
		ID string `json:"id"`
	}
	if json.Unmarshal([]byte(<-events), &streamed) != nil || len(streamed.ID) != 16 {
		t.Fatal("stream event without an id")
	}
	close(google.hold)
	g.sending.Wait()
	if len(google.sent) != 1 || google.sent[0]["data"].(map[string]any)["id"] != streamed.ID {
		t.Fatalf("Google got %v; the stream had id %s", google.sent, streamed.ID)
	}
	// Google refuses everything, and then Apple fails: each failure stays its own.
	google.hold = nil
	google.answer = func(string, int) (int, string, http.Header) { return 500, "{}", nil }
	if code := publish(); code != 204 || pushed != 2 {
		t.Fatal(code)
	}
	<-events
	appleFails = true
	if code := publish(); code != 502 || pushed != 3 {
		t.Fatal(code)
	}
	<-events
	g.sending.Wait()
	if len(google.sent) != 7 {
		t.Fatalf("Google got %d messages", len(google.sent))
	}
}

func TestAndroidPushRoutes(t *testing.T) {
	session := `{"auth_required":true,"authenticated":true}`
	app := alertsTestRelay(t, func() (string, error) { return session, nil })
	call := func(method, target, cookie, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		if cookie != "" {
			r.Header.Set("Cookie", cookie)
		}
		r.Header.Set("Title", "Ring Off")
		w := httptest.NewRecorder()
		app.routes().ServeHTTP(w, r)
		return w
	}
	register := func(n int) string { return `{"fid":"` + phoneID(n) + `"}` }
	config := "/v1/push/android?package=" + testPackage

	// Without Google push the app hears 404 and keeps the stream.
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		if w := call(method, config, "", register(1)); w.Code != 404 {
			t.Fatalf("%s: %d", method, w.Code)
		}
	}
	dir := t.TempDir()
	g, _ := testGooglePush(t, dir)
	app.google = g
	if w := call("GET", config, "", ""); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := call("PUT", config, "", register(1)); w.Code != 401 || len(g.phones.list()) != 0 {
		t.Fatal(w.Code)
	}
	w := call("GET", config, "ring_session=live", "")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" ||
		w.Body.String() != `{"project_id":"ringoff-example","application_id":"1:123456789012:android:0123456789abcdef","api_key":"AIzaSyMadeUpKeyForTests000000000000000","sender_id":"123456789012"}`+"\n" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	for _, other := range []string{"/v1/push/android", "/v1/push/android?package=com.example.other"} {
		if w := call("GET", other, "ring_session=live", ""); w.Code != 404 {
			t.Fatalf("%s: %d", other, w.Code)
		}
	}
	for _, bad := range []string{"", "{}", `{"fid":"short"}`, `{"fid":"has spaces in it, which IDs never do"}`, `{"token":"` + phoneID(1) + `"}`} {
		if w := call("PUT", config, "ring_session=live", bad); w.Code != 400 {
			t.Fatalf("%q: %d", bad, w.Code)
		}
	}

	// Nobody to receive an alert, then one Android phone registered for Google push.
	if w := call("POST", "/notify/publish", "", "Test notification — alerts are working."); w.Code != 409 {
		t.Fatal(w.Code)
	}
	if w := call("PUT", "/v1/push/android", "ring_session=live", register(1)); w.Code != 204 {
		t.Fatal(w.Code)
	}
	info, err := os.Stat(filepath.Join(dir, "android.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("phones not saved privately", err)
	}
	if name, _ := app.names.name("a1b2c3d4e5f6"); name != "Front Door" {
		t.Fatal("registration did not learn camera names")
	}
	if w := call("POST", "/notify/publish", "", "Test notification — alerts are working."); w.Code != 204 {
		t.Fatal(w.Code)
	}
	g.sending.Wait()
	if w := call("DELETE", "/v1/push/android", "ring_session=live", register(1)); w.Code != 204 || len(g.phones.list()) != 0 {
		t.Fatal(w.Code)
	}
	if w := call("DELETE", "/v1/push/android", "ring_session=live", register(1)); w.Code != 204 {
		t.Fatal("removing twice should be fine")
	}
	if w := call("POST", "/notify/publish", "", "Test notification — alerts are working."); w.Code != 409 {
		t.Fatal(w.Code)
	}
	session = `{"auth_required":true,"authenticated":false}`
	if w := call("DELETE", "/v1/push/android", "ring_session=live", register(1)); w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestAndroidPhonesSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "android.json")
	phones := loadAndroidPhones(path)
	for n := 1; n <= maxAndroidPhones+2; n++ {
		if err := phones.add(phoneID(n)); err != nil {
			t.Fatal(err)
		}
	}
	// Registering again moves a phone to the back of the queue.
	if err := phones.add(phoneID(3)); err != nil {
		t.Fatal(err)
	}
	want := append([]string{}, phoneID(4))
	for n := 5; n <= maxAndroidPhones+2; n++ {
		want = append(want, phoneID(n))
	}
	want = append(want, phoneID(3))
	if got := loadAndroidPhones(path).list(); !slices.Equal(got, want) || !slices.Equal(phones.list(), want) {
		t.Fatalf("got %v", got)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := loadAndroidPhones(path).list(); len(got) != 0 {
		t.Fatal("unreadable file should start empty")
	}
}

func TestNtfyAlertsReachGooglePush(t *testing.T) {
	store, err := loadDevices(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	g, google := testGooglePush(t, t.TempDir())
	if err := g.phones.add(phoneID(1)); err != nil {
		t.Fatal(err)
	}
	app := relay{devices: store, google: g, appleOff: true}
	n := testNtfyListener(t)
	n.client.Transport = transportFunc(func(*http.Request) (*http.Response, error) {
		return upstreamStatus(200, `{"event":"message","topic":"private-topic","title":"Doorbell","message":"Doorbell rang at camera a1b2c3d4e5f6"}`), nil
	})
	n.read(context.Background(), &app)
	g.sending.Wait()
	if len(google.sent) != 1 || google.sent[0]["data"].(map[string]any)["camera_id"] != "a1b2c3d4e5f6" {
		t.Fatalf("Google got %v", google.sent)
	}
}
