// Package restclient is the small JSON-over-HTTP client the Forgejo, Gitea and
// GitLab adapters share: auth header, dry-run guard and typed API errors.
package restclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	httpTimeout = 30 * time.Second
	maxErrBody  = 300
)

// ErrDryRun is returned for a write attempted on a dry-run client.
var ErrDryRun = errors.New("forge: dry run, write refused")

// APIError is a non-2xx response.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string { return fmt.Sprintf("forge: HTTP %d: %s", e.Status, e.Body) }

func newAPIError(status int, body []byte) *APIError {
	return &APIError{Status: status, Body: strings.TrimSpace(string(body[:min(len(body), maxErrBody)]))}
}

// Status returns the HTTP status carried by err, or 0.
func Status(err error) int {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

// Client calls one API root.
type Client struct {
	BaseURL    string
	HeaderName string // for example Authorization or PRIVATE-TOKEN
	HeaderVal  string
	DryRun     bool
	HTTP       *http.Client
}

// Do sends one request under BaseURL and decodes a JSON response into out.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) (int, error) {
	if c.DryRun && method != http.MethodGet {
		return 0, ErrDryRun
	}
	var rd io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	if c.HeaderVal != "" {
		req.Header.Set(c.HeaderName, c.HeaderVal)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: httpTimeout}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return resp.StatusCode, newAPIError(resp.StatusCode, body)
	}
	if out != nil && len(body) > 0 {
		if err := json.Unmarshal(body, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}
