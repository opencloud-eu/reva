package signedurl_test

import (
	"context"
	"crypto/ed25519"
	"errors"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/opencloud-eu/reva/v3/pkg/signedurl"
)

var _ = Describe("JWKS", func() {
	var (
		pubA = ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)).Public().(ed25519.PublicKey)
		pubB = ed25519.NewKeyFromSeed(append(make([]byte, ed25519.SeedSize-1), 1)).Public().(ed25519.PublicKey)
	)

	It("round trips the keys", func() {
		data, err := signedurl.MarshalJWKS(map[string]ed25519.PublicKey{"1": pubA, "2": pubB})
		Expect(err).ToNot(HaveOccurred())
		keys, err := signedurl.ParseJWKS(data)
		Expect(err).ToNot(HaveOccurred())
		Expect(keys).To(Equal(map[string]ed25519.PublicKey{"1": pubA, "2": pubB}))
	})

	It("skips keys that are no Ed25519 signing keys", func() {
		keys, err := signedurl.ParseJWKS([]byte(`{"keys":[{"kty":"RSA","kid":"1","n":"x","e":"AQAB"},{"kty":"OKP","crv":"Ed25519","use":"enc","kid":"2","x":"AA"}]}`))
		Expect(err).ToNot(HaveOccurred())
		Expect(keys).To(BeEmpty())
	})

	It("rejects keys of the wrong size", func() {
		_, err := signedurl.ParseJWKS([]byte(`{"keys":[{"kty":"OKP","crv":"Ed25519","kid":"1","x":"AAAA"}]}`))
		Expect(err).To(MatchError(ContainSubstring("invalid key")))
	})

	Context("resolver", func() {
		var (
			fetches atomic.Int32
			keys    map[string]ed25519.PublicKey
			fail    bool
			fetch   = func(context.Context) ([]byte, error) {
				fetches.Add(1)
				if fail {
					return nil, errors.New("down")
				}
				return signedurl.MarshalJWKS(keys)
			}
		)

		BeforeEach(func() {
			fetches.Store(0)
			keys = map[string]ed25519.PublicKey{"1": pubA}
			fail = false
		})

		It("fetches on the first lookup and caches", func() {
			r := signedurl.NewJWKSResolver(fetch, time.Hour)
			k, err := r.Resolve("1")
			Expect(err).ToNot(HaveOccurred())
			Expect(k).To(Equal(pubA))
			_, err = r.Resolve("1")
			Expect(err).ToNot(HaveOccurred())
			Expect(fetches.Load()).To(Equal(int32(1)))
		})

		It("refetches unknown key ids at most once per interval", func() {
			r := signedurl.NewJWKSResolver(fetch, 50*time.Millisecond)
			_, err := r.Resolve("1")
			Expect(err).ToNot(HaveOccurred())

			keys = map[string]ed25519.PublicKey{"1": pubA, "2": pubB}
			_, err = r.Resolve("2")
			Expect(err).To(MatchError(ContainSubstring("unknown key id")))
			Expect(fetches.Load()).To(Equal(int32(1)))

			time.Sleep(60 * time.Millisecond)
			k, err := r.Resolve("2")
			Expect(err).ToNot(HaveOccurred())
			Expect(k).To(Equal(pubB))
			Expect(fetches.Load()).To(Equal(int32(2)))
		})

		It("keeps the known keys when a fetch fails", func() {
			r := signedurl.NewJWKSResolver(fetch, time.Nanosecond)
			_, err := r.Resolve("1")
			Expect(err).ToNot(HaveOccurred())
			fail = true
			_, err = r.Resolve("2")
			Expect(err).To(MatchError(ContainSubstring("could not fetch jwks")))
			k, err := r.Resolve("1")
			Expect(err).ToNot(HaveOccurred())
			Expect(k).To(Equal(pubA))
		})
	})
})
