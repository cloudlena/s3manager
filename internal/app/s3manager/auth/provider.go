package auth

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"
)

// Use one private transport for discovery, token exchange and key rotation.
// Neither the S3 transport nor the process-wide root pool is modified.
func providerClient(config OIDCConfig) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if config.CAFile != "" || config.CACert != "" {
		bundle := []byte(config.CACert)
		if config.CAFile != "" {
			if config.CACert != "" {
				return nil, errors.New("set only one of OIDC_CA_CERT_FILE and OIDC_CA_CERT")
			}
			data, err := os.ReadFile(config.CAFile)
			if err != nil {
				return nil, fmt.Errorf("reading OIDC_CA_CERT_FILE: %w", err)
			}
			bundle = data
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			return nil, fmt.Errorf("loading system roots: %w", err)
		}
		if !roots.AppendCertsFromPEM(bundle) {
			return nil, errors.New("OIDC CA bundle contains no PEM certificates")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{
		Transport: transport, Timeout: 15 * time.Second,
		// Never forward a code, verifier or secret to a redirect target.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

func validEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && !strings.Contains(raw, "#")
}

func (c OIDCConfig) validate() error {
	redirect, err := url.Parse(c.RedirectURL)
	if err != nil || redirect.Hostname() == "" || redirect.User != nil || strings.ContainsAny(c.RedirectURL, "?#") ||
		redirect.EscapedPath() != c.RootURL+CallbackPath || path.Clean(redirect.Path) != redirect.Path ||
		strings.ContainsAny(c.RootURL, "%\\;") {
		return errors.New("OIDC_REDIRECT_URL must be the public app URL including ROOT_URL followed by /auth/callback")
	}
	if c.CookieSecure {
		if redirect.Scheme != "https" {
			return errors.New("OIDC_REDIRECT_URL must use HTTPS")
		}
	} else if redirect.Scheme != "http" || (redirect.Hostname() != "localhost" && redirect.Hostname() != "127.0.0.1" && redirect.Hostname() != "::1") {
		return errors.New("SESSION_COOKIE_SECURE=false is only supported for local HTTP callbacks")
	}
	switch {
	case !validEndpoint(c.Issuer) || strings.Contains(c.Issuer, "?"):
		return errors.New("OIDC_ISSUER must be an HTTPS issuer URL")
	case strings.TrimSpace(c.ClientID) == "":
		return errors.New("OIDC_CLIENT_ID is required")
	case strings.TrimSpace(c.RoleClaim) == "":
		return errors.New("OIDC_ROLE_CLAIM is required")
	case len(c.ViewerGroups)+len(c.WriterGroups) == 0:
		return errors.New("configure OIDC_VIEWER_GROUPS or OIDC_WRITER_GROUPS")
	case c.DefaultRole < RoleNone || c.DefaultRole > RoleWriter:
		return errors.New("invalid OIDC_DEFAULT_ROLE")
	case c.SessionMaxAge <= 0 || int64(c.SessionMaxAge) > int64((1<<63-1)/time.Second):
		return errors.New("SESSION_MAX_AGE must be a positive duration in seconds")
	case len(c.SessionKey) != 64:
		return errors.New("session key must be 64 bytes")
	}
	return nil
}
