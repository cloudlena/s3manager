package auth_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudlena/s3manager/internal/app/s3manager/auth"
	"github.com/gorilla/mux"
	"github.com/matryer/is"
)

// stubAuthenticator refuses every request, standing in for an authenticator
// that would send the user off to log in.
type stubAuthenticator struct {
	called bool
}

func (s *stubAuthenticator) Authenticate(w http.ResponseWriter, _ *http.Request) (*auth.Identity, bool) {
	s.called = true
	w.WriteHeader(http.StatusFound)

	return nil, false
}

func (s *stubAuthenticator) RegisterRoutes(_ *mux.Router) {}

// TestMiddlewarePutsIdentityInContext checks that a handler behind the
// middleware can read who the user is.
func TestMiddlewarePutsIdentityInContext(t *testing.T) {
	is := is.New(t)

	var seen *auth.Identity
	handler := auth.Middleware(auth.NewAnonymous(auth.RoleViewer))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = auth.IdentityFrom(r.Context())
	}))

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	is.True(seen != nil) // the handler should see an identity
	is.Equal(seen.Role, auth.RoleViewer)
}

// TestMiddlewareStopsRejectedRequest makes sure a refused request never reaches
// the handler behind the middleware.
func TestMiddlewareStopsRejectedRequest(t *testing.T) {
	is := is.New(t)

	authenticator := &stubAuthenticator{}
	reached := false
	handler := auth.Middleware(authenticator)(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		reached = true
	}))
	resp := httptest.NewRecorder()

	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/", nil))

	is.True(authenticator.called) // the authenticator should have been asked
	is.True(!reached)             // the handler must not run
	is.Equal(resp.Code, http.StatusFound)
}

// TestAnonymousGrantsConfiguredRole covers the unauthenticated deployment,
// where every request carries an explicit role so that no handler has to fall
// back to a default.
func TestAnonymousGrantsConfiguredRole(t *testing.T) {
	is := is.New(t)

	authenticator, err := auth.New(context.Background(), auth.Config{
		Provider:      auth.ProviderNone,
		AnonymousRole: auth.RoleWriter,
	})
	is.NoErr(err)

	identity, ok := authenticator.Authenticate(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	is.True(ok) // an open deployment lets every request through
	is.Equal(identity.Role, auth.RoleWriter)
}

// TestNewRejectsAnonymousRoleNone makes sure an open deployment cannot be
// configured to refuse everybody, since there is no login to get past it.
func TestNewRejectsAnonymousRoleNone(t *testing.T) {
	is := is.New(t)

	_, err := auth.New(context.Background(), auth.Config{
		Provider:      auth.ProviderNone,
		AnonymousRole: auth.RoleNone,
	})

	is.True(err != nil) // a role of none without a login should fail at start-up
}

func TestNewRejectsUnknownProvider(t *testing.T) {
	is := is.New(t)

	_, err := auth.New(context.Background(), auth.Config{Provider: "ldap"})

	is.True(err != nil) // an unknown provider should fail at start-up
}

// TestNewOIDCRequiresConfiguration makes sure a half configured deployment
// fails loudly at start-up instead of at the first login.
func TestNewOIDCRequiresConfiguration(t *testing.T) {
	valid := auth.Config{
		Provider:      auth.ProviderOIDC,
		SessionSecret: "0123456789abcdef0123456789abcdef",
		OIDC: auth.OIDCConfig{Issuer: "https://issuer.example.org", ClientID: "app", RedirectURL: "https://app.example.org/auth/callback",
			RoleClaim: "groups", ViewerGroups: []string{"read"}, CookieSecure: true, SessionMaxAge: 60},
	}
	for name, change := range map[string]func(*auth.Config){
		"no issuer":                   func(c *auth.Config) { c.OIDC.Issuer = "" },
		"insecure issuer":             func(c *auth.Config) { c.OIDC.Issuer = "http://issuer.example.org" },
		"no client ID":                func(c *auth.Config) { c.OIDC.ClientID = " " },
		"no redirect":                 func(c *auth.Config) { c.OIDC.RedirectURL = "" },
		"wrong prefix":                func(c *auth.Config) { c.OIDC.RootURL = "/s3" },
		"insecure redirect":           func(c *auth.Config) { c.OIDC.RedirectURL = "http://app.example.org/auth/callback" },
		"insecure cookie":             func(c *auth.Config) { c.OIDC.CookieSecure = false },
		"missing secret":              func(c *auth.Config) { c.SessionSecret = "" },
		"short secret":                func(c *auth.Config) { c.SessionSecret = "secret" },
		"no role claim":               func(c *auth.Config) { c.OIDC.RoleClaim = "" },
		"no groups":                   func(c *auth.Config) { c.OIDC.ViewerGroups = nil },
		"default role without groups": func(c *auth.Config) { c.OIDC.ViewerGroups = nil; c.OIDC.DefaultRole = auth.RoleWriter },
		"no expiry":                   func(c *auth.Config) { c.OIDC.SessionMaxAge = 0 },
		"invalid expiry":              func(c *auth.Config) { c.OIDC.SessionMaxAge = -1 },
		"bad CA":                      func(c *auth.Config) { c.OIDC.CACert = "invalid" },
		"missing CA file":             func(c *auth.Config) { c.OIDC.CAFile = "missing.pem" },
		"two CA settings":             func(c *auth.Config) { c.OIDC.CAFile = "ca.pem"; c.OIDC.CACert = "pem" },
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			cfg := valid
			change(&cfg)
			_, err := auth.New(t.Context(), cfg)
			is.True(err != nil)
			is.True(!strings.Contains(err.Error(), "discovering")) // fail before network access
		})
	}
}
