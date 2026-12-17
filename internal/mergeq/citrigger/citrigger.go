// Package citrigger abstracts how CI is told to build a temporary ref. Most CI
// systems start on push to the temp branch (GitHub Actions, GitLab CI, Forgejo
// Actions, Tekton Pipelines as Code), so Noop is the default. Webhook covers
// systems that need an explicit call (Tekton EventListener, Jenkins, custom).
package citrigger

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Target identifies what to build.
type Target struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Base string `json:"base"`
	PRs  []int  `json:"prs"`
}

// Trigger starts CI for a target.
type Trigger interface {
	Trigger(ctx context.Context, t Target) error
}

// Noop relies on push-triggered CI.
type Noop struct{}

func (Noop) Trigger(context.Context, Target) error { return nil }

const (
	signatureHeader = "X-Buzzsaw-Signature-256"
	webhookTimeout  = 15 * time.Second
)

// Webhook POSTs the target as JSON, signed with HMAC-SHA256 when Secret is set.
type Webhook struct {
	URL    string
	Secret []byte
	Client *http.Client
}

func (w Webhook) Trigger(ctx context.Context, t Target) error {
	if t.PRs == nil {
		t.PRs = []int{}
	}
	body, err := json.Marshal(t)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if len(w.Secret) > 0 {
		m := hmac.New(sha256.New, w.Secret)
		m.Write(body)
		req.Header.Set(signatureHeader, "sha256="+hex.EncodeToString(m.Sum(nil)))
	}
	c := w.Client
	if c == nil {
		c = &http.Client{Timeout: webhookTimeout}
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("citrigger: webhook returned %s", resp.Status)
	}
	return nil
}
