package ghapp_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ghapp"
)

func TestTokenIsCachedThenRefreshedBeforeExpiry(t *testing.T) {
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
	var mints atomic.Int32
	var scope map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || strings.Count(r.Header.Get("Authorization"), ".") != 2 {
			t.Errorf("want an app JWT")
		}
		switch {
		case r.URL.Path == "/repos/o/r/installation":
			_, _ = w.Write([]byte(`{"id":7}`))
		case r.URL.Path == "/app/installations/7/access_tokens":
			_ = json.NewDecoder(r.Body).Decode(&scope)
			n := mints.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "t" + string(rune('0'+n)), "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	now := time.Now()
	s, err := ghapp.New(ghapp.Config{AppID: 1, Repo: "o/r", Key: pemKey, BaseURL: srv.URL,
		Permissions: map[string]string{"contents": "write"}, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a, _ := s.Token(ctx)
	b, _ := s.Token(ctx)
	if a != b || mints.Load() != 1 {
		t.Fatalf("second call must reuse the token: %q %q mints=%d", a, b, mints.Load())
	}
	if repos, _ := scope["repositories"].([]any); len(repos) != 1 || repos[0] != "r" {
		t.Fatalf("token must be scoped to the repository: %v", scope)
	}
	now = now.Add(55 * time.Minute)
	if c, _ := s.Token(ctx); c == a || mints.Load() != 2 {
		t.Fatalf("a token near expiry must be renewed: %q mints=%d", c, mints.Load())
	}
}
