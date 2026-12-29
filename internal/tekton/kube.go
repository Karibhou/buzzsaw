package tekton

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// defaultNamespace is used when neither the options nor the kubecontext
// names a namespace.
const defaultNamespace = "default"

// The projected service account files the kubelet mounts into every pod,
// read when no kubeconfig exists and the process runs inside the cluster.
const (
	inClusterTokenFile     = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	inClusterCAFile        = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	inClusterNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
)

// restConfig is one resolved way to reach the Kubernetes API.
type restConfig struct {
	server    string
	token     string
	tls       *tls.Config // nil keeps the transport defaults
	namespace string
}

// kubeconfig is the subset of the kubeconfig file the read client needs.
// Client certificate entries are not supported: the read path carries a
// bearer token.
type kubeconfig struct {
	CurrentContext string         `yaml:"current-context"`
	Contexts       []contextEntry `yaml:"contexts"`
	Clusters       []clusterEntry `yaml:"clusters"`
	Users          []userEntry    `yaml:"users"`
}

type contextEntry struct {
	Name    string      `yaml:"name"`
	Context contextSpec `yaml:"context"`
}

type contextSpec struct {
	Cluster   string `yaml:"cluster"`
	User      string `yaml:"user"`
	Namespace string `yaml:"namespace"`
}

type clusterEntry struct {
	Name    string      `yaml:"name"`
	Cluster clusterSpec `yaml:"cluster"`
}

type clusterSpec struct {
	Server                   string `yaml:"server"`
	CertificateAuthority     string `yaml:"certificate-authority"`
	CertificateAuthorityData string `yaml:"certificate-authority-data"`
	InsecureSkipTLSVerify    bool   `yaml:"insecure-skip-tls-verify"`
}

type userEntry struct {
	Name string   `yaml:"name"`
	User userSpec `yaml:"user"`
}

type userSpec struct {
	Token     string `yaml:"token"`
	TokenFile string `yaml:"tokenFile"`
}

// loadRestConfig resolves how to reach the cluster: the kubeconfig named by
// explicitPath (or the default one when it exists), else the in-cluster
// service account config. namespace, when set, overrides whatever the
// kubeconfig's context names.
func loadRestConfig(explicitPath, namespace string) (*restConfig, error) {
	if explicitPath != "" {
		return restConfigFromKubeconfig(explicitPath, namespace)
	}
	if path, ok := defaultKubeconfigPath(); ok {
		if _, err := os.Stat(path); err == nil {
			return restConfigFromKubeconfig(path, namespace)
		}
	}
	if cfg, err := inClusterConfig(inClusterTokenFile, inClusterCAFile, inClusterNamespaceFile); err == nil {
		return cfg, nil
	}
	return nil, errors.New("no kubeconfig found: pass --kubeconfig, set KUBECONFIG, or run inside the cluster")
}

// defaultKubeconfigPath returns the kubeconfig to read when no path is
// given: the first KUBECONFIG entry, then ~/.kube/config.
func defaultKubeconfigPath() (string, bool) {
	if kc := os.Getenv("KUBECONFIG"); kc != "" {
		first, _, _ := strings.Cut(kc, string(os.PathListSeparator))
		if first != "" {
			return first, true
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false
	}
	return filepath.Join(home, ".kube", "config"), true
}

// restConfigFromKubeconfig reads path and resolves the context to use.
func restConfigFromKubeconfig(path, namespace string) (*restConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("kubeconfig %s: %w", path, err)
	}
	var kc kubeconfig
	if err := yaml.Unmarshal(b, &kc); err != nil {
		return nil, fmt.Errorf("kubeconfig %s: %w", path, err)
	}
	clusterName, userName, ns, err := kc.pick()
	if err != nil {
		return nil, fmt.Errorf("kubeconfig %s: %w", path, err)
	}
	cluster, ok := kc.cluster(clusterName)
	if !ok {
		return nil, fmt.Errorf("kubeconfig %s: cluster %q not found", path, clusterName)
	}
	tlsCfg, err := cluster.tlsConfig()
	if err != nil {
		return nil, fmt.Errorf("kubeconfig %s: cluster %q: %w", path, clusterName, err)
	}
	token, err := kc.token(userName)
	if err != nil {
		return nil, fmt.Errorf("kubeconfig %s: %w", path, err)
	}
	if namespace == "" {
		namespace = ns
	}
	if namespace == "" {
		namespace = defaultNamespace
	}
	return &restConfig{server: cluster.Cluster.Server, token: token, tls: tlsCfg, namespace: namespace}, nil
}

// pick resolves the context to use: current-context when set, else the
// first one, so a generated kubeconfig without a current-context still
// reads.
func (kc kubeconfig) pick() (cluster, user, namespace string, err error) {
	name := kc.CurrentContext
	if name == "" && len(kc.Contexts) > 0 {
		name = kc.Contexts[0].Name
	}
	for _, c := range kc.Contexts {
		if c.Name == name {
			return c.Context.Cluster, c.Context.User, c.Context.Namespace, nil
		}
	}
	if len(kc.Contexts) == 0 {
		return "", "", "", errors.New("no contexts")
	}
	return "", "", "", fmt.Errorf("context %q not found", name)
}

// cluster returns the named cluster entry.
func (kc kubeconfig) cluster(name string) (clusterEntry, bool) {
	for _, c := range kc.Clusters {
		if c.Name == name {
			return c, true
		}
	}
	return clusterEntry{}, false
}

// token returns the named user's bearer token.
func (kc kubeconfig) token(user string) (string, error) {
	for _, u := range kc.Users {
		if u.Name != user {
			continue
		}
		if u.User.Token != "" {
			return u.User.Token, nil
		}
		if u.User.TokenFile != "" {
			b, err := os.ReadFile(u.User.TokenFile)
			if err != nil {
				return "", fmt.Errorf("user %q token file: %w", user, err)
			}
			return strings.TrimSpace(string(b)), nil
		}
		return "", nil
	}
	return "", nil
}

// tlsConfig builds the client TLS config for one cluster entry: the
// certificate authority (inline data or file), or no verification when the
// entry asks to skip it.
func (c clusterEntry) tlsConfig() (*tls.Config, error) {
	if c.Cluster.InsecureSkipTLSVerify {
		return &tls.Config{InsecureSkipVerify: true}, nil
	}
	pem, err := c.caPEM()
	if err != nil || pem == nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("certificate-authority: no certificate parsed")
	}
	return &tls.Config{RootCAs: pool}, nil
}

// caPEM returns the cluster's certificate authority, inline data first.
func (c clusterEntry) caPEM() ([]byte, error) {
	if c.Cluster.CertificateAuthorityData != "" {
		b, err := base64.StdEncoding.DecodeString(c.Cluster.CertificateAuthorityData)
		if err != nil {
			return nil, fmt.Errorf("certificate-authority-data: %w", err)
		}
		return b, nil
	}
	if c.Cluster.CertificateAuthority != "" {
		b, err := os.ReadFile(c.Cluster.CertificateAuthority)
		if err != nil {
			return nil, fmt.Errorf("certificate-authority: %w", err)
		}
		return b, nil
	}
	return nil, nil
}

// inClusterConfig resolves the pod's projected service account config. The
// file paths are parameters so tests can supply their own.
func inClusterConfig(tokenFile, caFile, namespaceFile string) (*restConfig, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("no in-cluster environment")
	}
	tok, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("in-cluster token: %w", err)
	}
	cfg := &restConfig{server: "https://" + net.JoinHostPort(host, port), token: strings.TrimSpace(string(tok))}
	if pem, err := os.ReadFile(caFile); err == nil {
		pool := x509.NewCertPool()
		if pool.AppendCertsFromPEM(pem) {
			cfg.tls = &tls.Config{RootCAs: pool}
		}
	}
	if ns, err := os.ReadFile(namespaceFile); err == nil && strings.TrimSpace(string(ns)) != "" {
		cfg.namespace = strings.TrimSpace(string(ns))
	}
	if cfg.namespace == "" {
		cfg.namespace = defaultNamespace
	}
	return cfg, nil
}
