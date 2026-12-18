package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/gorilla/mux"
	"golang.org/x/oauth2"
)

// The endpoints the OIDC authenticator mounts. They sit outside the protected
// part of the app, because a user must be able to reach them to log in.
const (
	LoginPath    = "/auth/login"
	CallbackPath = "/auth/callback"
	LogoutPath   = "/auth/logout"
)

// OIDCConfig configures the OpenID Connect authenticator.
type OIDCConfig struct {
	// Issuer is the provider's issuer URL, from which its configuration is
	// discovered.
	Issuer string
	// A deployment may supply additional PEM trust roots by file or value.
	CAFile string
	CACert string
	// ClientID and ClientSecret identify this app at the provider.
	ClientID     string
	ClientSecret string
	// RedirectURL is the absolute URL the provider sends the user back to. It
	// must be the app's public URL followed by CallbackPath.
	RedirectURL string
	// Scopes are requested in addition to openid.
	Scopes []string
	// RoleClaim is the ID token claim the role is derived from.
	RoleClaim string
	// ViewerGroups and WriterGroups are the claim values granting each role. A
	// user matching both gets the higher one.
	ViewerGroups []string
	WriterGroups []string
	// DefaultRole applies to a user matching no configured group. It is
	// RoleNone by default, which denies access.
	DefaultRole Role
	// SessionKey seals the session cookies. It must be 64 bytes.
	SessionKey []byte
	// SessionMaxAge is how long a session cookie stays valid, in seconds.
	SessionMaxAge int
	// RootURL is the path prefix the app is served under.
	RootURL string
	// CookieSecure marks the session cookies as HTTPS only.
	CookieSecure bool
}

// oidcAuthenticator logs users in through an OpenID Connect provider using the
// authorization code flow with PKCE, and keeps the identity in a session cookie.
// It only ever authenticates access to the app; the S3 credentials are
// unrelated and stay server side.
type oidcAuthenticator struct {
	config   OIDCConfig
	client   *http.Client
	verifier *oidc.IDTokenVerifier
	oauth    oauth2.Config
	sessions *sessionStore
	// endSessionURL is the provider's logout endpoint, if it advertises one.
	endSessionURL string
}

// NewOIDC discovers the provider's configuration and returns an authenticator
// for it. Discovery happens once at start-up, so a provider that is unreachable
// fails the app fast instead of at the first login.
func NewOIDC(ctx context.Context, config OIDCConfig) (Authenticator, error) {
	if err := config.validate(); err != nil {
		return nil, err
	}
	client, err := providerClient(config)
	if err != nil {
		return nil, err
	}
	ctx = oidc.ClientContext(ctx, client)

	provider, err := oidc.NewProvider(ctx, config.Issuer)
	if err != nil {
		return nil, fmt.Errorf("error discovering OIDC provider %s: %w", config.Issuer, err)
	}

	// Read additional metadata that Provider.Endpoint does not expose.
	var discovery struct {
		EndSessionEndpoint string   `json:"end_session_endpoint"`
		JWKS               string   `json:"jwks_uri"`
		Methods            []string `json:"token_endpoint_auth_methods_supported"`
		Challenges         []string `json:"code_challenge_methods_supported"`
	}
	if err := provider.Claims(&discovery); err != nil {
		return nil, fmt.Errorf("error reading OIDC discovery document: %w", err)
	}

	endpoint := provider.Endpoint()
	if !validEndpoint(endpoint.AuthURL) || !validEndpoint(endpoint.TokenURL) ||
		!validEndpoint(discovery.JWKS) || (discovery.EndSessionEndpoint != "" && !validEndpoint(discovery.EndSessionEndpoint)) {
		return nil, errors.New("missing or insecure OIDC discovery endpoint")
	}
	if discovery.Challenges != nil && !slices.Contains(discovery.Challenges, "S256") {
		return nil, errors.New("OIDC provider does not advertise S256 PKCE")
	}
	// Avoid oauth2's default probe with HTTP Basic and an empty password.
	switch {
	case config.ClientSecret == "":
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	case slices.Contains(discovery.Methods, "client_secret_basic"):
		endpoint.AuthStyle = oauth2.AuthStyleInHeader
	case slices.Contains(discovery.Methods, "client_secret_post"):
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	case len(discovery.Methods) > 0:
		return nil, errors.New("provider does not support client secret authentication")
	}
	scopes := []string{oidc.ScopeOpenID}
	for _, scope := range strings.Fields(strings.Join(config.Scopes, " ")) {
		if !slices.Contains(scopes, scope) {
			scopes = append(scopes, scope)
		}
	}
	return &oidcAuthenticator{
		client:   client,
		config:   config,
		verifier: provider.Verifier(&oidc.Config{ClientID: config.ClientID}),
		oauth: oauth2.Config{
			ClientID:     config.ClientID,
			ClientSecret: config.ClientSecret,
			Endpoint:     endpoint,
			RedirectURL:  config.RedirectURL,
			Scopes:       scopes,
		},
		sessions:      newSessionStore(config.SessionKey, config.RootURL, config.CookieSecure, config.SessionMaxAge),
		endSessionURL: discovery.EndSessionEndpoint,
	}, nil
}

// Authenticate returns the identity of the session cookie. A request without a
// valid session is sent to the provider, or answered with an unauthorized
// status if it came from the app's own JavaScript rather than from navigation.
func (a *oidcAuthenticator) Authenticate(w http.ResponseWriter, r *http.Request) (*Identity, bool) {
	if identity := a.sessions.identity(r); identity != nil {
		// CrossOriginProtection permits clients with neither browser header.
		// For cookie-authenticated changes require the application's origin.
		if r.Method != http.MethodGet && r.Header.Get("Sec-Fetch-Site") != "same-origin" {
			origin := strings.TrimSuffix(a.config.RedirectURL, a.config.RootURL+CallbackPath)
			if origin == "" || r.Header.Get("Origin") != origin {
				http.Error(w, "Forbidden: same origin required", http.StatusForbidden)
				return nil, false
			}
		}
		return identity, true
	}

	loginURL := a.config.RootURL + LoginPath
	if r.Method != http.MethodGet || isAPIRequest(r) {
		writeUnauthorized(w, loginURL)
		return nil, false
	}

	http.Redirect(w, r, loginURL+"?return_to="+url.QueryEscape(a.config.RootURL+r.URL.RequestURI()), http.StatusFound)

	return nil, false
}

// RegisterRoutes mounts the login, callback and logout endpoints.
func (a *oidcAuthenticator) RegisterRoutes(router *mux.Router) {
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "same-origin")
			next.ServeHTTP(w, r)
		})
	})
	router.HandleFunc(LoginPath, a.handleLogin).Methods(http.MethodGet)
	router.HandleFunc(CallbackPath, a.handleCallback).Methods(http.MethodGet)
	// Logout changes state, so it is POST only: a GET could be triggered
	// cross site by an image tag or a link prefetcher and log the user out.
	router.Handle(LogoutPath, Middleware(a)(http.HandlerFunc(a.handleLogout))).Methods(http.MethodPost)
}

// handleLogin starts the authorization code flow.
func (a *oidcAuthenticator) handleLogin(w http.ResponseWriter, r *http.Request) {
	state, nonce := rand.Text(), rand.Text()
	verifier := oauth2.GenerateVerifier()

	pending := login{
		State:    state,
		Nonce:    nonce,
		Verifier: verifier,
		ReturnTo: a.safeReturnTo(r.URL.Query().Get("return_to")),
	}
	if err := a.sessions.saveLogin(w, r, pending); err != nil {
		httpError(w, "error starting login", err)
		return
	}

	http.Redirect(w, r, a.oauth.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)), http.StatusFound)
}

// handleCallback completes the authorization code flow and opens the session.
func (a *oidcAuthenticator) handleCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	query := r.URL.Query()
	if len(query["state"]) != 1 || len(query["code"]) > 1 {
		http.Error(w, "Login failed: invalid callback parameters", http.StatusBadRequest)
		return
	}
	pending, err := a.sessions.takeLogin(w, r, query.Get("state"))
	if err != nil {
		http.Error(w, "Invalid or expired login, please try again", http.StatusBadRequest)
		return
	}
	if query.Has("error") || query.Get("code") == "" {
		http.Error(w, "Login failed: authorization denied or missing code", http.StatusBadRequest)
		return
	}
	ctx := oidc.ClientContext(r.Context(), a.client)
	token, err := a.oauth.Exchange(ctx, query.Get("code"), oauth2.VerifierOption(pending.Verifier))
	if err != nil {
		http.Error(w, "Login failed: authorization code rejected", http.StatusUnauthorized)
		return
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok {
		http.Error(w, "Login failed: provider returned no ID token", http.StatusUnauthorized)
		return
	}
	idToken, err := a.verifier.Verify(ctx, rawIDToken)
	if err != nil || idToken.Subject == "" || idToken.IssuedAt.IsZero() || !time.Now().Before(idToken.Expiry) {
		http.Error(w, "Login failed: invalid ID token", http.StatusUnauthorized)
		return
	}
	if subtle.ConstantTimeCompare([]byte(pending.Nonce), []byte(idToken.Nonce)) != 1 {
		http.Error(w, "Login failed: nonce mismatch", http.StatusBadRequest)
		return
	}

	identity, err := a.identityFromToken(idToken)
	if err != nil {
		http.Error(w, "Login failed: invalid ID token claims", http.StatusUnauthorized)
		return
	}
	if identity.Role == RoleNone {
		if err := a.sessions.clearIdentity(w, r); err != nil {
			httpError(w, "error closing session", err)
			return
		}
		http.Error(w, "Forbidden: your account has no access to this app", http.StatusForbidden)
		return
	}

	if err := a.sessions.saveIdentity(w, r, identity); err != nil {
		httpError(w, "error opening session", err)
		return
	}
	http.Redirect(w, r, a.safeReturnTo(pending.ReturnTo), http.StatusFound)
}

// handleLogout closes the session and, if the provider supports it, sends the
// user on to end the session there as well.
func (a *oidcAuthenticator) handleLogout(w http.ResponseWriter, r *http.Request) {
	if err := a.sessions.clearIdentity(w, r); err != nil {
		httpError(w, "error closing session", err)
		return
	}
	if a.endSessionURL == "" {
		// Redirecting to the protected root would immediately sign the user back in.
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("Logged out of S3 Manager."))
		return
	}
	target, _ := url.Parse(a.endSessionURL) // validated during discovery
	query := target.Query()
	query.Set("client_id", a.config.ClientID)
	target.RawQuery = query.Encode()
	http.Redirect(w, r, target.String(), http.StatusSeeOther)
}

// identityFromToken reads the app's identity out of a verified ID token.
func (a *oidcAuthenticator) identityFromToken(idToken *oidc.IDToken) (*Identity, error) {
	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		return nil, fmt.Errorf("error decoding claims: %w", err)
	}

	// go-oidc checks that the client ID is present. We have no other
	// trusted audiences, even if azp identifies this client.
	if len(idToken.Audience) != 1 {
		return nil, errors.New("unexpected additional audience")
	}
	if azp, present := claims["azp"]; present && azp != a.config.ClientID {
		return nil, errors.New("invalid authorized party")
	}
	identity := &Identity{
		Subject: idToken.Subject,
		Name:    firstString(claims, "name", "preferred_username", "email"),
		Email:   firstString(claims, "email"),
	}
	// The pages show the name, so there always has to be something to show.
	if identity.Name == "" {
		identity.Name = idToken.Subject
	}
	// The groups only decide the role here and are not kept on the identity.
	identity.Role = a.role(claimStrings(claims[a.config.RoleClaim]))

	return identity, nil
}

// role maps a user's group claim values to the role they get. The higher role
// wins, and a user matching nothing gets the configured default, which denies
// access unless the deployment says otherwise.
func (a *oidcAuthenticator) role(groups []string) Role {
	if slices.ContainsFunc(groups, func(g string) bool { return slices.Contains(a.config.WriterGroups, g) }) {
		return RoleWriter
	}
	if slices.ContainsFunc(groups, func(g string) bool { return slices.Contains(a.config.ViewerGroups, g) }) {
		return RoleViewer
	}

	return a.config.DefaultRole
}

// safeReturnTo accepts only paths inside this app, so that the login endpoint
// cannot be used to bounce a user to another site.
func (a *oidcAuthenticator) safeReturnTo(returnTo string) string {
	fallback := a.config.RootURL + "/"

	// A protocol relative path such as //evil.example or /\evil.example points
	// at another host even though it starts with a slash: some browsers
	// normalize a leading backslash to a second forward slash.
	if len(returnTo) > 1536 || returnTo == "" || strings.ContainsRune(returnTo, '\\') ||
		!strings.HasPrefix(returnTo, "/") || strings.HasPrefix(returnTo, "//") {
		return fallback
	}
	parsed, err := url.Parse(returnTo)
	if err != nil || parsed.Host != "" || parsed.Scheme != "" {
		return fallback
	}
	// Sending the user straight back to a login endpoint would loop.
	if !strings.HasPrefix(parsed.Path, fallback) || strings.ContainsAny(parsed.Path, "\\\r\n\t") ||
		path.Clean(parsed.Path) != strings.TrimSuffix(parsed.Path, "/") ||
		strings.HasPrefix(parsed.Path, a.config.RootURL+"/auth/") {
		return fallback
	}

	return returnTo
}

// firstString returns the first of the given claims that holds a non-empty
// string.
func firstString(claims map[string]any, names ...string) string {
	for _, name := range names {
		if value, ok := claims[name].(string); ok && value != "" {
			return value
		}
	}

	return ""
}

// claimStrings normalises a group claim, which providers deliver either as a
// list or as a single space separated string.
func claimStrings(claim any) []string {
	switch value := claim.(type) {
	case []any:
		values := make([]string, 0, len(value))
		for _, entry := range value {
			if s, ok := entry.(string); ok && s != "" {
				values = append(values, s)
			}
		}
		return values
	case []string:
		return value
	case string:
		return strings.Fields(value)
	default:
		return nil
	}
}

// isAPIRequest reports whether a request came from the app's own JavaScript, in
// which case a redirect to the provider would be useless.
func isAPIRequest(r *http.Request) bool {
	_, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	return strings.HasPrefix(rest, "api/") ||
		strings.Contains(r.Header.Get("Accept"), "application/json") ||
		r.Header.Get("X-Requested-With") == "XMLHttpRequest"
}

// writeUnauthorized tells the front end where to send the user to log in. The
// status code is already written when encoding fails, so such an error can only
// be logged.
func writeUnauthorized(w http.ResponseWriter, loginURL string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)

	body := struct {
		Error    string `json:"error"`
		LoginURL string `json:"loginUrl"`
	}{Error: "unauthenticated", LoginURL: loginURL}
	if err := json.NewEncoder(w).Encode(body); err != nil {
		log.Printf("error encoding JSON response: %v", err)
	}
}

// httpError logs the cause and tells the user only what they can act on.
func httpError(w http.ResponseWriter, message string, err error) {
	log.Printf("auth: %s: %s", message, err)
	http.Error(w, "Login failed: "+message, http.StatusInternalServerError)
}
