package account

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tmc/go-iroh/key"
	"github.com/tmc/go-iroh/pkarr"

	"github.com/anyproto/anytype-heart/net/p2pstats/p2pobs"
)

const (
	relayTimeout   = 10 * time.Second
	maxPayloadSize = 4096
	contentType    = "application/x-pkarr-signed-packet"
)

// ErrStale means a relay already holds a newer packet: another
// device published since this one resolved, or its clock runs ahead.
var ErrStale = errors.New("account record: relays hold a newer packet")

// Client talks to pkarr relays: PUT/GET of signed packets at
// <relay>/pkarr/<z32>. Relays verify the signature and refuse packets
// older than what they hold; they can withhold, never forge. Every
// relay is contacted in parallel; errors name the relay host only —
// the record address is the derived public key and stays out of logs.
type Client struct {
	urls      []*url.URL
	http      *http.Client
	transport *http.Transport
	// observer hears of every request; nil when nobody counts
	observer RequestObserver
}

// RequestObserver hears how each request to a relay ended. It is called from
// the goroutine of that relay, so a relay is timed on its own, whatever the
// others do. relay is the relay's index in the configured list.
type RequestObserver interface {
	RelayGet(relay int, result p2pobs.RelayGetResult, latency time.Duration)
	RelayPut(relay int, result p2pobs.RelayPutResult)
}

// SetObserver registers the observer. Call it before the first request.
func (c *Client) SetObserver(o RequestObserver) { c.observer = o }

// observeGet reports one GET. A request its caller cancelled says nothing
// about the relay and is not reported.
func (c *Client) observeGet(relay int, packet *SignedPacket, err error, latency time.Duration) {
	if c.observer == nil || errors.Is(err, context.Canceled) {
		return
	}
	result := p2pobs.RelayGetError
	switch {
	case err == nil && packet != nil:
		result = p2pobs.RelayGetOK
	case err == nil:
		result = p2pobs.RelayGetNotFound
	case isTimeout(err):
		result = p2pobs.RelayGetTimeout
	}
	c.observer.RelayGet(relay, result, latency)
}

// observePut reports one PUT to a relay that was written to.
func (c *Client) observePut(relay int, err error) {
	if c.observer == nil || errors.Is(err, context.Canceled) {
		return
	}
	result := p2pobs.RelayPutError
	switch {
	case err == nil:
		result = p2pobs.RelayPutOK
	case errors.Is(err, ErrStale):
		result = p2pobs.RelayPutStale
	}
	c.observer.RelayPut(relay, result)
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

// Close drops the client's idle connections. The transport is the client's
// own, so nothing else keeps a relay connection alive after it.
func (c *Client) Close() {
	c.transport.CloseIdleConnections()
}

// Relays lists the configured relay hosts, for the status surface.
func (c *Client) Relays() []string {
	out := make([]string, 0, len(c.urls))
	for _, u := range c.urls {
		out = append(out, u.Host)
	}
	return out
}

// NewClient accepts relay base URLs with or without a /pkarr path.
func NewClient(relayURLs []string) (*Client, error) {
	// a transport of its own: the process-wide default one would keep the
	// relay connections open after the layer is switched off
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   relayTimeout,
		ExpectContinueTimeout: time.Second,
	}
	c := &Client{transport: tr, http: &http.Client{
		Transport: tr,
		Timeout:   relayTimeout,
		// a relay must not steer a request elsewhere: a redirect would
		// carry the record address and the publisher's IP to its target
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	for _, raw := range relayURLs {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("account record: relay url %q", raw)
		}
		u.Path = strings.TrimSuffix(u.Path, "/")
		if !strings.HasSuffix(u.Path, "/pkarr") {
			u.Path += "/pkarr"
		}
		c.urls = append(c.urls, u)
	}
	if len(c.urls) == 0 {
		return nil, errors.New("account record: no relay configured")
	}
	return c, nil
}

// RelayResult retains the outcome of an individual GET. A nil packet and nil
// error mean the relay answered 404 and can accept its first record.
type RelayResult struct {
	Packet *SignedPacket
	Err    error
}

// ResolveAll asks every relay in parallel and returns each answer. early,
// when set, is called with every packet a relay returned as soon as it
// arrives, from that relay's goroutine: a slow or dead relay must not hold
// back the answer of a healthy one.
func (c *Client) ResolveAll(ctx context.Context, pub key.PublicKey, early func(*SignedPacket)) []RelayResult {
	target := pub.EndpointID().Z32()
	results := make([]RelayResult, len(c.urls))
	c.each(func(i int, base *url.URL) {
		// timed here, in the relay's own goroutine
		started := time.Now()
		results[i].Packet, results[i].Err = c.get(ctx, base, target, pub)
		c.observeGet(i, results[i].Packet, results[i].Err, time.Since(started))
		if early != nil && results[i].Err == nil && results[i].Packet != nil {
			early(results[i].Packet)
		}
	})
	return results
}

// PublishAll writes to the relays whose records the publisher could verify.
// A conflict on any of them requires another resolve and merge.
func (c *Client) PublishAll(ctx context.Context, packet *SignedPacket, writable []bool) []error {
	target := packet.PublicKey().EndpointID().Z32()
	payload := packet.RelayPayload()
	errs := make([]error, len(c.urls))
	c.each(func(i int, base *url.URL) {
		if writable[i] {
			errs[i] = c.put(ctx, base, target, payload)
			c.observePut(i, errs[i])
		}
	})
	return errs
}

func (c *Client) each(fn func(int, *url.URL)) {
	var wg sync.WaitGroup
	for i, base := range c.urls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn(i, base)
		}()
	}
	wg.Wait()
}

func (c *Client) put(ctx context.Context, base *url.URL, target string, payload []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, base.JoinPath(target).String(), bytes.NewReader(payload))
	if err != nil {
		return relayError(base, err)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.http.Do(req)
	if err != nil {
		return relayError(base, err)
	}
	defer resp.Body.Close()
	drainResponse(resp.Body)
	switch {
	case resp.StatusCode == http.StatusConflict:
		return ErrStale
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	}
	return fmt.Errorf("account record: %s: %s", base.Host, resp.Status)
}

func (c *Client) get(ctx context.Context, base *url.URL, target string, pub key.PublicKey) (*pkarr.SignedPacket, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.JoinPath(target).String(), nil)
	if err != nil {
		return nil, relayError(base, err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, relayError(base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		drainResponse(resp.Body)
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		drainResponse(resp.Body)
		return nil, fmt.Errorf("account record: %s: %s", base.Host, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPayloadSize+1))
	if err != nil {
		return nil, relayError(base, err)
	}
	if len(body) > maxPayloadSize {
		return nil, ErrBadRecord
	}
	p, err := pkarr.FromRelayPayload(pub, body)
	if err != nil {
		return nil, fmt.Errorf("account record: %s: %w", base.Host, err)
	}
	return p, nil
}

// These responses are determined by their HTTP status. Drain a bounded amount
// for connection reuse, even when the response body is truncated.
func drainResponse(body io.Reader) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxPayloadSize)) //nolint:errcheck // Draining is best effort.
}

// relayError strips the request URL (which carries the record address)
// from a transport error, keeping the relay host and the cause.
func relayError(base *url.URL, err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return fmt.Errorf("account record: %s: %w", base.Host, err)
}
