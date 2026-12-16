package citrigger_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
)

func TestWebhookSignsAndPostsTarget(t *testing.T) {
	secret := []byte("s3cret")
	var got citrigger.Target
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		m := hmac.New(sha256.New, secret)
		m.Write(b)
		if r.Header.Get("X-Buzzsaw-Signature-256") != "sha256="+hex.EncodeToString(m.Sum(nil)) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.Unmarshal(b, &got)
	}))
	defer srv.Close()
	err := citrigger.Webhook{URL: srv.URL, Secret: secret}.Trigger(context.Background(), citrigger.Target{Ref: "r", SHA: "abc", PRs: []int{7}})
	if err != nil || got.SHA != "abc" || got.PRs[0] != 7 {
		t.Fatalf("err=%v got=%+v", err, got)
	}
	if err := (citrigger.Webhook{URL: srv.URL, Secret: []byte("wrong")}).Trigger(context.Background(), citrigger.Target{}); err == nil {
		t.Fatal("a rejected webhook must surface as an error")
	}
}
