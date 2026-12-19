// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package peer

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const testKeys = `{"keys":[{"kty":"OKP","crv":"Ed25519","x":"11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo","kid":"a"}]}`

type testPeer struct {
	domain                 string
	discoveries, keyReads  atomic.Int32
	failDiscovery, failKey atomic.Bool
	keys                   atomic.Value
	gate                   chan struct{} // when set, discovery waits for it to close
	server                 *httptest.Server
}

// newTestPeer serves discovery and keys, and counts the requests it gets.
func newTestPeer(t *testing.T, gate ...chan struct{}) *testPeer {
	t.Helper()
	p := &testPeer{}
	if len(gate) > 0 {
		p.gate = gate[0]
	}
	p.keys.Store(testKeys)
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/ocm", func(w http.ResponseWriter, r *http.Request) {
		p.discoveries.Add(1)
		if p.gate != nil {
			<-p.gate
		}
		if p.failDiscovery.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		origin := "https://" + r.Host
		_, _ = fmt.Fprintf(w, `{"enabled":true,"endPoint":"%s/ocm","jwksUri":"%s/keys"}`, origin, origin)
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		p.keyReads.Add(1)
		if p.failKey.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(p.keys.Load().(string)))
	})
	p.server = httptest.NewTLSServer(mux)
	t.Cleanup(p.server.Close)
	p.domain = p.server.Listener.Addr().String()
	return p
}

func (p *testPeer) client(t *testing.T) (*Client, *fakeClock) {
	t.Helper()
	c, err := New(true, time.Second, map[string][]string{p.domain: {p.domain}})
	require.NoError(t, err)
	clock := &fakeClock{now: time.Now()}
	c.discoveries.now, c.keys.now = clock.Now, clock.Now
	return c, clock
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func TestDiscoveryIsReusedUntilItExpires(t *testing.T) {
	p := newTestPeer(t)
	c, clock := p.client(t)
	for range 3 {
		d, err := c.Discover(t.Context(), p.domain)
		require.NoError(t, err)
		require.Equal(t, p.domain, d.domain)
	}
	require.EqualValues(t, 1, p.discoveries.Load())
	clock.Advance(metadataTTL - time.Second)
	_, err := c.Discover(t.Context(), p.domain)
	require.NoError(t, err)
	require.EqualValues(t, 1, p.discoveries.Load())
	clock.Advance(2 * time.Second)
	_, err = c.Discover(t.Context(), p.domain)
	require.NoError(t, err)
	require.EqualValues(t, 2, p.discoveries.Load())
}

func TestFailedFetchesAreNotRemembered(t *testing.T) {
	p := newTestPeer(t)
	c, _ := p.client(t)
	p.failDiscovery.Store(true)
	for range 2 {
		_, err := c.Discover(t.Context(), p.domain)
		require.ErrorContains(t, err, "HTTP 503")
	}
	require.EqualValues(t, 2, p.discoveries.Load())
	p.failDiscovery.Store(false)
	d, err := c.Discover(t.Context(), p.domain)
	require.NoError(t, err)

	p.failKey.Store(true)
	_, err = c.FetchJWKS(t.Context(), d, &directory{})
	require.ErrorContains(t, err, "HTTP 503")
	p.failKey.Store(false)
	p.keys.Store(`{"not":"a key set"`)
	_, err = c.FetchJWKS(t.Context(), d, &directory{})
	require.Error(t, err)
	p.keys.Store(testKeys)
	keys, err := c.FetchJWKS(t.Context(), d, &directory{})
	require.NoError(t, err)
	require.JSONEq(t, testKeys, string(keys))
	require.EqualValues(t, 3, p.keyReads.Load())
}

func TestConcurrentFetchesShareOneRequest(t *testing.T) {
	p := newTestPeer(t, make(chan struct{}))
	c, _ := p.client(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := c.Discover(t.Context(), p.domain)
			require.NoError(t, err)
		})
	}
	time.Sleep(100 * time.Millisecond)
	close(p.gate)
	wg.Wait()
	require.EqualValues(t, 1, p.discoveries.Load())
}

func TestKeysAreReusedAndRefreshedAfterTheCooldown(t *testing.T) {
	p := newTestPeer(t)
	c, clock := p.client(t)
	d, err := c.Discover(t.Context(), p.domain)
	require.NoError(t, err)
	for range 3 {
		_, err = c.FetchJWKS(t.Context(), d, &directory{})
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, p.keyReads.Load())

	// A set fetched moments ago is not fetched again, however often it is asked.
	for range 5 {
		_, err = c.RefreshJWKS(t.Context(), d, &directory{})
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, p.keyReads.Load())

	// After the cooldown one rotated key is picked up, and only once.
	rotated := `{"keys":[{"kty":"OKP","crv":"Ed25519","x":"11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo","kid":"b"}]}`
	p.keys.Store(rotated)
	clock.Advance(refreshCooldown + time.Second)
	keys, err := c.RefreshJWKS(t.Context(), d, &directory{})
	require.NoError(t, err)
	require.JSONEq(t, rotated, string(keys))
	for range 3 {
		_, err = c.RefreshJWKS(t.Context(), d, &directory{})
		require.NoError(t, err)
	}
	require.EqualValues(t, 2, p.keyReads.Load())

	// Reused keys are replaced when they expire, even without a refresh.
	p.keys.Store(testKeys)
	clock.Advance(metadataTTL + time.Second)
	keys, err = c.FetchJWKS(t.Context(), d, &directory{})
	require.NoError(t, err)
	require.JSONEq(t, testKeys, string(keys))
}

func TestRefreshKeepsTheOldSetWhenThePeerIsDown(t *testing.T) {
	p := newTestPeer(t)
	c, clock := p.client(t)
	d, err := c.Discover(t.Context(), p.domain)
	require.NoError(t, err)
	_, err = c.FetchJWKS(t.Context(), d, &directory{})
	require.NoError(t, err)
	clock.Advance(refreshCooldown + time.Second)
	p.failKey.Store(true)
	_, err = c.RefreshJWKS(t.Context(), d, &directory{})
	require.ErrorContains(t, err, "HTTP 503")
	p.failKey.Store(false)
	keys, err := c.FetchJWKS(t.Context(), d, &directory{})
	require.NoError(t, err)
	require.JSONEq(t, testKeys, string(keys))
	require.EqualValues(t, 2, p.keyReads.Load()) // the failed refresh and the reused set did not add a third
}

func TestCachesAreNotSharedBetweenClients(t *testing.T) {
	p := newTestPeer(t)
	first, _ := p.client(t)
	second, _ := p.client(t)
	_, err := first.Discover(t.Context(), p.domain)
	require.NoError(t, err)
	_, err = second.Discover(t.Context(), p.domain)
	require.NoError(t, err)
	require.EqualValues(t, 2, p.discoveries.Load())

	// A client that does not know the peer's private socket never sees the entry.
	stranger, err := New(true, time.Second, nil)
	require.NoError(t, err)
	_, err = stranger.Discover(t.Context(), p.domain)
	require.Error(t, err)
}

func TestKeysAreCachedPerSenderAndLocation(t *testing.T) {
	one, two := newTestPeer(t), newTestPeer(t)
	c, err := New(true, time.Second, map[string][]string{one.domain: {one.domain}, two.domain: {two.domain}})
	require.NoError(t, err)
	two.keys.Store(`{"keys":[{"kty":"OKP","crv":"Ed25519","x":"11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo","kid":"other"}]}`)
	for _, p := range []*testPeer{one, two, one, two} {
		d, err := c.Discover(t.Context(), p.domain)
		require.NoError(t, err)
		keys, err := c.FetchJWKS(t.Context(), d, &directory{})
		require.NoError(t, err)
		require.JSONEq(t, p.keys.Load().(string), string(keys))
	}
	require.EqualValues(t, 1, one.keyReads.Load())
	require.EqualValues(t, 1, two.keyReads.Load())
}

func TestCacheIsBounded(t *testing.T) {
	c := newCache[int]()
	c.max = 3
	clock := &fakeClock{now: time.Now()}
	c.now = clock.Now
	for i := range 10 {
		_, err := c.load(fmt.Sprint(i), func() (int, error) { return i, nil })
		require.NoError(t, err)
		clock.Advance(time.Second)
		require.LessOrEqual(t, len(c.entries), 3)
	}
	// The newest entries stay, the oldest were dropped.
	for _, key := range []string{"7", "8", "9"} {
		require.Contains(t, c.entries, key)
	}
	// Expired entries go first.
	clock.Advance(metadataTTL)
	_, err := c.load("new", func() (int, error) { return 1, nil })
	require.NoError(t, err)
	require.Len(t, c.entries, 1)
}
