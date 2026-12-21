package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type ringSessions struct {
	statusURL  string
	camerasURL string // The app's camera list; empty when it can't be derived.
	client     *http.Client
}

func newRingSessions(address string) (*ringSessions, error) {
	if address == "" {
		return nil, nil // Pairing-key-only deployments.
	}
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path == "" {
		return nil, errors.New("RINGOFF_STATUS_URL must be an absolute HTTP(S) URL to Ring Off's app status endpoint")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // This call goes directly to the configured Ring Off service.
	var camerasURL string
	if base, ok := strings.CutSuffix(u.Path, "/api/app/status"); ok {
		cameras := *u
		cameras.Path, cameras.RawPath = base+"/api/cameras", ""
		camerasURL = cameras.String()
	}
	return &ringSessions{
		statusURL:  u.String(),
		camerasURL: camerasURL,
		client: &http.Client{
			Transport:     transport,
			Timeout:       4 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (s *ringSessions) authenticated(incoming *http.Request) (bool, error) {
	cookies := incoming.CookiesNamed("ring_session")
	if s == nil || len(cookies) != 1 || cookies[0].Value == "" {
		return false, nil
	}
	req, err := http.NewRequestWithContext(incoming.Context(), http.MethodGet, s.statusURL, nil)
	if err != nil {
		return false, err
	}
	req.AddCookie(&http.Cookie{Name: "ring_session", Value: cookies[0].Value})
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-store")
	resp, err := s.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, errors.New("unexpected Ring Off status response")
	}
	const maxStatusBytes = 4096
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxStatusBytes+1))
	if err != nil || len(data) > maxStatusBytes {
		return false, errors.New("could not read Ring Off status response")
	}
	var status struct {
		Required      bool `json:"auth_required"`
		Authenticated bool `json:"authenticated"`
	}
	if err := json.Unmarshal(data, &status); err != nil {
		return false, err
	}
	// Passwordless Ring Off reports authenticated=true for everyone.
	return status.Required && status.Authenticated, nil
}

// cameraNames asks Ring Off for the camera list the app shows, as the phone,
// with the session cookie of the registration request. The cookie is not kept.
func (s *ringSessions) cameraNames(incoming *http.Request) (map[string]string, error) {
	if s == nil || s.camerasURL == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(incoming.Context(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.camerasURL, nil)
	if err != nil {
		return nil, err
	}
	if cookies := incoming.CookiesNamed("ring_session"); len(cookies) == 1 && cookies[0].Value != "" {
		req.AddCookie(&http.Cookie{Name: "ring_session", Value: cookies[0].Value})
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-store")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, errors.New("could not reach Ring Off's camera list")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("unexpected Ring Off camera list response")
	}
	const maxCameraBytes = 64 * 1024
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCameraBytes+1))
	if err != nil || len(data) > maxCameraBytes {
		return nil, errors.New("could not read Ring Off's camera list")
	}
	var cameras []struct {
		DeviceID *string `json:"device_id"`
		Name     string  `json:"name"`
	}
	if err := json.Unmarshal(data, &cameras); err != nil {
		return nil, errors.New("invalid Ring Off camera list")
	}
	names := map[string]string{}
	for _, camera := range cameras {
		if camera.DeviceID != nil {
			names[*camera.DeviceID] = camera.Name
		}
	}
	return cleanCameraNames(names), nil
}
