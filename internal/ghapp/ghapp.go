// Package ghapp mints GitHub App installation tokens from the App's private
// key and refreshes them before they expire, so a long-running process can use
// the App's own rate-limit budget instead of a human token.
package ghapp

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
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultBaseURL = "https://api.github.com"
	jwtLifetime    = 9 * time.Minute
	jwtSkew        = time.Minute
	// refreshBefore renews a token this long before it expires.
	refreshBefore = 10 * time.Minute
	httpTimeout   = 30 * time.Second
	maxBody       = 300
)

// Config identifies the App and the narrowest token it should mint.
type Config struct {
	AppID          int64
	InstallationID int64  // 0: discover from Repo
	Repo           string // owner/name; the token is scoped to this repository
	// Permissions narrows the token, for example {"contents":"write"}. Nil keeps the installation's.
	Permissions map[string]string
	BaseURL     string
	Key         []byte // PEM, PKCS1 or PKCS8
	HTTPClient  *http.Client
	Now         func() time.Time
}

// Source returns a valid installation token, minting a new one when needed.
type Source struct {
	c       Config
	key     *rsa.PrivateKey
	mu      sync.Mutex
	token   string
	expires time.Time
}

// New parses the key.
func New(c Config) (*Source, error) {
	if c.AppID == 0 {
		return nil, errors.New("ghapp: app id is required")
	}
	if c.Repo == "" || !strings.Contains(c.Repo, "/") {
		return nil, errors.New("ghapp: repo must be OWNER/REPO")
	}
	key, err := parseKey(c.Key)
	if err != nil {
		return nil, err
	}
	if c.BaseURL == "" {
		c.BaseURL = defaultBaseURL
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if c.HTTPClient == nil {
		c.HTTPClient = &http.Client{Timeout: httpTimeout}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return &Source{c: c, key: key}, nil
}

func parseKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	blk, _ := pem.Decode(pemBytes)
	if blk == nil {
		return nil, errors.New("ghapp: key is not PEM")
	}
	if k, err := x509.ParsePKCS1PrivateKey(blk.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, errors.New("ghapp: unsupported private key")
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("ghapp: key is not RSA")
	}
	return rk, nil
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (s *Source) appJWT() (string, error) {
	now := s.c.Now()
	hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	pl, _ := json.Marshal(map[string]any{"iat": now.Add(-jwtSkew).Unix(), "exp": now.Add(jwtLifetime).Unix(), "iss": s.c.AppID})
	msg := b64(hdr) + "." + b64(pl)
	sum := sha256.Sum256([]byte(msg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return msg + "." + b64(sig), nil
}

func (s *Source) call(ctx context.Context, jwt, method, path string, in, out any) error {
	var rd io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.c.BaseURL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := s.c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("ghapp: %s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(body[:min(len(body), maxBody)])))
	}
	return json.Unmarshal(body, out)
}

// Token returns a token valid for at least refreshBefore, minting one if needed.
func (s *Source) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && s.c.Now().Add(refreshBefore).Before(s.expires) {
		return s.token, nil
	}
	jwt, err := s.appJWT()
	if err != nil {
		return "", err
	}
	if s.c.InstallationID == 0 {
		var inst struct {
			ID int64 `json:"id"`
		}
		if err := s.call(ctx, jwt, http.MethodGet, "/repos/"+s.c.Repo+"/installation", nil, &inst); err != nil {
			return "", err
		}
		s.c.InstallationID = inst.ID
	}
	req := map[string]any{"repositories": []string{s.c.Repo[strings.Index(s.c.Repo, "/")+1:]}}
	if s.c.Permissions != nil {
		req["permissions"] = s.c.Permissions
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := s.call(ctx, jwt, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", s.c.InstallationID), req, &out); err != nil {
		return "", err
	}
	if out.Token == "" {
		return "", errors.New("ghapp: empty installation token")
	}
	s.token, s.expires = out.Token, out.ExpiresAt
	return s.token, nil
}
