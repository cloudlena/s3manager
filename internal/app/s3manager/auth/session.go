package auth

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"

	"github.com/gorilla/sessions"
)

// Session cookie names. The login cookie only lives for the duration of a
// single trip to the identity provider; the user cookie carries the session.
const (
	userSessionName  = "s3manager_session"
	loginSessionName = "s3manager_login"
	// loginMaxAge bounds how long a login may take before its state expires.
	loginMaxAge = 10 * 60
)

// Keys of the values stored in the session cookies.
const (
	keySubject  = "subject"
	keyName     = "name"
	keyEmail    = "email"
	keyRole     = "role"
	keyState    = "state"
	keyNonce    = "nonce"
	keyVerifier = "verifier"
	keyReturnTo = "returnTo"
)

// errNoPendingLogin is returned when a callback arrives without the app having
// started a login for that browser.
var errNoPendingLogin = errors.New("no pending login")

// login is the state the app keeps while the user is at the identity provider.
type login struct {
	// State is the opaque value the provider echoes back, tying the callback
	// to this browser and defeating cross site request forgery.
	State string
	// Nonce is echoed back inside the ID token, binding the token to this login.
	Nonce string
	// Verifier is the PKCE code verifier whose challenge was sent along.
	Verifier string
	// ReturnTo is the path the user asked for before being sent to log in.
	ReturnTo string
}

// sessionStore reads and writes the app's session cookies. Sessions are held
// entirely in the cookie, so the app stays stateless and needs no database.
type sessionStore struct {
	// users holds the session cookie and logins the login state cookie. They
	// are separate stores because each seals its cookies with its own maximum
	// age, which the signature carries and which is enforced on the server no
	// matter what the browser does with the cookie.
	users  *sessions.CookieStore
	logins *sessions.CookieStore
	// maxAge is how long a session lasts, in seconds.
	maxAge int
	// path is the cookie path, which follows the app's root URL so that a
	// reverse proxied deployment does not leak its cookie to sibling apps.
	path string
	// secure marks the cookies as HTTPS only.
	secure bool
}

// newSessionStore returns a store that seals its cookies with the given key.
// Use separate 32-byte keys for authentication and encryption.
// The session lasts maxAge seconds, after which the cookie is refused even if a
// client keeps sending it.
func newSessionStore(key []byte, path string, secure bool, maxAge int) *sessionStore {
	if path == "" {
		path = "/"
	}

	// A cookie store accepts cookies for 30 days by default, whatever the
	// cookie's own expiry says, so a stolen cookie would outlive SESSION_MAX_AGE.
	// MaxAge makes the codec reject anything older.
	users := sessions.NewCookieStore(key[:32], key[32:])
	users.MaxAge(maxAge)
	logins := sessions.NewCookieStore(key[:32], key[32:])
	logins.MaxAge(loginMaxAge)

	return &sessionStore{
		users:  users,
		logins: logins,
		maxAge: maxAge,
		path:   path,
		secure: secure,
	}
}

// Prevent a sibling subdomain from supplying either cookie when the app
// owns the entire host. The __Host- prefix requires Secure and Path=/.
func (s *sessionStore) cookieName(name string) string {
	if s.secure && s.path == "/" {
		return "__Host-" + name
	}
	return name
}

// identity returns the identity stored in the request's session cookie, or nil
// if there is none or the cookie could not be decrypted.
func (s *sessionStore) identity(r *http.Request) *Identity {
	session, err := s.users.Get(r, s.cookieName(userSessionName))
	if err != nil || session.IsNew {
		return nil
	}

	subject, ok := session.Values[keySubject].(string)
	if !ok || subject == "" {
		return nil
	}
	role, ok := session.Values[keyRole].(int)
	if !ok {
		return nil
	}

	identity := &Identity{Subject: subject, Role: Role(role)}
	identity.Name, _ = session.Values[keyName].(string)
	identity.Email, _ = session.Values[keyEmail].(string)

	return identity
}

// saveIdentity writes the identity to a fresh session cookie. The groups the
// role was derived from are deliberately not stored: nothing reads them after
// login, and a user in many groups would push the cookie past the 4096 bytes
// securecookie allows, making the login fail.
func (s *sessionStore) saveIdentity(w http.ResponseWriter, r *http.Request, identity *Identity) error {
	session, _ := s.users.Get(r, s.cookieName(userSessionName))
	session.Options = s.cookieOptions(s.maxAge)
	session.Values = map[any]any{
		keySubject: identity.Subject,
		keyName:    identity.Name,
		keyEmail:   identity.Email,
		keyRole:    int(identity.Role),
	}

	if err := session.Save(r, w); err != nil {
		return fmt.Errorf("error saving session: %w", err)
	}

	return nil
}

// clearIdentity expires the session cookie.
func (s *sessionStore) clearIdentity(w http.ResponseWriter, r *http.Request) error {
	session, _ := s.users.Get(r, s.cookieName(userSessionName))
	session.Options = s.cookieOptions(-1)
	session.Values = map[any]any{}

	if err := session.Save(r, w); err != nil {
		return fmt.Errorf("error clearing session: %w", err)
	}

	return nil
}

// saveLogin remembers the state of a login that is about to start.
func (s *sessionStore) saveLogin(w http.ResponseWriter, r *http.Request, l login) error {
	session, _ := s.logins.Get(r, s.cookieName(loginSessionName))
	session.Options = s.cookieOptions(loginMaxAge)
	session.Values = map[any]any{
		keyState:    l.State,
		keyNonce:    l.Nonce,
		keyVerifier: l.Verifier,
		keyReturnTo: l.ReturnTo,
	}

	if err := session.Save(r, w); err != nil {
		return fmt.Errorf("error saving login state: %w", err)
	}

	return nil
}

// Only expire the login cookie for a matching callback. A stale callback
// from another tab must not discard a newer login.
func (s *sessionStore) takeLogin(w http.ResponseWriter, r *http.Request, state string) (login, error) {
	session, err := s.logins.Get(r, s.cookieName(loginSessionName))
	if err != nil {
		return login{}, fmt.Errorf("error reading login state: %w", err)
	}
	if session.IsNew {
		return login{}, errNoPendingLogin
	}

	var l login
	l.State, _ = session.Values[keyState].(string)
	l.Nonce, _ = session.Values[keyNonce].(string)
	l.Verifier, _ = session.Values[keyVerifier].(string)
	l.ReturnTo, _ = session.Values[keyReturnTo].(string)
	if l.State == "" || l.Nonce == "" || l.Verifier == "" || subtle.ConstantTimeCompare([]byte(l.State), []byte(state)) != 1 {
		return login{}, errNoPendingLogin
	}

	session.Options = s.cookieOptions(-1)
	session.Values = map[any]any{}
	if err := session.Save(r, w); err != nil {
		return login{}, fmt.Errorf("error clearing login state: %w", err)
	}

	return l, nil
}

// cookieOptions returns the attributes every session cookie is written with.
func (s *sessionStore) cookieOptions(maxAge int) *sessions.Options {
	return &sessions.Options{
		Path:   s.path,
		MaxAge: maxAge,
		// The cookie is never read from JavaScript.
		HttpOnly: true,
		// Lax still sends the cookie on the top level redirect back from the
		// identity provider, which Strict would break.
		SameSite: http.SameSiteLaxMode,
		Secure:   s.secure,
	}
}
