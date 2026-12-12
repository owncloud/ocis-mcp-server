package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/owncloud/ocis-mcp-server/internal/auth"
)

const (
	testIssuer = "https://idp.example.test/realms/ocis"
	testScope  = "ocis:mcp"
	validToken = "valid-token"
	lowScope   = "low-scope-token"
	secretVal  = "dummy-secret"
)

// stubVerifier accepts two fixed tokens and rejects everything else.
func stubVerifier(_ context.Context, token string, _ *http.Request) (*sdkauth.TokenInfo, error) {
	switch token {
	case validToken:
		return &sdkauth.TokenInfo{Scopes: []string{testScope}, Expiration: time.Now().Add(time.Hour)}, nil
	case lowScope:
		return &sdkauth.TokenInfo{Scopes: []string{"other"}, Expiration: time.Now().Add(time.Hour)}, nil
	}
	return nil, sdkauth.ErrInvalidToken
}

func oidcAuth(publicURL string) HTTPAuth {
	return HTTPAuth{
		Mode:        AuthModeOIDC,
		Secret:      secretVal, // must be ignored in oidc mode
		PublicURL:   publicURL,
		Resource:    publicURL + "/mcp",
		Issuer:      testIssuer,
		MetadataURL: publicURL + metadataPath,
		Scopes:      []string{testScope},
		Verifier:    stubVerifier,
	}
}

// startOIDC serves an oidc-mode handler whose public URL is the test server's own origin.
func startOIDC(t *testing.T) (base string, fake *fakeOCIS) {
	t.Helper()
	s, fake := newTestServer(t, "")
	srv := httptest.NewUnstartedServer(nil)
	base = "http://" + srv.Listener.Addr().String()
	h, err := NewHTTPHandler(s, oidcAuth(base))
	if err != nil {
		t.Fatalf("NewHTTPHandler: %v", err)
	}
	srv.Config.Handler = h
	srv.Start()
	t.Cleanup(srv.Close)
	return base, fake
}

const callBody = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ocis_get_version","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`

func TestHTTPOIDC(t *testing.T) {
	tests := []struct {
		name     string
		auth     string
		query    string
		want     int
		wantHits int
		wantChal bool
		// wantErrCode is the RFC 6750 error= code the challenge must carry. A
		// request without a bearer token gets no error code (RFC 6750 §3.1);
		// a rejected bearer token gets invalid_token (go-sdk v1.9.0), a token
		// without the scope gets insufficient_scope.
		wantErrCode string
	}{
		{"no header", "", "", http.StatusUnauthorized, 0, true, ""},
		{"valid token", "Bearer " + validToken, "", http.StatusOK, 1, false, ""},
		{"wrong scope", "Bearer " + lowScope, "", http.StatusForbidden, 0, true, `error="insufficient_scope"`},
		{"access_token query only", "", "?access_token=" + validToken, http.StatusUnauthorized, 0, true, ""},
		{"lowercase bearer", "bearer " + validToken, "", http.StatusOK, 1, false, ""},
		{"configured secret as bearer", "Bearer " + secretVal, "", http.StatusUnauthorized, 0, true, `error="invalid_token"`},
		{"unknown token", "Bearer nope", "", http.StatusUnauthorized, 0, true, `error="invalid_token"`},
		{"basic scheme", "Basic " + validToken, "", http.StatusUnauthorized, 0, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, fake := startOIDC(t)
			h := headers2026("tools/call", "ocis_get_version")
			if tt.auth != "" {
				h["Authorization"] = tt.auth
			}
			status, hdr, rpc := rawPost(t, base+"/mcp"+tt.query, h, callBody)
			if status != tt.want {
				t.Fatalf("status = %d, want %d", status, tt.want)
			}
			if tt.want == http.StatusOK {
				rpcResult(t, rpc)
			}
			if n := fake.Hits(); n != tt.wantHits {
				t.Errorf("fake oCIS saw %d requests, want %d", n, tt.wantHits)
			}
			chal := hdr.Get("WWW-Authenticate")
			if tt.wantChal {
				for _, part := range []string{`resource_metadata="` + base + metadataPath + `"`, `scope="` + testScope + `"`} {
					if !strings.Contains(chal, part) {
						t.Errorf("WWW-Authenticate = %q, want to contain %q", chal, part)
					}
				}
				// go-sdk v1.9.0 adds the RFC 6750 error code when a bearer token
				// was present but rejected, or the scope is missing.
				if tt.wantErrCode == "" {
					if strings.Contains(chal, "error=") {
						t.Errorf("WWW-Authenticate = %q, want no error= code", chal)
					}
				} else if !strings.Contains(chal, tt.wantErrCode) {
					t.Errorf("WWW-Authenticate = %q, want to contain %q", chal, tt.wantErrCode)
				}
			} else if chal != "" {
				t.Errorf("unexpected WWW-Authenticate %q", chal)
			}
		})
	}
}

// TestHTTPOIDCTrustedOriginIsNotAuthentication pins that the CSRF exemption for the
// public origin does not stand in for a token.
func TestHTTPOIDCTrustedOriginIsNotAuthentication(t *testing.T) {
	base, fake := startOIDC(t)
	for _, origin := range []string{base, "https://evil.example"} {
		h := headers2026("tools/call", "ocis_get_version")
		h["Origin"] = origin
		status, _, _ := rawPost(t, base+"/mcp", h, callBody)
		want := http.StatusUnauthorized
		if origin != base {
			want = http.StatusForbidden
		}
		if status != want {
			t.Errorf("Origin %q without token: status = %d, want %d", origin, status, want)
		}
	}
	if n := fake.Hits(); n != 0 {
		t.Errorf("fake oCIS saw %d requests, want 0", n)
	}
}

// TestHTTPOIDCRoutingVariantsNeedAuth pins that path variants of /mcp never serve a
// request without a token, whether or not the client follows redirects.
func TestHTTPOIDCRoutingVariantsNeedAuth(t *testing.T) {
	noFollow := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	clients := []struct {
		name   string
		client *http.Client
	}{{"follow", httpClient}, {"no-follow", noFollow}}
	for _, path := range []string{"/mcp/", "//mcp", "/mcp//", "/MCP", "/./mcp"} {
		for _, c := range clients {
			t.Run(c.name+" "+path, func(t *testing.T) {
				base, fake := startOIDC(t)
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, base+path, strings.NewReader(callBody))
				if err != nil {
					t.Fatal(err)
				}
				for k, v := range headers2026("tools/call", "ocis_get_version") {
					req.Header.Set(k, v)
				}
				resp, err := c.client.Do(req)
				if err != nil {
					t.Fatalf("%s request failed", req.Method)
				}
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					t.Errorf("POST %s without token returned 200", path)
				}
				if n := fake.Hits(); n != 0 {
					t.Errorf("fake oCIS saw %d requests, want 0", n)
				}
			})
		}
	}
}

// TestRawPostFailureHidesURL pins the test helper's rule that a transport failure
// never prints the request URL, which can carry a dummy access_token value.
func TestRawPostFailureHidesURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	root := srv.URL
	target := root + "/mcp?access_token=" + validToken
	srv.Close() // connection refused
	_, _, _, err := doRawPost(context.Background(), target, nil, callBody)
	if err == nil {
		t.Fatal("request to a closed server succeeded")
	}
	if strings.Contains(err.Error(), "access_token") || strings.Contains(err.Error(), validToken) || strings.Contains(err.Error(), root) {
		t.Fatal("failure message exposes the request URL")
	}
}

func TestHTTPOIDCNoTokenNeverReachesBackend(t *testing.T) {
	base, fake := startOIDC(t)
	for _, m := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		req, err := http.NewRequestWithContext(context.Background(), m, base+"/mcp", strings.NewReader(callBody))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s without token: status = %d, want 401", m, resp.StatusCode)
		}
	}
	if n := fake.Hits(); n != 0 {
		t.Errorf("fake oCIS saw %d requests, want 0", n)
	}
}

func TestProtectedResourceMetadata(t *testing.T) {
	base, _ := startOIDC(t)
	resp, err := httpClient.Get(base + metadataPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Errorf("security headers missing: %v", resp.Header)
	}
	var md struct {
		Resource               string   `json:"resource"`
		AuthorizationServers   []string `json:"authorization_servers"`
		ScopesSupported        []string `json:"scopes_supported"`
		BearerMethodsSupported []string `json:"bearer_methods_supported"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&md); err != nil {
		t.Fatal(err)
	}
	if md.Resource != base+"/mcp" {
		t.Errorf("resource = %q, want %q", md.Resource, base+"/mcp")
	}
	if len(md.AuthorizationServers) != 1 || md.AuthorizationServers[0] != testIssuer {
		t.Errorf("authorization_servers = %v", md.AuthorizationServers)
	}
	if len(md.ScopesSupported) != 1 || md.ScopesSupported[0] != testScope {
		t.Errorf("scopes_supported = %v", md.ScopesSupported)
	}
	if len(md.BearerMethodsSupported) != 1 || md.BearerMethodsSupported[0] != "header" {
		t.Errorf("bearer_methods_supported = %v", md.BearerMethodsSupported)
	}
	// The challenge URL is the URL just served.
	_, hdr, _ := rawPost(t, base+"/mcp", nil, callBody)
	if !strings.Contains(hdr.Get("WWW-Authenticate"), `resource_metadata="`+base+metadataPath+`"`) {
		t.Errorf("challenge %q does not point at the served metadata URL", hdr.Get("WWW-Authenticate"))
	}

	// A CORS preflight must reach the SDK handler (204), not the mux's 405 for
	// a method-prefixed pattern, so browser clients can fetch the metadata.
	pre, err := http.NewRequest(http.MethodOptions, base+metadataPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	pre.Header.Set("Origin", "https://client.example.com")
	pre.Header.Set("Access-Control-Request-Method", "GET")
	presp, err := httpClient.Do(pre)
	if err != nil {
		t.Fatal(err)
	}
	_ = presp.Body.Close()
	if presp.StatusCode != http.StatusNoContent {
		t.Errorf("OPTIONS preflight status = %d, want 204", presp.StatusCode)
	}
	if presp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("preflight Access-Control-Allow-Origin = %q, want *", presp.Header.Get("Access-Control-Allow-Origin"))
	}
	// The handler still restricts metadata reads to GET.
	post, err := http.NewRequest(http.MethodPost, base+metadataPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	presp2, err := httpClient.Do(post)
	if err != nil {
		t.Fatal(err)
	}
	_ = presp2.Body.Close()
	if presp2.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST metadata status = %d, want 405", presp2.StatusCode)
	}
}

func TestMetadataAbsentOutsideOIDC(t *testing.T) {
	for _, a := range []HTTPAuth{{Mode: AuthModeNone}, {Mode: AuthModeSecret, Secret: secretVal}} {
		s, _ := newTestServer(t, "")
		h, err := NewHTTPHandler(s, a)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, metadataPath, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("mode %s: status = %d, want 404", a.Mode, rec.Code)
		}
	}
}

// TestHTTPTrustedOrigin sends requests whose Host (loopback, so the SDK accepts it)
// differs from the public URL's host, so that only the explicit trusted-origin entry,
// not same-origin matching, can admit the Origin.
func TestHTTPTrustedOrigin(t *testing.T) {
	const public = "http://localhost:9443"
	tests := []struct {
		name   string
		origin string
		want   int
	}{
		{"public URL origin", public, http.StatusOK},
		{"other origin", "https://evil.example", http.StatusForbidden},
		{"same host other port", "http://localhost:9444", http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, fake := newTestServer(t, "")
			h, err := NewHTTPHandler(s, oidcAuth(public))
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(h)
			t.Cleanup(srv.Close)
			hdr := headers2026("tools/call", "ocis_get_version")
			hdr["Authorization"] = "Bearer " + validToken
			hdr["Origin"] = tt.origin
			status, _, _ := rawPost(t, srv.URL+"/mcp", hdr, callBody)
			if status != tt.want {
				t.Errorf("status = %d, want %d", status, tt.want)
			}
			if tt.want == http.StatusForbidden && fake.Hits() != 0 {
				t.Errorf("fake oCIS saw %d requests, want 0", fake.Hits())
			}
		})
	}
}

func TestNewHTTPHandlerFailsClosed(t *testing.T) {
	good := oidcAuth("https://mcp.example.test")
	mut := func(f func(a *HTTPAuth)) HTTPAuth {
		a := good
		f(&a)
		return a
	}
	tests := []struct {
		name string
		a    HTTPAuth
	}{
		{"empty mode", HTTPAuth{}},
		{"empty mode with secret", HTTPAuth{Secret: secretVal}},
		{"unknown mode", HTTPAuth{Mode: "bogus", Secret: secretVal}},
		{"uppercase mode", HTTPAuth{Mode: "NONE"}},
		{"secret mode empty secret", HTTPAuth{Mode: AuthModeSecret}},
		{"oidc nil verifier", mut(func(a *HTTPAuth) { a.Verifier = nil })},
		{"oidc empty public url", mut(func(a *HTTPAuth) { a.PublicURL = "" })},
		{"oidc empty scopes", mut(func(a *HTTPAuth) { a.Scopes = nil })},
		{"oidc empty resource", mut(func(a *HTTPAuth) { a.Resource = "" })},
		{"oidc empty issuer", mut(func(a *HTTPAuth) { a.Issuer = "" })},
		{"oidc empty metadata url", mut(func(a *HTTPAuth) { a.MetadataURL = "" })},
		{"oidc metadata url wrong path", mut(func(a *HTTPAuth) { a.MetadataURL = "https://mcp.example.test/meta" })},
		{"oidc relative resource", mut(func(a *HTTPAuth) { a.Resource = "/mcp" })},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestServer(t, "")
			h, err := NewHTTPHandler(s, tt.a)
			if err == nil {
				t.Fatal("error = nil, want error")
			}
			if h != nil {
				t.Error("handler is non-nil alongside an error")
			}
		})
	}
	t.Run("valid oidc builds", func(t *testing.T) {
		s, _ := newTestServer(t, "")
		if h, err := NewHTTPHandler(s, good); err != nil || h == nil {
			t.Fatalf("got (%v, %v), want a handler", h, err)
		}
	})
}

func TestClockSkewMatchesVerifier(t *testing.T) {
	if auth.ClockSkew != 60*time.Second {
		t.Errorf("auth.ClockSkew = %v, want 60s", auth.ClockSkew)
	}
}
