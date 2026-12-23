package tunnel

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/updetalab/upnomad/internal/config"
)

func TestUIProxyInjectsTokenAndMintsOneTimeToken(t *testing.T) {
	var seenHeaders []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeaders = append(seenHeaders, r.Header.Get("X-Nomad-Token"))
		if r.Method == http.MethodPut && r.URL.Path == "/v1/acl/token/onetime" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"OneTimeToken": map[string]string{
					"OneTimeSecretID": "ott-secret-123",
				},
			})
			return
		}
		if r.URL.Path == "/v1/jobs" {
			_, _ = w.Write([]byte(`[{"ID":"web-api"}]`))
			return
		}
		_, _ = w.Write([]byte("nomad-ui-ok"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	cert := srv.Certificate()
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	if err := os.WriteFile(caPath, pemBytes, 0600); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenPath, []byte("mgmt-secret-xyz\n"), 0600); err != nil {
		t.Fatal(err)
	}

	spec := &config.ContextSpec{
		Name:      "test",
		CACert:    caPath,
		TokenFile: tokenPath,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	proxy, err := StartUIProxy(ctx, srv.URL, spec, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Close() }()

	if !strings.HasPrefix(proxy.LaunchURL, "http://127.0.0.1:") || !strings.Contains(proxy.LaunchURL, "/ui/jobs?ott=ott-secret-123") {
		t.Fatalf("unexpected LaunchURL: %q", proxy.LaunchURL)
	}

	// Verify `/` redirects to `/ui/jobs?ott=...` cleanly without TLS errors.
	noRedirectClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := noRedirectClient.Get(proxy.ListenAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/ui/jobs?ott=ott-secret-123" {
		t.Fatalf("unexpected redirect status=%d loc=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Verify proxied `/ui/jobs` & `/v1/jobs` receive the injected management token header.
	apiResp, err := http.Get(proxy.ListenAddr + "/v1/jobs")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(apiResp.Body)
	_ = apiResp.Body.Close()
	if apiResp.StatusCode != http.StatusOK || !strings.Contains(string(body), "web-api") {
		t.Fatalf("unexpected proxied /v1/jobs response: status=%d body=%q", apiResp.StatusCode, string(body))
	}

	foundInjected := false
	for _, h := range seenHeaders {
		if h == "mgmt-secret-xyz" {
			foundInjected = true
			break
		}
	}
	if !foundInjected {
		t.Fatalf("expected X-Nomad-Token header to be injected, saw: %v", seenHeaders)
	}
}

func TestBrowserOpenCommand(t *testing.T) {
	bin, args := BrowserOpenCommand("http://127.0.0.1:14646/ui/jobs", "darwin")
	if bin != "open" || len(args) != 1 || args[0] != "http://127.0.0.1:14646/ui/jobs" {
		t.Fatalf("unexpected darwin browser command: %q %v", bin, args)
	}
	bin, _ = BrowserOpenCommand("http://127.0.0.1:14646/ui/jobs", "linux")
	if bin != "xdg-open" {
		t.Fatalf("unexpected linux browser command: %q", bin)
	}
}
