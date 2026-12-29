package tekton

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeKubeconfig writes one kubeconfig file and returns its path.
func writeKubeconfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// selfSignedPEM generates one self-signed certificate, as a cluster CA.
func selfSignedPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-ca"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IsCA:         true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// TestRestConfigFromKubeconfig table-tests kubeconfig resolution: the
// current context's cluster, user and namespace, with the token read from
// the entry or its file, and the CA trusted from inline data or a file.
func TestRestConfigFromKubeconfig(t *testing.T) {
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caFile, selfSignedPEM(t), 0o600); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name          string
		body          string
		namespace     string
		wantServer    string
		wantToken     string
		wantNamespace string
		wantInsecure  bool
		wantCA        bool
		wantErr       string
	}{
		{
			name: "current context",
			body: `current-context: work
contexts:
  - name: work
    context: {cluster: prod, user: bot, namespace: tekton}
  - name: spare
    context: {cluster: other, user: nobody}
clusters:
  - name: prod
    cluster: {server: "https://ci.example:6443", insecure-skip-tls-verify: true}
  - name: other
    cluster: {server: "https://other.example:6443"}
users:
  - name: bot
    user: {token: sekrit}
`,
			wantServer:    "https://ci.example:6443",
			wantToken:     "sekrit",
			wantNamespace: "tekton",
			wantInsecure:  true,
		},
		{
			name: "first context when none is current",
			body: `contexts:
  - name: work
    context: {cluster: prod, user: bot, namespace: tekton}
clusters:
  - name: prod
    cluster: {server: "https://ci.example:6443"}
users:
  - name: bot
    user: {token: sekrit}
`,
			wantServer:    "https://ci.example:6443",
			wantToken:     "sekrit",
			wantNamespace: "tekton",
		},
		{
			name: "token file and CA file",
			body: `current-context: work
contexts:
  - name: work
    context: {cluster: prod, user: bot}
clusters:
  - name: prod
    cluster: {server: "https://ci.example:6443", certificate-authority: "` + caFile + `"}
users:
  - name: bot
    user: {tokenFile: "` + tokenFile + `"}
`,
			wantServer:    "https://ci.example:6443",
			wantToken:     "from-file",
			wantNamespace: "default",
			wantCA:        true,
		},
		{
			name: "namespace override",
			body: `current-context: work
contexts:
  - name: work
    context: {cluster: prod, user: bot, namespace: tekton}
clusters:
  - name: prod
    cluster: {server: "https://ci.example:6443"}
users:
  - name: bot
    user: {token: sekrit}
`,
			namespace:     "custom",
			wantServer:    "https://ci.example:6443",
			wantToken:     "sekrit",
			wantNamespace: "custom",
		},
		{
			name: "context not found",
			body: `current-context: gone
contexts:
  - name: work
    context: {cluster: prod, user: bot}
clusters:
  - name: prod
    cluster: {server: "https://ci.example:6443"}
users:
  - name: bot
    user: {token: sekrit}
`,
			wantErr: `context "gone" not found`,
		},
		{
			name: "cluster not found",
			body: `current-context: work
contexts:
  - name: work
    context: {cluster: gone, user: bot}
clusters:
  - name: prod
    cluster: {server: "https://ci.example:6443"}
users:
  - name: bot
    user: {token: sekrit}
`,
			wantErr: `cluster "gone" not found`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := restConfigFromKubeconfig(writeKubeconfig(t, tt.body), tt.namespace)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.server != tt.wantServer || cfg.token != tt.wantToken || cfg.namespace != tt.wantNamespace {
				t.Fatalf("config off: %+v", cfg)
			}
			switch {
			case tt.wantInsecure:
				if cfg.tls == nil || !cfg.tls.InsecureSkipVerify {
					t.Errorf("want insecure TLS, got %+v", cfg.tls)
				}
			case tt.wantCA:
				if cfg.tls == nil || cfg.tls.RootCAs == nil {
					t.Errorf("want a CA pool, got %+v", cfg.tls)
				}
			default:
				if cfg.tls != nil {
					t.Errorf("want default TLS, got %+v", cfg.tls)
				}
			}
		})
	}
}

// TestRestConfigFromKubeconfigCAData pins that inline certificate authority
// data is base64-decoded and trusted.
func TestRestConfigFromKubeconfigCAData(t *testing.T) {
	body := `current-context: work
contexts:
  - name: work
    context: {cluster: prod, user: bot}
clusters:
  - name: prod
    cluster: {server: "https://ci.example:6443", certificate-authority-data: "` + base64.StdEncoding.EncodeToString(selfSignedPEM(t)) + `"}
users:
  - name: bot
    user: {token: sekrit}
`
	cfg, err := restConfigFromKubeconfig(writeKubeconfig(t, body), "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.tls == nil || cfg.tls.RootCAs == nil {
		t.Fatalf("want a CA pool from inline data: %+v", cfg.tls)
	}
}

// TestRestConfigFromKubeconfigErrors pins unreadable files and unparseable
// YAML.
func TestRestConfigFromKubeconfigErrors(t *testing.T) {
	if _, err := restConfigFromKubeconfig("/nonexistent/kubeconfig", ""); err == nil || !strings.Contains(err.Error(), "kubeconfig") {
		t.Fatalf("missing file err = %v", err)
	}
	bad := writeKubeconfig(t, "{[")
	if _, err := restConfigFromKubeconfig(bad, ""); err == nil || !strings.Contains(err.Error(), "kubeconfig") {
		t.Fatalf("bad yaml err = %v", err)
	}
}

// TestInClusterConfig pins the projected service account config.
func TestInClusterConfig(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	caFile := filepath.Join(dir, "ca.crt")
	nsFile := filepath.Join(dir, "namespace")
	if err := os.WriteFile(tokenFile, []byte("sa-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caFile, selfSignedPEM(t), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nsFile, []byte("tekton\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "443")
	cfg, err := inClusterConfig(tokenFile, caFile, nsFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.server != "https://10.0.0.1:443" || cfg.token != "sa-token" || cfg.namespace != "tekton" {
		t.Fatalf("config off: %+v", cfg)
	}
	if cfg.tls == nil || cfg.tls.RootCAs == nil {
		t.Fatalf("want the cluster CA trusted: %+v", cfg.tls)
	}

	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := inClusterConfig(tokenFile, caFile, nsFile); err == nil {
		t.Fatal("want an error without the in-cluster environment")
	}
}

// TestDefaultKubeconfigPath pins the default path resolution.
func TestDefaultKubeconfigPath(t *testing.T) {
	t.Setenv("KUBECONFIG", "/first:/second")
	if got, ok := defaultKubeconfigPath(); !ok || got != "/first" {
		t.Fatalf("KUBECONFIG path = %q %v", got, ok)
	}
	t.Setenv("KUBECONFIG", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	want := filepath.Join(home, ".kube", "config")
	if got, ok := defaultKubeconfigPath(); !ok || got != want {
		t.Fatalf("home path = %q %v, want %q", got, ok, want)
	}
}

// TestLoadRestConfigFallback pins that with no kubeconfig anywhere the
// resolution names what is missing.
func TestLoadRestConfigFallback(t *testing.T) {
	t.Setenv("KUBECONFIG", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := loadRestConfig("", ""); err == nil || !strings.Contains(err.Error(), "no kubeconfig found") {
		t.Fatalf("err = %v", err)
	}
}

// TestNewServerOverride pins that an explicit server bypasses kubeconfig
// resolution entirely and the namespace defaults.
func TestNewServerOverride(t *testing.T) {
	t.Setenv("KUBECONFIG", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	ad, err := New("owner/repo", Options{Server: "http://localhost:1", Namespace: "ci"})
	if err != nil {
		t.Fatal(err)
	}
	if ad.ns != "ci" || ad.Repo() != "owner/repo" || ad.Name() != "tekton" {
		t.Fatalf("adapter off: %+v", ad)
	}
	bare, err := New("owner/repo", Options{Server: "http://localhost:1"})
	if err != nil {
		t.Fatal(err)
	}
	if bare.ns != defaultNamespace {
		t.Fatalf("default namespace = %q, want %q", bare.ns, defaultNamespace)
	}
}
