package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"encoding/pem"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudlena/s3manager/internal/app/s3manager"
	"github.com/cloudlena/s3manager/internal/app/s3manager/auth"
	"github.com/cloudlena/s3manager/internal/app/s3manager/mocks"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/matryer/is"
	"github.com/minio/minio-go/v7"
	"github.com/spf13/viper"
	"golang.org/x/oauth2"
)

const (
	origin   = "https://app.example.org"
	redirect = origin + "/auth/callback"
	buckets  = "/primary/api/buckets"
	policy   = buckets + "/photos/policy"
)

func testHandler(t *testing.T, a auth.Authenticator, allowDelete bool) http.Handler {
	t.Helper()
	is := is.New(t)
	templates, err := fs.Sub(templateFS, "web/template")
	is.NoErr(err)
	statics, err := fs.Sub(staticFS, "web/static")
	is.NoErr(err)
	client := &mocks.S3Mock{
		ListBucketsFunc:     func(context.Context) ([]minio.BucketInfo, error) { return nil, nil },
		MakeBucketFunc:      func(context.Context, string, minio.MakeBucketOptions) error { return nil },
		GetBucketPolicyFunc: func(context.Context, string) (string, error) { return "{}", nil },
		SetBucketPolicyFunc: func(context.Context, string, string) error { return nil },
		RemoveBucketFunc:    func(context.Context, string) error { return nil },
	}
	return newHandler(s3manager.S3Instances{{Name: "primary", ID: "1", Client: client}}, templates, statics, s3manager.Options{AllowDelete: allowDelete, ShowMetadata: true}, a)
}

func serve(h http.Handler, method, target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, origin+target, strings.NewReader(`{"name":"photos"}`))
	req.Header.Set("Origin", origin)
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestDefaultAccess(t *testing.T) {
	is := is.New(t)
	t.Cleanup(viper.Reset)
	for _, name := range []string{"AUTH_PROVIDER", "AUTH_ANONYMOUS_ROLE", "ALLOW_DELETE", "S3_1_NAME", "SSE_TYPE", "SSE_KEY", "ROOT_URL", "USE_IAM"} {
		t.Setenv(name, "")
	}
	t.Setenv("SIGNATURE_TYPE", "Anonymous")
	t.Setenv("OIDC_DEFAULT_ROLE", "ignored")
	cfg := parseConfiguration()
	a, err := auth.New(t.Context(), cfg.Auth)
	is.NoErr(err)
	h := testHandler(t, a, cfg.Options.AllowDelete)
	page := serve(h, "GET", "/primary/buckets")
	is.Equal(page.Code, 200)
	is.True(strings.Contains(page.Body.String(), "Create bucket"))
	is.True(!strings.Contains(page.Body.String(), auth.LogoutPath))
	is.Equal(serve(h, "POST", buckets).Code, 201)
	is.Equal(serve(h, "DELETE", buckets+"/photos").Code, 204)
	is.Equal(serve(h, "GET", auth.LoginPath).Code, 404)
	viewer := testHandler(t, auth.NewAnonymous(auth.RoleViewer), true)
	is.Equal(serve(viewer, "GET", policy).Code, 200)
	is.Equal(serve(viewer, "POST", buckets).Code, 403)
	denied := testHandler(t, auth.NewAnonymous(auth.RoleNone), true)
	is.Equal(serve(denied, "GET", "/primary/buckets").Code, 403)
	is.Equal(serve(denied, "GET", policy).Code, 403)
}

// Simulate the browser's authorization step by associating a one-use code
// with the parameters the app sent. The token and JWKS endpoints use real TLS.
type authorization struct {
	params url.Values
	fault  string
	role   string
}

type provider struct {
	*httptest.Server
	codes  sync.Map
	config auth.Config
}

func mockProvider(t *testing.T, method string, override map[string]any) *provider {
	t.Helper()
	is := is.New(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	is.NoErr(err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, nil)
	is.NoErr(err)
	p := &provider{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		document := map[string]any{
			"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/token",
			"jwks_uri": p.URL + "/keys", "end_session_endpoint": p.URL + "/logout?existing=yes",
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{method},
		}
		maps.Copy(document, override)
		_ = json.NewEncoder(w).Encode(document)
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, Use: "sig"}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		entry, ok := p.codes.LoadAndDelete(r.PostFormValue("code"))
		if !ok {
			http.Error(w, "unknown code", 400)
			return
		}
		a := entry.(authorization)
		client, secret, basic := r.BasicAuth()
		switch method {
		case "none":
			if r.Header.Get("Authorization") != "" || r.PostForm.Has("client_secret") || r.PostForm.Get("client_id") != "app" {
				t.Error("wrong public client authentication")
			}
		case "client_secret_basic":
			if !basic || client != "app" || secret != "test-secret" {
				t.Error("missing client authentication")
			}
		case "client_secret_post":
			if basic || r.PostForm.Get("client_id") != "app" || r.PostForm.Get("client_secret") != "test-secret" {
				t.Error("wrong form authentication")
			}
		}
		if r.PostForm.Get("grant_type") != "authorization_code" || r.PostForm.Get("redirect_uri") != redirect {
			t.Error("incorrect exchange parameters")
		}
		verifier := r.PostForm.Get("code_verifier")
		if len(verifier) < 43 || oauth2.S256ChallengeFromVerifier(verifier) != a.params.Get("code_challenge") {
			http.Error(w, "invalid verifier", 400)
			return
		}
		claims := map[string]any{
			"iss": p.URL, "aud": "app", "sub": "user", "name": "Example User",
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
			"nonce": a.params.Get("nonce"), "roles": []string{a.role},
		}
		switch a.fault {
		case "nonce", "iss", "aud", "azp":
			claims[a.fault] = "wrong"
		case "exp":
			claims["exp"] = time.Now().Add(-time.Minute).Unix()
		case "sub", "iat":
			delete(claims, a.fault)
		case "extra audience with azp":
			claims["azp"] = "app"
			claims["aud"] = []string{"app", "other"}
		case "multiple audiences":
			claims["aud"] = []string{"app", "other"}
		}
		signed, err := jwt.Signed(signer).Claims(claims).Serialize()
		if err != nil {
			t.Error(err)
			return
		}
		if a.fault == "signature" {
			signed = signed[:strings.LastIndex(signed, ".")] + ".AAAA"
		}
		response := map[string]string{"access_token": "opaque", "token_type": "Bearer", "id_token": signed}
		if a.fault == "missing" {
			delete(response, "id_token")
		}
		_ = json.NewEncoder(w).Encode(response)
	})
	p.Server = httptest.NewTLSServer(mux)
	t.Cleanup(p.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.Certificate().Raw})
	p.config = auth.Config{Provider: "oidc", SessionSecret: strings.Repeat("x", 32), OIDC: auth.OIDCConfig{
		Issuer: p.URL, ClientID: "app", RedirectURL: redirect, CACert: string(ca),
		RoleClaim: "roles", ViewerGroups: []string{"read"}, WriterGroups: []string{"write"},
		Scopes: []string{"openid", "custom"}, CookieSecure: true, SessionMaxAge: 300,
	}}
	if method != "none" {
		p.config.OIDC.ClientSecret = "test-secret"
	}
	return p
}

func (p *provider) login(t *testing.T, h http.Handler, role, fault string, old ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	is := is.New(t)
	start := serve(h, "GET", "/auth/login?return_to=/primary/buckets", old...)
	is.Equal(start.Code, 302)
	location, err := url.Parse(start.Header().Get("Location"))
	is.NoErr(err)
	q := location.Query()
	is.Equal(location.Scheme+"://"+location.Host+location.Path, p.URL+"/authorize")
	is.Equal(q.Get("scope"), "openid custom")
	is.Equal(q.Get("client_id"), "app")
	is.Equal(q.Get("redirect_uri"), redirect)
	is.Equal(q.Get("response_type"), "code")
	is.Equal(q.Get("code_challenge_method"), "S256")
	is.True(q.Get("nonce") != "" && q.Get("state") != "" && q.Get("code_challenge") != "")
	is.True(!q.Has("client_secret") && !q.Has("code_verifier"))
	pending := start.Result().Cookies()[0]
	is.True(pending.HttpOnly && pending.Secure && pending.SameSite == http.SameSiteLaxMode)
	state := q.Get("state")
	switch fault {
	case "state":
		state = "wrong"
	case "pkce":
		q.Set("code_challenge", "wrong")
	case "cookie":
		pending.Value += "x"
	}
	code := rand.Text()
	p.codes.Store(code, authorization{q, fault, role})
	callback := "/auth/callback?state=" + state + "&code=" + code
	switch fault {
	case "duplicate state":
		callback += "&state=" + state
	case "duplicate code":
		callback += "&code=" + code
	case "provider error":
		callback += "&error=access_denied"
	}
	w := serve(h, "GET", callback, append(old, pending)...)
	if fault == "state" || fault == "cookie" || fault == "duplicate state" || fault == "duplicate code" {
		is.Equal(len(w.Result().Cookies()), 0)
		_, unused := p.codes.Load(code)
		is.True(unused)
	}
	if fault == "" && w.Code == 302 {
		is.Equal(w.Header().Get("Location"), "/primary/buckets")
		// Clearing the login cookie prevents a second callback in the browser.
		is.Equal(serve(h, "GET", callback, w.Result().Cookies()...).Code, 400)
		// Replaying the original cookie still requires an unused authorization code.
		is.Equal(serve(h, "GET", callback, pending).Code, 401)
	}
	return w
}

func sessionCookie(t *testing.T, w *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	is := is.New(t)
	is.Equal(w.Code, 302)
	for _, c := range w.Result().Cookies() {
		if c.MaxAge > 0 {
			is.True(c.HttpOnly && c.Secure && c.SameSite == http.SameSiteLaxMode)
			return c
		}
	}
	t.Fatal("no session")
	return nil
}

func TestOIDCRoutes(t *testing.T) {
	is := is.New(t)
	p := mockProvider(t, "none", nil)
	cfg := p.config
	cfg.OIDC.Issuer += "/.well-known/openid-configuration"
	cfg.OIDC.CAFile = filepath.Join(t.TempDir(), "ca.pem")
	is.NoErr(os.WriteFile(cfg.OIDC.CAFile, []byte(cfg.OIDC.CACert), 0600))
	cfg.OIDC.CACert = ""
	a, err := auth.New(t.Context(), cfg)
	is.NoErr(err)
	h := testHandler(t, a, true)
	anonymous := httptest.NewRecorder()
	h.ServeHTTP(anonymous, httptest.NewRequest("POST", buckets, nil))
	is.Equal(anonymous.Code, http.StatusUnauthorized)
	for _, path := range []string{"/", "/primary/buckets", "/primary/buckets/photos"} {
		is.Equal(serve(h, "GET", path).Code, 302)
	}
	object := buckets + "/photos/objects/img"
	for _, path := range []string{policy, object, object + "/url", object + "/public-access", object + "/metadata"} {
		is.Equal(serve(h, "GET", path).Code, 401)
	}
	is.Equal(serve(h, "POST", buckets+"/photos/objects/bulk-download").Code, 401)
	viewer := sessionCookie(t, p.login(t, h, "read", ""))
	page := serve(h, "GET", "/primary/buckets", viewer)
	is.Equal(page.Code, 200)
	is.Equal(page.Header().Get("Cache-Control"), "no-store")
	is.True(strings.Contains(page.Body.String(), "Example User"))
	is.True(!strings.Contains(page.Body.String(), "Create bucket"))
	is.Equal(serve(h, "GET", policy, viewer).Code, 200)
	// Bulk download uses POST but is a read operation. An empty selection
	// should reach the handler and fail validation, not authorization.
	is.Equal(serve(h, "POST", buckets+"/photos/objects/bulk-download?keys=[]", viewer).Code, 400)
	for _, route := range []struct{ method, path string }{
		{"POST", buckets}, {"POST", buckets + "/photos/objects"}, {"PUT", policy},
		{"DELETE", buckets + "/photos"}, {"POST", "/1/api/buckets/photos/objects/bulk-delete"},
	} {
		is.Equal(serve(h, route.method, route.path).Code, 401)
		is.Equal(serve(h, route.method, route.path, viewer).Code, 403)
	}
	writer := sessionCookie(t, p.login(t, h, "write", "", viewer))
	is.True(writer.Value != viewer.Value)
	is.Equal(serve(h, "POST", buckets, writer).Code, 201)
	is.Equal(serve(h, "PUT", policy, writer).Code, 204)
	is.Equal(serve(h, "DELETE", buckets+"/photos", writer).Code, 204)
	disabled := testHandler(t, a, false)
	for method, path := range map[string]string{"DELETE": buckets + "/photos", "POST": buckets + "/photos/objects/bulk-delete"} {
		status := serve(disabled, method, path, writer).Code
		is.True(status == 404 || status == 405)
	}
	for _, path := range []string{auth.LogoutPath, buckets} {
		req := httptest.NewRequest("POST", origin+path, nil)
		req.AddCookie(writer)
		for _, source := range []string{"", "https://external.example.org", "http://app.example.org"} {
			req.Header.Set("Origin", source)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			is.Equal(w.Code, 403)
		}
	}
	logout := serve(h, "POST", auth.LogoutPath, writer)
	is.Equal(logout.Code, 303)
	is.Equal(logout.Header().Get("Location"), p.URL+"/logout?client_id=app&existing=yes")
	is.Equal(logout.Result().Cookies()[0].MaxAge, -1)
	is.Equal(serve(h, "GET", policy, logout.Result().Cookies()...).Code, 401)
}

func TestLocalLogout(t *testing.T) {
	is := is.New(t)
	p := mockProvider(t, "none", map[string]any{"end_session_endpoint": ""})
	a, err := auth.New(t.Context(), p.config)
	is.NoErr(err)
	h := testHandler(t, a, true)
	user := sessionCookie(t, p.login(t, h, "read", ""))
	logout := serve(h, "POST", auth.LogoutPath, user)
	is.Equal(logout.Code, http.StatusOK)
	is.Equal(logout.Header().Get("Location"), "")
	cleared := logout.Result().Cookies()[0]
	is.Equal(cleared.Name, user.Name)
	is.Equal(cleared.Path, user.Path)
	is.Equal(cleared.MaxAge, -1)
}

func TestOIDCConfidential(t *testing.T) {
	for _, method := range []string{"client_secret_basic", "client_secret_post"} {
		t.Run(method, func(t *testing.T) {
			is := is.New(t)
			p := mockProvider(t, method, nil)
			a, err := auth.New(t.Context(), p.config)
			is.NoErr(err)
			h := testHandler(t, a, true)
			sessionCookie(t, p.login(t, h, "read", ""))
		})
	}
}

func TestOIDCRejectedLogin(t *testing.T) {
	p := mockProvider(t, "none", nil)
	a, err := auth.New(t.Context(), p.config)
	is.New(t).NoErr(err)
	h := testHandler(t, a, true)
	for fault, status := range map[string]int{
		"state": 400, "nonce": 400, "cookie": 400, "pkce": 401,
		"duplicate state": 400, "duplicate code": 400, "provider error": 400,
		"iss": 401, "aud": 401, "exp": 401, "sub": 401, "azp": 401,
		"extra audience with azp": 401, "iat": 401,
		"multiple audiences": 401, "signature": 401, "missing": 401, "unmapped": 403,
	} {
		t.Run(fault, func(t *testing.T) {
			is := is.New(t)
			role := "write"
			if fault == "unmapped" {
				role = "unknown"
			}
			w := p.login(t, h, role, fault)
			is.Equal(w.Code, status)
			is.Equal(serve(h, "GET", policy, w.Result().Cookies()...).Code, 401)
		})
	}
}

func TestOIDCRequiresTrustedProvider(t *testing.T) {
	is := is.New(t)
	p := mockProvider(t, "none", nil)
	cfg := p.config
	cfg.OIDC.CACert = ""
	a, err := auth.New(t.Context(), cfg)
	is.True(err != nil && a == nil)
	cfg = p.config
	cfg.OIDC.Issuer += "/missing"
	a, err = auth.New(t.Context(), cfg)
	is.True(err != nil && a == nil)
}

func TestOIDCRejectsInvalidDiscovery(t *testing.T) {
	for name, metadata := range map[string]map[string]any{
		"wrong issuer":      {"issuer": "https://other.example.org"},
		"missing keys":      {"jwks_uri": ""},
		"insecure exchange": {"token_endpoint": "http://id.example.org/token"},
		"plain PKCE only":   {"code_challenge_methods_supported": []string{"plain"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := mockProvider(t, "none", metadata)
			a, err := auth.New(t.Context(), p.config)
			is.New(t).True(err != nil && a == nil)
		})
	}
}

func TestOIDCEnvironment(t *testing.T) {
	is := is.New(t)
	t.Cleanup(viper.Reset)
	for name, value := range map[string]string{
		"AUTH_PROVIDER": "oidc", "OIDC_CLIENT_ID": "app", "OIDC_CLIENT_SECRET": "",
		"OIDC_ISSUER": "https://issuer.example.org", "OIDC_REDIRECT_URL": origin + "/s3/auth/callback",
		"OIDC_SCOPES": "profile, custom", "OIDC_VIEWER_GROUPS": "read", "OIDC_WRITER_GROUPS": "write",
		"OIDC_CA_CERT": "pem", "OIDC_CA_CERT_FILE": "", "SESSION_SECRET": strings.Repeat("x", 32),
		"S3_1_NAME": "", "SIGNATURE_TYPE": "Anonymous", "ROOT_URL": "s3/", "SSE_TYPE": "", "SSE_KEY": "",
		"SESSION_COOKIE_SECURE": "", "SESSION_MAX_AGE": "", "OIDC_DEFAULT_ROLE": "", "OIDC_ROLE_CLAIM": "",
	} {
		t.Setenv(name, value)
	}
	cfg := parseConfiguration().Auth
	is.Equal(cfg.Provider, "oidc")
	is.Equal(cfg.OIDC.ClientID, "app")
	is.Equal(cfg.OIDC.ClientSecret, "")
	is.Equal(cfg.OIDC.CACert, "pem")
	is.Equal(cfg.OIDC.RootURL, "/s3")
	is.Equal(cfg.OIDC.Scopes, []string{"profile", "custom"})
	is.Equal(cfg.OIDC.RoleClaim, "groups")
	is.Equal(cfg.OIDC.DefaultRole, auth.RoleNone)
	is.Equal(cfg.OIDC.SessionMaxAge, 28800)
	is.True(cfg.OIDC.CookieSecure)
	is.Equal(cfg.OIDC.CAFile, "")

	t.Setenv("OIDC_CA_CERT", "")
	t.Setenv("OIDC_CA_CERT_FILE", "/etc/oidc/ca.pem")
	cfg = parseConfiguration().Auth
	is.Equal(cfg.OIDC.CACert, "")
	is.Equal(cfg.OIDC.CAFile, "/etc/oidc/ca.pem")
}

func TestCallbackLogging(t *testing.T) {
	is := is.New(t)
	var log strings.Builder
	handler := requestLogger(&log, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		is.Equal(r.URL.Query().Get("code"), "sensitive")
	}))
	serve(handler, "GET", auth.CallbackPath+"?code=sensitive&state=secret")
	is.True(strings.Contains(log.String(), auth.CallbackPath))
	is.True(!strings.Contains(log.String(), "sensitive") && !strings.Contains(log.String(), "secret"))
}
