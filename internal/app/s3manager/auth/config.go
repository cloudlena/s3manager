package auth

import (
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"strings"
)

// Provider names the login mechanism a deployment uses.
const (
	// ProviderNone leaves the app open, which is the historical behaviour.
	ProviderNone = "none"
	// ProviderOIDC logs users in through an OpenID Connect provider.
	ProviderOIDC = "oidc"
)

// Config is the full authentication configuration of a deployment.
type Config struct {
	// Provider selects the login mechanism.
	Provider string
	// AnonymousRole is what an unauthenticated user may do when Provider is
	// none. It is RoleWriter by default, so that the feature flags alone decide
	// what an open deployment offers, exactly as before authentication existed.
	AnonymousRole Role
	// SessionSecret protects the session cookies.
	SessionSecret string
	// OIDC configures the OpenID Connect provider.
	OIDC OIDCConfig
}

// New returns the authenticator the configuration asks for.
func New(ctx context.Context, config Config) (Authenticator, error) {
	switch strings.ToLower(config.Provider) {
	case "", ProviderNone:
		// Nobody can log in to an open deployment, so a role of none would
		// lock out every user, a misconfiguration rather than a way to
		// restrict access.
		if config.AnonymousRole == RoleNone {
			return nil, errors.New("AUTH_ANONYMOUS_ROLE=none would refuse everyone; set AUTH_PROVIDER=oidc to restrict access")
		}

		return NewAnonymous(config.AnonymousRole), nil
	case ProviderOIDC:
		return newOIDCFromConfig(ctx, config)
	default:
		return nil, fmt.Errorf("invalid AUTH_PROVIDER: %s", config.Provider)
	}
}

// newOIDCFromConfig validates the OIDC settings and builds the authenticator.
func newOIDCFromConfig(ctx context.Context, config Config) (Authenticator, error) {
	oidcConfig := config.OIDC

	if len(strings.TrimSpace(config.SessionSecret)) < 32 {
		return nil, errors.New("SESSION_SECRET must contain at least 32 bytes of random data")
	}
	// Also accept the standard discovery URL, keeping issuer checks enabled.
	oidcConfig.Issuer = strings.TrimSuffix(oidcConfig.Issuer, "/.well-known/openid-configuration")
	oidcConfig.SessionKey = deriveSessionKey(config.SessionSecret)

	return NewOIDC(ctx, oidcConfig)
}

// deriveSessionKey turns the configured secret into separate signing and encryption keys.
func deriveSessionKey(secret string) []byte {
	key := sha512.Sum512([]byte(secret))

	return key[:]
}
