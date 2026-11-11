// Package notify sends operator alerts to ntfy. Alerts never block the
// lifecycle: they are sent from a goroutine and a failure is only logged.
package notify

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Ntfy posts to one topic URL.
type Ntfy struct {
	URL    string
	Client *http.Client
	Log    *slog.Logger
}

// New builds an ntfy notifier for topicURL (https://ntfy.../topic).
func New(topicURL string, log *slog.Logger) *Ntfy {
	return &Ntfy{URL: topicURL, Client: &http.Client{Timeout: 10 * time.Second}, Log: log}
}

// Alert sends title and message in the background.
func (n *Ntfy) Alert(_ context.Context, title, message string) {
	go func() {
		req, err := http.NewRequest(http.MethodPost, n.URL, strings.NewReader(message))
		if err != nil {
			n.Log.Error("ntfy request", "err", err)
			return
		}
		req.Header.Set("Title", title)
		req.Header.Set("Tags", "ontzi")
		resp, err := n.Client.Do(req)
		if err != nil {
			n.Log.Warn("ntfy unreachable", "title", title, "err", err)
			return
		}
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			n.Log.Warn("ntfy refused alert", "title", title, "status", resp.StatusCode)
		}
	}()
}
