package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
)

type ntfyListener struct {
	streamURL   string
	topic       string
	client      *http.Client
	idleTimeout time.Duration
}

var ntfyTopicName = regexp.MustCompile(`^[-_a-zA-Z0-9]{1,64}$`)

func newNtfyListener(filename string) (*ntfyListener, error) {
	if filename == "" {
		return nil, nil
	}
	file, err := os.Open(filename)
	if err != nil {
		return nil, errors.New("could not open ntfy topic URL file")
	}
	defer file.Close()
	const maxURL = 2048
	data, err := io.ReadAll(io.LimitReader(file, maxURL+1))
	if err != nil || len(data) > maxURL {
		return nil, errors.New("could not read ntfy topic URL file")
	}
	address, err := url.Parse(strings.TrimSpace(string(data)))
	if err != nil || address.Scheme != "https" || address.Hostname() == "" ||
		address.User != nil || address.RawQuery != "" || address.ForceQuery || address.Fragment != "" {
		return nil, errors.New("expected an HTTPS topic URL without credentials, query or fragment")
	}
	topic := path.Base(address.Path)
	if !ntfyTopicName.MatchString(topic) {
		return nil, errors.New("invalid ntfy topic name")
	}
	// A plain /json stream receives live messages. Adding since or poll requests cached messages.
	stream := address.JoinPath("json")
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = 15 * time.Second
	return &ntfyListener{
		streamURL: stream.String(), topic: topic, idleTimeout: 2 * time.Minute,
		client: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (n *ntfyListener) run(ctx context.Context, app *relay) {
	const maxDelay = time.Minute
	delay := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		n.read(ctx, app)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= n.idleTimeout {
			delay = time.Second
		}
		log.Printf("ntfy stream disconnected; retrying in %s", delay)
		wait := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			wait.Stop()
			return
		case <-wait.C:
		}
		delay = min(delay*2, maxDelay)
	}
}

func (n *ntfyListener) read(ctx context.Context, app *relay) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// ntfy emits newline-delimited keepalives. A missing keepalive can indicate a half-open socket.
	idle := time.AfterFunc(n.idleTimeout, cancel)
	defer idle.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.streamURL, nil)
	if err != nil {
		return
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	announced := false
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), 32*1024)
	for scanner.Scan() && ctx.Err() == nil {
		var event struct {
			Event string `json:"event"`
			Topic string `json:"topic"`
			Title string `json:"title"`
			Body  string `json:"message"`
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil || event.Topic != n.topic {
			continue
		}
		idle.Reset(n.idleTimeout)
		switch event.Event {
		case "open":
			if !announced {
				log.Print("ntfy stream connected")
				announced = true
			}
		case "message":
			message := alert{Title: strings.TrimSpace(event.Title), Body: strings.TrimSpace(event.Body)}
			if message.Title == "" || message.Body == "" {
				continue
			}
			payload, err := message.payload(app.names)
			if err != nil || len(payload) > 4096 {
				continue
			}
			id := newAlertID()
			app.share(message, id)
			app.google.push(message, id, app.names)
			target := app.devices.get()
			if target.Token == "" || app.appleOff {
				continue
			}
			if err := app.send(ctx, target, payload); err != nil && ctx.Err() == nil {
				log.Print("Could not forward an ntfy notification to Apple")
			}
		}
	}
}
