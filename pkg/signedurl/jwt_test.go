package signedurl_test

import (
	"context"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/sha256"
	"net/url"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/opencloud-eu/reva/v3/pkg/signedurl"
)

var _ = Describe("JWTSignedURL", func() {
	It("should create a new JWTSignedURL with a valid key", func() {
		key := "my-secret-key"
		jwtURL, err := signedurl.NewJWTSignedURL(signedurl.WithSecret(key), signedurl.WithQueryParam("sig"))
		Expect(err).ToNot(HaveOccurred())
		Expect(jwtURL).ToNot(BeNil())
	})

	It("should return an error when creating JWTSignedURL with an empty key", func() {
		jwtURL, err := signedurl.NewJWTSignedURL(signedurl.WithQueryParam("sig"))
		Expect(err).To(HaveOccurred())
		Expect(jwtURL).To(BeNil())
		Expect(err).To(Equal(signedurl.ErrInvalidKey))
	})
	Context("with a valid JWTSignedURL", func() {
		var jwtURL *signedurl.JWTSignedURL
		var unsignedURL string

		BeforeEach(func() {
			var err error
			jwtURL, err = signedurl.NewJWTSignedURL(signedurl.WithSecret("my-secret-key"), signedurl.WithQueryParam("sig"))
			Expect(err).ToNot(HaveOccurred())
			unsignedURL = "https://example.com/resource"
		})

		It("should return a signed URL", func() {
			signedURL, err := jwtURL.Sign(unsignedURL, "", 10*time.Minute)
			Expect(err).ToNot(HaveOccurred())
			url, err := url.Parse(signedURL)
			Expect(err).ToNot(HaveOccurred())
			query := url.Query()
			sig := query.Get("sig")
			Expect(sig).ToNot(BeEmpty())
			query.Del("sig")
			url.RawQuery = query.Encode()
			Expect(url.String()).To(Equal(unsignedURL))
		})
		It("should return an error when signing with an invalid URL", func() {
			invalidURL := "ht tp:not-a-valid-url"
			signedURL, err := jwtURL.Sign(invalidURL, "", 10*time.Minute)
			Expect(err).To(HaveOccurred())
			Expect(signedURL).To(BeEmpty())
			Expect(err).To(MatchError(ContainSubstring("failed to parse url")))
		})
	})
	Context("verifying a signed URL", func() {
		var jwtURL *signedurl.JWTSignedURL
		var unsignedURL string

		BeforeEach(func() {
			var err error
			jwtURL, err = signedurl.NewJWTSignedURL(signedurl.WithSecret("my-secret-key"), signedurl.WithQueryParam("sig"))
			Expect(err).ToNot(HaveOccurred())
		})
		It("fails if the signature is missing", func() {
			unsignedURL = "https://example.com/resource"
			_, err := jwtURL.Verify(unsignedURL)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(signedurl.SignatureVerificationError{}))
		})
		It("fails if the urls to not match", func() {
			signedURL, err := jwtURL.Sign(unsignedURL, "", 10*time.Minute)
			Expect(err).ToNot(HaveOccurred())
			u, err := url.Parse(signedURL)
			Expect(err).ToNot(HaveOccurred())
			q := u.Query()
			q.Set("other", "value")
			u.RawQuery = q.Encode()
			_, err = jwtURL.Verify(u.String())
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(signedurl.SignatureVerificationError{}))
			Expect(err).To(MatchError(ContainSubstring("url mismatch")))
		})
		It("fails if the jwt is expired", func() {
			signedURL, err := jwtURL.Sign(unsignedURL, "", 1*time.Second)
			Expect(err).ToNot(HaveOccurred())
			time.Sleep(3 * time.Second) // wait for the JWT to expire
			_, err = jwtURL.Verify(signedURL)
			Expect(err).To(HaveOccurred())
			Expect(err).To(MatchError(signedurl.SignatureVerificationError{}))
			Expect(err).To(MatchError(ContainSubstring("token is expired")))
		})
		It("succeeds if the signature is ok", func() {
			signedURL, err := jwtURL.Sign(unsignedURL, "", 10*time.Minute)
			Expect(err).ToNot(HaveOccurred())
			_, err = jwtURL.Verify(signedURL)
			Expect(err).ToNot(HaveOccurred())
		})
		It("returns the subject of the JWT", func() {
			subject := "subject-id"
			signedURL, err := jwtURL.Sign(unsignedURL, subject, 10*time.Minute)
			Expect(err).ToNot(HaveOccurred())
			s, err := jwtURL.Verify(signedURL)
			Expect(err).ToNot(HaveOccurred())
			Expect(s).To(Equal(subject))
		})

	})

	Context("with derived keys", func() {
		const (
			master  = "master-secret"
			subject = "user-id"
			period  = time.Hour
			target  = "https://example.com/resource?a=1&b=2"
		)
		var (
			now         time.Time
			clock       = func() time.Time { return now }
			unsignedURL = "https://example.com/resource?b=2&a=1"
			newSigner   = func(opts ...signedurl.JWTOption) *signedurl.JWTSignedURL {
				s, err := signedurl.NewJWTSignedURL(append([]signedurl.JWTOption{
					signedurl.WithDerivedKeys(master, period),
					signedurl.WithClock(clock),
				}, opts...)...)
				Expect(err).ToNot(HaveOccurred())
				return s
			}
			periodOf   = func(t time.Time) int64 { return t.UnixNano() / int64(period) }
			privateKey = func(p int64) ed25519.PrivateKey {
				seed, err := hkdf.Key(sha256.New, []byte(master), nil, "reva signed url ed25519 v1|"+strconv.FormatInt(p, 10), ed25519.SeedSize)
				Expect(err).ToNot(HaveOccurred())
				return ed25519.NewKeyFromSeed(seed)
			}
			// forge signs arbitrary claims with the derived key of the given period,
			// as only a holder of the master secret could.
			forge = func(claims jwt.MapClaims, kid string, kidPeriod int64) string {
				t := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
				t.Header["kid"] = kid
				s, err := t.SignedString(privateKey(kidPeriod))
				Expect(err).ToNot(HaveOccurred())
				return target + "&oc-jwt-sig=" + s
			}
			validClaims = func() jwt.MapClaims {
				return jwt.MapClaims{"sub": subject, "iat": now.Unix(), "exp": now.Add(30 * time.Minute).Unix(), "target_url": target}
			}
			kidOf = func(signedURL string) string {
				u, err := url.Parse(signedURL)
				Expect(err).ToNot(HaveOccurred())
				token, _, err := jwt.NewParser().ParseUnverified(u.Query().Get("oc-jwt-sig"), jwt.MapClaims{})
				Expect(err).ToNot(HaveOccurred())
				Expect(token.Method).To(Equal(jwt.SigningMethodEdDSA))
				kid, _ := token.Header["kid"].(string)
				return kid
			}
		)

		BeforeEach(func() {
			// 10 minutes into a period
			now = time.Unix(0, 0).Add(1000*period + 10*time.Minute)
		})

		It("can be created without a static secret", func() {
			s, err := signedurl.NewJWTSignedURL(signedurl.WithDerivedKeys(master, 0))
			Expect(err).ToNot(HaveOccurred())
			Expect(s).ToNot(BeNil())
		})

		It("signs with EdDSA and a key id, and verifies", func() {
			signedURL, err := newSigner().Sign(unsignedURL, subject, 30*time.Minute)
			Expect(err).ToNot(HaveOccurred())
			Expect(kidOf(signedURL)).To(Equal("url-" + strconv.FormatInt(periodOf(now), 10)))

			s, err := newSigner().Verify(signedURL)
			Expect(err).ToNot(HaveOccurred())
			Expect(s).To(Equal(subject))
		})

		It("rotates the key every period", func() {
			a, err := newSigner().Sign(unsignedURL, subject, 30*time.Minute)
			Expect(err).ToNot(HaveOccurred())
			now = now.Add(period)
			b, err := newSigner().Sign(unsignedURL, subject, 30*time.Minute)
			Expect(err).ToNot(HaveOccurred())
			Expect(kidOf(a)).ToNot(Equal(kidOf(b)))
		})

		It("accepts the key of the previous period", func() {
			now = now.Add(period - 11*time.Minute) // last minute of the period
			signedURL, err := newSigner().Sign(unsignedURL, subject, 30*time.Minute)
			Expect(err).ToNot(HaveOccurred())
			now = now.Add(29 * time.Minute) // next period, url not yet expired
			_, err = newSigner().Verify(signedURL)
			Expect(err).ToNot(HaveOccurred())
		})

		It("rejects keys older than the previous period", func() {
			iat := now
			now = now.Add(2 * period)
			c := jwt.MapClaims{"sub": subject, "iat": now.Add(-5 * time.Minute).Unix(), "exp": now.Add(25 * time.Minute).Unix(), "target_url": target}
			signedURL := forge(c, "url-"+strconv.FormatInt(periodOf(iat), 10), periodOf(iat))
			_, err := newSigner().Verify(signedURL)
			Expect(err).To(MatchError(ContainSubstring("key id out of range")))
		})

		It("rejects keys of future periods", func() {
			signedURL := forge(validClaims(), "url-"+strconv.FormatInt(periodOf(now)+1, 10), periodOf(now)+1)
			_, err := newSigner().Verify(signedURL)
			Expect(err).To(MatchError(ContainSubstring("key id out of range")))
		})

		It("tolerates a signer clock that is slightly ahead at a period boundary", func() {
			now = now.Add(period - 10*time.Minute - 30*time.Second) // 30s before the next period
			signer := newSigner(signedurl.WithClock(func() time.Time { return now.Add(45 * time.Second) }))
			signedURL, err := signer.Sign(unsignedURL, subject, 30*time.Minute)
			Expect(err).ToNot(HaveOccurred())
			_, err = newSigner().Verify(signedURL)
			Expect(err).ToNot(HaveOccurred())
		})

		It("rejects urls signed with a different master secret", func() {
			other, err := signedurl.NewJWTSignedURL(signedurl.WithDerivedKeys("other-master", period), signedurl.WithClock(clock))
			Expect(err).ToNot(HaveOccurred())
			signedURL, err := other.Sign(unsignedURL, subject, 30*time.Minute)
			Expect(err).ToNot(HaveOccurred())
			_, err = newSigner().Verify(signedURL)
			Expect(err).To(MatchError(signedurl.SignatureVerificationError{}))
		})

		It("rejects urls signed with the master secret as static secret", func() {
			static, err := signedurl.NewJWTSignedURL(signedurl.WithSecret(master), signedurl.WithClock(clock))
			Expect(err).ToNot(HaveOccurred())
			signedURL, err := static.Sign(unsignedURL, subject, 30*time.Minute)
			Expect(err).ToNot(HaveOccurred())
			_, err = newSigner().Verify(signedURL)
			Expect(err).To(MatchError(ContainSubstring("missing key id")))
		})

		It("rejects HS256 tokens with a key id, even if the public key is used as hmac secret", func() {
			pub := privateKey(periodOf(now)).Public().(ed25519.PublicKey)
			t := jwt.NewWithClaims(jwt.SigningMethodHS256, validClaims())
			t.Header["kid"] = "url-" + strconv.FormatInt(periodOf(now), 10)
			s, err := t.SignedString([]byte(pub))
			Expect(err).ToNot(HaveOccurred())
			_, err = newSigner().Verify(target + "&oc-jwt-sig=" + s)
			Expect(err).To(MatchError(ContainSubstring("unexpected signing method")))
		})

		It("rejects EdDSA tokens without a key id", func() {
			t := jwt.NewWithClaims(jwt.SigningMethodEdDSA, validClaims())
			s, err := t.SignedString(privateKey(periodOf(now)))
			Expect(err).ToNot(HaveOccurred())
			_, err = newSigner(signedurl.WithSecret("legacy")).Verify(target + "&oc-jwt-sig=" + s)
			Expect(err).To(MatchError(ContainSubstring("unexpected signing method")))
		})

		It("rejects a key id without the url prefix", func() {
			signedURL := forge(validClaims(), strconv.FormatInt(periodOf(now), 10), periodOf(now))
			_, err := newSigner().Verify(signedURL)
			Expect(err).To(MatchError(ContainSubstring("invalid key id")))
		})

		It("rejects a non numeric key id", func() {
			signedURL := forge(validClaims(), "current", periodOf(now))
			_, err := newSigner().Verify(signedURL)
			Expect(err).To(MatchError(ContainSubstring("invalid key id")))
		})

		It("refuses to sign without a subject", func() {
			_, err := newSigner().Sign(unsignedURL, "", 30*time.Minute)
			Expect(err).To(MatchError(ContainSubstring("subject must not be empty")))
		})

		It("refuses to sign a ttl longer than the rotation period", func() {
			_, err := newSigner().Sign(unsignedURL, subject, period+time.Second)
			Expect(err).To(MatchError(ContainSubstring("ttl must not exceed")))
		})

		It("rejects a token without a subject", func() {
			c := validClaims()
			delete(c, "sub")
			_, err := newSigner().Verify(forge(c, "url-"+strconv.FormatInt(periodOf(now), 10), periodOf(now)))
			Expect(err).To(MatchError(ContainSubstring("missing subject")))
		})

		It("rejects a token without iat", func() {
			c := validClaims()
			delete(c, "iat")
			_, err := newSigner().Verify(forge(c, "url-"+strconv.FormatInt(periodOf(now), 10), periodOf(now)))
			Expect(err).To(MatchError(ContainSubstring("missing iat or exp")))
		})

		It("rejects a token issued in the future", func() {
			iat := now.Add(10 * time.Minute)
			c := jwt.MapClaims{"sub": subject, "iat": iat.Unix(), "exp": iat.Add(30 * time.Minute).Unix(), "target_url": target}
			_, err := newSigner().Verify(forge(c, "url-"+strconv.FormatInt(periodOf(now), 10), periodOf(now)))
			Expect(err).To(MatchError(ContainSubstring("token used before issued")))
		})

		It("rejects a token whose lifetime exceeds the rotation period", func() {
			c := validClaims()
			c["exp"] = now.Add(period + time.Minute).Unix()
			_, err := newSigner().Verify(forge(c, "url-"+strconv.FormatInt(periodOf(now), 10), periodOf(now)))
			Expect(err).To(MatchError(ContainSubstring("lifetime exceeds")))
		})

		It("rejects an expired url", func() {
			signedURL, err := newSigner().Sign(unsignedURL, subject, 5*time.Minute)
			Expect(err).ToNot(HaveOccurred())
			now = now.Add(6 * time.Minute)
			_, err = newSigner().Verify(signedURL)
			Expect(err).To(MatchError(ContainSubstring("token is expired")))
		})

		Context("verifying with published public keys only", func() {
			var verifier *signedurl.JWTSignedURL

			BeforeEach(func() {
				jwksJSON, err := func() ([]byte, error) {
					keys, err := newSigner().PublicKeys()
					if err != nil {
						return nil, err
					}
					return signedurl.MarshalJWKS(keys)
				}()
				Expect(err).ToNot(HaveOccurred())
				resolver := signedurl.NewJWKSResolver(func(context.Context) ([]byte, error) { return jwksJSON, nil }, 0)
				verifier, err = signedurl.NewJWTSignedURL(signedurl.WithKeyResolver(resolver.Resolve, period), signedurl.WithClock(clock))
				Expect(err).ToNot(HaveOccurred())
			})

			It("publishes the previous, current and next period", func() {
				keys, err := newSigner().PublicKeys()
				Expect(err).ToNot(HaveOccurred())
				p := periodOf(now)
				Expect(keys).To(HaveLen(3))
				for _, kp := range []int64{p - 1, p, p + 1} {
					Expect(keys["url-"+strconv.FormatInt(kp, 10)]).To(Equal(privateKey(kp).Public()))
				}
			})

			It("verifies urls of the signer", func() {
				signedURL, err := newSigner().Sign(unsignedURL, subject, 30*time.Minute)
				Expect(err).ToNot(HaveOccurred())
				s, err := verifier.Verify(signedURL)
				Expect(err).ToNot(HaveOccurred())
				Expect(s).To(Equal(subject))
			})

			It("cannot sign", func() {
				_, err := verifier.Sign(unsignedURL, subject, 30*time.Minute)
				Expect(err).To(MatchError(ContainSubstring("no signing key configured")))
			})

			It("rejects urls of another signer", func() {
				other, err := signedurl.NewJWTSignedURL(signedurl.WithDerivedKeys("other-master", period), signedurl.WithClock(clock))
				Expect(err).ToNot(HaveOccurred())
				signedURL, err := other.Sign(unsignedURL, subject, 30*time.Minute)
				Expect(err).ToNot(HaveOccurred())
				_, err = verifier.Verify(signedURL)
				Expect(err).To(MatchError(signedurl.SignatureVerificationError{}))
			})
		})

		Context("during the migration from a static secret", func() {
			It("still verifies urls signed with the static secret", func() {
				static, err := signedurl.NewJWTSignedURL(signedurl.WithSecret("legacy"), signedurl.WithClock(clock))
				Expect(err).ToNot(HaveOccurred())
				signedURL, err := static.Sign(unsignedURL, subject, 30*time.Minute)
				Expect(err).ToNot(HaveOccurred())
				s, err := newSigner(signedurl.WithSecret("legacy")).Verify(signedURL)
				Expect(err).ToNot(HaveOccurred())
				Expect(s).To(Equal(subject))
			})

			It("signs with the derived key, not the static secret", func() {
				signedURL, err := newSigner(signedurl.WithSecret("legacy")).Sign(unsignedURL, subject, 30*time.Minute)
				Expect(err).ToNot(HaveOccurred())
				static, err := signedurl.NewJWTSignedURL(signedurl.WithSecret("legacy"), signedurl.WithClock(clock))
				Expect(err).ToNot(HaveOccurred())
				_, err = static.Verify(signedURL)
				Expect(err).To(MatchError(ContainSubstring("unexpected key id")))
			})
		})
	})
})
