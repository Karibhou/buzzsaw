package citrigger

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	tektonTimeout   = 15 * time.Second
	hubSignatureHdr = "X-Hub-Signature-256"
	buzzsawEventHdr = "X-Buzzsaw-Event"
	// TektonEvent is the value of the X-Buzzsaw-Event header, for CEL filters.
	TektonEvent = "queue-build"
)

// Tekton starts a PipelineRun by POSTing to a Tekton Triggers EventListener.
// The body is flat JSON a TriggerBinding can read with $(body.sha), $(body.ref),
// $(body.base), $(body.prs_csv) and $(body.repo). The body is signed with
// HMAC-SHA256 in both X-Hub-Signature-256 (so the stock github interceptor can
// verify it with the same secret) and X-Buzzsaw-Signature-256. Token, when set,
// is sent as a bearer token for an authenticating ingress.
//
// Tekton Pipelines as Code needs no trigger: it starts on push to the temporary
// branch, so use Noop. See docs/ci-triggers.md.
type Tekton struct {
	URL    string // EventListener address
	Repo   string // sent as $(body.repo), for example owner/name
	Secret []byte
	Token  string
	Client *http.Client
}

type tektonBody struct {
	Target
	PRsCSV string `json:"prs_csv"`
	Repo   string `json:"repo,omitempty"`
}

func (k Tekton) Trigger(ctx context.Context, t Target) error {
	if k.URL == "" {
		return errors.New("citrigger: Tekton needs the EventListener URL")
	}
	nums := make([]string, len(t.PRs))
	for i, n := range t.PRs {
		nums[i] = strconv.Itoa(n)
	}
	if t.PRs == nil {
		t.PRs = []int{}
	}
	body, err := json.Marshal(tektonBody{Target: t, PRsCSV: strings.Join(nums, ","), Repo: k.Repo})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, k.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(buzzsawEventHdr, TektonEvent)
	if len(k.Secret) > 0 {
		m := hmac.New(sha256.New, k.Secret)
		m.Write(body)
		sig := "sha256=" + hex.EncodeToString(m.Sum(nil))
		req.Header.Set(hubSignatureHdr, sig)
		req.Header.Set(signatureHeader, sig)
	}
	if k.Token != "" {
		req.Header.Set("Authorization", "Bearer "+k.Token)
	}
	c := k.Client
	if c == nil {
		c = &http.Client{Timeout: tektonTimeout}
	}
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("citrigger: tekton event listener: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("citrigger: tekton event listener returned %s", resp.Status)
	}
	return nil
}
