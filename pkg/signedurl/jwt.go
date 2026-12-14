package signedurl

import (
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	// DefaultKeyRotationPeriod is how long a derived signing key is used for signing.
	// Verification accepts the key of the current and of the previous period, so a
	// derived key is accepted for at most two periods.
	DefaultKeyRotationPeriod = time.Hour

	// clockSkew is the tolerated clock difference between the signer and the verifier.
	clockSkew = time.Minute

	// derivedKeyInfo separates the derived url signing keys from any other use of the
	// master secret. Change the version suffix to invalidate all derived keys.
	derivedKeyInfo = "reva signed url key v1|"
)

// JWTSignedURL implements the Signer and Verifier interfaces using JWT for signing URLs.
type JWTSignedURL struct {
	JWTOptions
}

type claims struct {
	TargetURL string `json:"target_url"`
	jwt.RegisteredClaims
}

// JWTOption defines a single option function.
type JWTOption func(o *JWTOptions)

// JWTOptions defines the available options for this package.
type JWTOptions struct {
	secret       string           // Static secret, used for signing when no master secret is set and for verifying JWTs without a key id
	masterSecret string           // Secret the rotating signing keys are derived from
	period       time.Duration    // How long a derived key is used for signing
	queryParam   string           // Name of the query parameter for the signature
	now          func() time.Time // Clock, replaceable in tests
}

func NewJWTSignedURL(opts ...JWTOption) (*JWTSignedURL, error) {
	opt := JWTOptions{}
	for _, o := range opts {
		o(&opt)
	}

	if opt.secret == "" && opt.masterSecret == "" {
		return nil, ErrInvalidKey
	}

	if opt.queryParam == "" {
		opt.queryParam = "oc-jwt-sig"
	}

	if opt.period <= 0 {
		opt.period = DefaultKeyRotationPeriod
	}

	if opt.now == nil {
		opt.now = time.Now
	}

	return &JWTSignedURL{opt}, nil
}

// WithSecret sets a static secret. Without WithDerivedKeys it is used for signing and
// verifying. With WithDerivedKeys it is only used to verify JWTs that carry no key id,
// i.e. URLs that were signed before the switch to derived keys.
func WithSecret(secret string) JWTOption {
	return func(o *JWTOptions) {
		o.secret = secret
	}
}

// WithDerivedKeys signs URLs with keys that are derived from the master secret and
// change every rotation period. A period of zero uses DefaultKeyRotationPeriod.
func WithDerivedKeys(masterSecret string, period time.Duration) JWTOption {
	return func(o *JWTOptions) {
		o.masterSecret = masterSecret
		o.period = period
	}
}

func WithQueryParam(queryParam string) JWTOption {
	return func(o *JWTOptions) {
		o.queryParam = queryParam
	}
}

// WithClock replaces the clock, for tests.
func WithClock(now func() time.Time) JWTOption {
	return func(o *JWTOptions) {
		o.now = now
	}
}

// periodOf returns the number of the rotation period t falls in.
func (j *JWTSignedURL) periodOf(t time.Time) int64 {
	return t.UnixNano() / int64(j.period)
}

func (j *JWTSignedURL) derivedKey(period int64) ([]byte, error) {
	return hkdf.Key(sha256.New, []byte(j.masterSecret), nil, derivedKeyInfo+strconv.FormatInt(period, 10), 32)
}

// Sign signs a URL using JWT with a specified time-to-live (ttl).
func (j *JWTSignedURL) Sign(unsignedURL, subject string, ttl time.Duration) (string, error) {
	// Re-encode the Query parameters to ensure they are "normalized" (Values.Encode() does return them alphabetically ordered).
	u, err := url.Parse(unsignedURL)
	if err != nil {
		return "", NewSignedURLError(err, "failed to parse url")
	}
	now := j.now()
	query := u.Query()
	u.RawQuery = query.Encode()
	c := claims{
		TargetURL: u.String(),
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			Issuer:    "reva",
			IssuedAt:  jwt.NewNumericDate(now),
			Subject:   subject,
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, c)

	key := []byte(j.secret)
	if j.masterSecret != "" {
		if subject == "" {
			return "", NewSignedURLError(nil, "subject must not be empty")
		}
		if ttl > j.period {
			return "", NewSignedURLError(nil, "ttl must not exceed the key rotation period")
		}
		period := j.periodOf(now)
		token.Header["kid"] = strconv.FormatInt(period, 10)
		if key, err = j.derivedKey(period); err != nil {
			return "", fmt.Errorf("deriving signing key failed: %w", err)
		}
	}

	signedToken, err := token.SignedString(key)
	if err != nil {
		return "", fmt.Errorf("signing failed: %w", err)
	}
	query.Set(j.queryParam, signedToken)
	u.RawQuery = query.Encode()
	return u.String(), nil
}

// keyFor returns the key to verify the token with.
func (j *JWTSignedURL) keyFor(token *jwt.Token) (any, error) {
	kid, ok := token.Header["kid"]
	if !ok {
		if j.secret == "" {
			return nil, errors.New("missing key id")
		}
		return []byte(j.secret), nil
	}
	if j.masterSecret == "" {
		return nil, errors.New("unexpected key id")
	}
	s, ok := kid.(string)
	if !ok {
		return nil, errors.New("invalid key id")
	}
	period, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil, errors.New("invalid key id")
	}
	// Accept the key of the current and of the previous period. Tolerate a signer
	// whose clock is slightly ahead and already uses the key of the next period.
	now := j.now()
	if period < j.periodOf(now.Add(-j.period)) || period > j.periodOf(now.Add(clockSkew)) {
		return nil, errors.New("key id out of range")
	}
	return j.derivedKey(period)
}

// Verify verifies a signed URL using a JWT. Returns the subject of the JWT if verification is successful.
func (j *JWTSignedURL) Verify(signedURL string) (string, error) {
	u, err := url.Parse(signedURL)
	if err != nil {
		return "", NewSignatureVerificationError(fmt.Errorf("could not parse URL: %w", err))
	}
	query := u.Query()
	tokenString := query.Get(j.queryParam)
	if tokenString == "" {
		return "", NewSignatureVerificationError(errors.New("no signature in url"))
	}
	token, err := jwt.ParseWithClaims(tokenString, &claims{}, j.keyFor,
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithTimeFunc(j.now),
	)
	if err != nil {
		return "", NewSignatureVerificationError(err)
	}
	c, ok := token.Claims.(*claims)
	if !ok {
		return "", NewSignatureVerificationError(errors.New("invalid JWT claims"))
	}

	if _, derived := token.Header["kid"]; derived {
		if err := j.validateDerived(c); err != nil {
			return "", NewSignatureVerificationError(err)
		}
	}

	query.Del(j.queryParam)
	u.RawQuery = query.Encode()

	if c.TargetURL != u.String() {
		return "", NewSignatureVerificationError(errors.New("url mismatch"))
	}

	return c.Subject, nil
}

// validateDerived applies the stricter checks to JWTs signed with a derived key.
func (j *JWTSignedURL) validateDerived(c *claims) error {
	if c.Subject == "" {
		return errors.New("missing subject")
	}
	if c.IssuedAt == nil || c.ExpiresAt == nil {
		return errors.New("missing iat or exp")
	}
	if c.IssuedAt.After(j.now().Add(clockSkew)) {
		return errors.New("token used before issued")
	}
	if c.ExpiresAt.Sub(c.IssuedAt.Time) > j.period {
		return errors.New("token lifetime exceeds the key rotation period")
	}
	return nil
}
