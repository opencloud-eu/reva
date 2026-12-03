// Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync/atomic"

	"go.opencensus.io/plugin/ochttp"
)

// DeliveryOutcome reports what is known about the remote effect of a notification.
type DeliveryOutcome string

const (
	DeliveryDelivered DeliveryOutcome = "delivered"
	DeliveryNotSent   DeliveryOutcome = "not-sent"
	DeliveryRejected  DeliveryOutcome = "rejected"
	DeliveryUnknown   DeliveryOutcome = "unknown"
)

// NotificationWarningKey marks a successful local update whose remote delivery is unconfirmed.
const NotificationWarningKey = "ocm-notification-warning"

const maxNotificationAcknowledgment = 64 << 10

// NotifyRemoteWithOutcome sends a legacy notification. Response bodies and
// transport errors can contain credentials, so return only fixed diagnostics.
func (c *OCMClient) NotifyRemoteWithOutcome(ctx context.Context, endpoint string, r *NotificationRequest) (DeliveryOutcome, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return DeliveryNotSent, errors.New("invalid OCM notification endpoint")
	}
	target, err := url.JoinPath(endpoint, "notifications")
	if err != nil {
		return DeliveryNotSent, errors.New("invalid OCM notification endpoint")
	}
	if ctx.Err() != nil {
		return DeliveryNotSent, errors.New("OCM notification canceled before dispatch")
	}
	body, err := r.ToJSON()
	if err != nil {
		return DeliveryNotSent, errors.New("could not encode OCM notification")
	}

	var failedBeforeDispatch, possibleDispatch atomic.Bool
	recordFailure := func(err error) {
		if err != nil {
			failedBeforeDispatch.Store(true)
		}
	}
	trace := &httptrace.ClientTrace{
		DNSDone:          func(info httptrace.DNSDoneInfo) { recordFailure(info.Err) },
		ConnectDone:      func(_, _ string, err error) { recordFailure(err) },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) { recordFailure(err) },
		GotConn:          func(httptrace.GotConnInfo) { possibleDispatch.Store(true) },
		WroteHeaders:     func() { possibleDispatch.Store(true) },
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodPost, target, body)
	if err != nil {
		return DeliveryNotSent, errors.New("could not prepare OCM notification")
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		if usesStandardNotificationTransport(c.client.Transport) && failedBeforeDispatch.Load() && !possibleDispatch.Load() {
			return DeliveryNotSent, errors.New("could not connect to OCM notification peer")
		}
		return DeliveryUnknown, errors.New("OCM notification delivery is unconfirmed")
	}
	defer resp.Body.Close()

	// Legacy peers give no contract that ties a refusal status to a
	// pre-mutation decision. A proxy may have produced the response.
	switch {
	case resp.StatusCode == http.StatusBadRequest:
		return DeliveryUnknown, ErrInvalidParameters
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return DeliveryUnknown, ErrServiceNotTrusted
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return DeliveryUnknown, fmt.Errorf("OCM notification returned HTTP %d", resp.StatusCode)
	}
	if resp.Request != nil && (resp.Request.Method != req.Method || resp.Request.URL.String() != req.URL.String()) {
		return DeliveryUnknown, errors.New("OCM notification acknowledgment came from a redirect")
	}
	n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, maxNotificationAcknowledgment+1))
	if err != nil || n > maxNotificationAcknowledgment {
		return DeliveryUnknown, errors.New("OCM notification acknowledgment was incomplete")
	}
	return DeliveryDelivered, nil
}

// Only the standard transport guarantees the trace events used to establish
// failure before dispatch. A custom round tripper can omit some of them.
func usesStandardNotificationTransport(tr http.RoundTripper) bool {
	if traced, ok := tr.(*ochttp.Transport); ok {
		tr = traced.Base
	}
	if tr == nil {
		tr = http.DefaultTransport
	}
	_, ok := tr.(*http.Transport)
	return ok
}
