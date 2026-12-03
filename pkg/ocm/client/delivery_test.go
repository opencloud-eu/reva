// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestNotificationDeliveryClassification(t *testing.T) {
	request := &NotificationRequest{NotificationType: SHARE_UNSHARED, ProviderId: "test-id"}
	t.Run("bad scheme before dispatch", func(t *testing.T) {
		c := &OCMClient{client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("notification reached the transport")
			return nil, nil
		})}}
		outcome, err := c.NotifyRemoteWithOutcome(t.Context(), "ftp://peer.example", request)
		require.Error(t, err)
		require.Equal(t, DeliveryNotSent, outcome)
	})
	t.Run("dial refusal", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		address := listener.Addr().String()
		require.NoError(t, listener.Close())
		c := New(&Config{Timeout: time.Second})
		outcome, err := c.NotifyRemoteWithOutcome(t.Context(), "http://"+address, request)
		require.Error(t, err)
		require.Equal(t, DeliveryNotSent, outcome)
	})
	t.Run("custom transport can send without trace callbacks", func(t *testing.T) {
		var read int64
		c := &OCMClient{client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			dialErr := &net.OpError{Op: "dial", Err: io.ErrUnexpectedEOF}
			// Partial telemetry from a custom transport cannot establish that
			// it did not send the body through another connection.
			httptrace.ContextClientTrace(req.Context()).ConnectDone("tcp", "peer.example:443", dialErr)
			n, err := io.Copy(io.Discard, req.Body)
			require.NoError(t, err)
			read = n
			return nil, dialErr
		})}}
		outcome, err := c.NotifyRemoteWithOutcome(t.Context(), "https://peer.example", request)
		require.Error(t, err)
		require.Positive(t, read)
		require.Equal(t, DeliveryUnknown, outcome)
	})
	t.Run("response lost after dispatch", func(t *testing.T) {
		received := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.Copy(io.Discard, r.Body); err == nil {
				close(received)
			}
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}))
		defer server.Close()
		c := New(&Config{Timeout: time.Second})
		outcome, err := c.NotifyRemoteWithOutcome(t.Context(), server.URL, request)
		require.Error(t, err)
		require.Equal(t, DeliveryUnknown, outcome)
		select {
		case <-received:
		default:
			t.Fatal("peer did not read the notification")
		}
	})
	t.Run("incomplete acknowledgment", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "short")
		}))
		defer server.Close()
		c := New(&Config{Timeout: time.Second})
		outcome, err := c.NotifyRemoteWithOutcome(t.Context(), server.URL, request)
		require.Error(t, err)
		require.Equal(t, DeliveryUnknown, outcome)
	})
}
