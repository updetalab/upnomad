package tunnel

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/nomad/api"
	"github.com/updetalab/upnomad/internal/config"
)

// UIProxy serves an authenticated local HTTP reverse proxy in front of an mTLS Nomad server.
type UIProxy struct {
	ListenAddr string
	LaunchURL  string
	Port       int
	server     *http.Server
}

// Close shuts down the local UI HTTP proxy cleanly.
func (p *UIProxy) Close() error {
	if p == nil || p.server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return p.server.Shutdown(ctx)
}

// StartUIProxy starts a localhost HTTP reverse proxy forwarding to upstreamURL using the context CA and ACL token.
func StartUIProxy(ctx context.Context, upstreamURL string, spec *config.ContextSpec, localPort int) (*UIProxy, error) {
	target, err := url.Parse(upstreamURL)
	if err != nil {
		return nil, fmt.Errorf("parse upstream URL: %w", err)
	}
	httpClient, err := NewHTTPClient(spec)
	if err != nil {
		return nil, err
	}
	token, err := spec.ResolveToken()
	if err != nil {
		return nil, err
	}
	nomadClient, err := NewNomadClient(upstreamURL, spec)
	if err != nil {
		return nil, err
	}

	port, err := PickLocalPort(14646, localPort, nil)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("listen on 127.0.0.1:%d: %w", port, err)
	}

	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = httpClient.Transport
	proxy.FlushInterval = 100 * time.Millisecond
	proxy.ErrorLog = log.New(io.Discard, "", 0)
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if ctx.Err() != nil || r.Context().Err() != nil {
			return
		}
		http.Error(w, fmt.Sprintf("Nomad UI proxy error: %v", err), http.StatusBadGateway)
	}
	origDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.Host = target.Host
		if token != "" && req.Header.Get("X-Nomad-Token") == "" {
			req.Header.Set("X-Nomad-Token", token)
		}
	}

	mintOTT := func() string {
		if token == "" {
			return ""
		}
		if ott, _, ottErr := nomadClient.ACLTokens().UpsertOneTimeToken(nil); ottErr == nil && ott != nil {
			return ott.OneTimeSecretID
		}
		return ""
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/ui" || r.URL.Path == "/ui/" {
			if ott := mintOTT(); ott != "" {
				http.Redirect(w, r, "/ui/jobs?ott="+url.QueryEscape(ott), http.StatusFound)
				return
			}
			http.Redirect(w, r, "/ui/jobs", http.StatusFound)
			return
		}
		proxy.ServeHTTP(w, r)
	})

	launchURL := fmt.Sprintf("http://127.0.0.1:%d/ui/jobs", port)
	if ott := mintOTT(); ott != "" {
		launchURL += "?ott=" + url.QueryEscape(ott)
	}

	srv := &http.Server{Handler: mux}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	go func() {
		_ = srv.Serve(ln)
	}()

	return &UIProxy{
		ListenAddr: fmt.Sprintf("http://127.0.0.1:%d", port),
		LaunchURL:  launchURL,
		Port:       port,
		server:     srv,
	}, nil
}

// VerifyOneTimeToken is unused outside tests/types; keep api package reference obvious if needed.
var _ = (*api.OneTimeToken)(nil)

// BrowserOpenCommand returns the platform command and args to launch a URL in the default browser.
func BrowserOpenCommand(targetURL, goos string) (string, []string) {
	switch strings.ToLower(goos) {
	case "darwin":
		return "open", []string{targetURL}
	default:
		return "xdg-open", []string{targetURL}
	}
}
