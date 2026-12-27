package autoauth

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"iosbackup/internal/netguard"
	"iosbackup/internal/webhooksig"
)

var (
	ErrUnlockUncertain  = errors.New("autoauth: unlock request failed after write")
	ErrResponseTooLarge = errors.New("autoauth: receiver response exceeded 8 KiB limit")
	ErrInvalidConfig    = errors.New("autoauth: invalid client configuration")
)

// ReceiverError describes a structured non-2xx receiver response without leaking secrets.
type ReceiverError struct {
	StatusCode int
	ErrorCode  string
	RetryAfter time.Duration
	FuseCount  int
	FuseMax    int
	FuseLocked bool
}

func (e *ReceiverError) Error() string {
	if e.ErrorCode != "" {
		return fmt.Sprintf("autoauth receiver HTTP %d (%s)", e.StatusCode, e.ErrorCode)
	}
	return fmt.Sprintf("autoauth receiver HTTP %d", e.StatusCode)
}

type ClientConfig struct {
	Endpoint          string
	TLSMode           string
	SPKISHA256        string
	AllowInsecureHTTP bool
	ReplayMode        string
	AllowPrivate      []netip.Prefix
	HMACPrimary       []byte
	HMACSecondary     []byte
	Resolver          netguard.Resolver
	DialContext       func(ctx context.Context, network, address string) (net.Conn, error)
	Now               func() time.Time
	NewMessageID      func() (string, error)
	Timeout           time.Duration
	ProbeTimeout      time.Duration
}

type Client struct {
	baseURL      string
	replayMode   string
	hmacSecrets  [][]byte
	httpClient   *http.Client
	probeTimeout time.Duration
	now          func() time.Time
	newMessageID func() (string, error)
}

func NewClient(cfg ClientConfig) (*Client, error) {
	if len(cfg.HMACPrimary) < webhooksig.MinSecretBytes {
		return nil, fmt.Errorf("%w: missing HMAC secret", ErrInvalidConfig)
	}
	tlsMode := cfg.TLSMode
	if tlsMode == "" {
		tlsMode = TLSModePinnedSPKI
	}
	replayMode := cfg.ReplayMode
	if replayMode == "" {
		replayMode = ReplayModeChallenge
	}
	if replayMode != ReplayModeChallenge && replayMode != ReplayModeTimestamp {
		return nil, fmt.Errorf("%w: unsupported replay_mode %q", ErrInvalidConfig, replayMode)
	}

	policy := netguard.Policy{
		AllowPrivate:      netguard.ClonePrefixes(cfg.AllowPrivate),
		AllowInsecureHTTP: cfg.AllowInsecureHTTP,
		Resolver:          cfg.Resolver,
		Dialer:            &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second},
	}
	parsed, err := netguard.ValidateURL(cfg.Endpoint, policy)
	if err != nil {
		return nil, err
	}
	if parsed.RawQuery != "" || (parsed.Path != "" && parsed.Path != "/") {
		return nil, fmt.Errorf("%w: endpoint must be an origin without path or query", ErrInvalidConfig)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme == "http" {
		if !cfg.AllowInsecureHTTP || tlsMode != TLSModeNone {
			return nil, netguard.ErrHTTPSRequired
		}
		policy.RequirePrivate = true
	}

	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if scheme == "https" {
		switch tlsMode {
		case TLSModePinnedSPKI:
			pin, err := netguard.ParseSPKIPin(cfg.SPKISHA256)
			if err != nil {
				return nil, err
			}
			tlsCfg.InsecureSkipVerify = true
			tlsCfg.VerifyPeerCertificate = netguard.PinSPKI(pin)
		case TLSModeSystemCA:
			if strings.TrimSpace(cfg.SPKISHA256) != "" {
				pin, err := netguard.ParseSPKIPin(cfg.SPKISHA256)
				if err != nil {
					return nil, err
				}
				tlsCfg.VerifyPeerCertificate = netguard.PinSPKI(pin)
			}
		default:
			return nil, fmt.Errorf("%w: invalid tls_mode %q for https", ErrInvalidConfig, tlsMode)
		}
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	probeTimeout := cfg.ProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = 5 * time.Second
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	idFn := cfg.NewMessageID
	if idFn == nil {
		idFn = webhooksig.NewMessageID
	}

	secrets := [][]byte{append([]byte(nil), cfg.HMACPrimary...)}
	if len(cfg.HMACSecondary) >= webhooksig.MinSecretBytes {
		secrets = append(secrets, append([]byte(nil), cfg.HMACSecondary...))
	}

	dialContext := cfg.DialContext
	if dialContext == nil {
		dialContext = netguard.SafeDialContext(policy)
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialContext,
		TLSClientConfig:       tlsCfg,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		IdleConnTimeout:       30 * time.Second,
	}

	return &Client{
		baseURL:      scheme + "://" + parsed.Host,
		replayMode:   replayMode,
		hmacSecrets:  secrets,
		probeTimeout: probeTimeout,
		now:          nowFn,
		newMessageID: idFn,
		httpClient: &http.Client{
			Transport:     transport,
			Timeout:       timeout,
			CheckRedirect: netguard.NoRedirect,
		},
	}, nil
}

// Status calls read-only GET /v1/status (never carries Share_B, never types keys).
func (c *Client) Status(ctx context.Context) (*StatusResponse, error) {
	probeCtx, cancel := context.WithTimeout(ctx, c.probeTimeout)
	defer cancel()
	var resp StatusResponse
	if _, err := c.doSigned(probeCtx, http.MethodGet, "/v1/status", nil, "", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) Challenge(ctx context.Context, deviceIDHash string) (*ChallengeResponse, error) {
	var resp ChallengeResponse
	_, err := c.doSigned(ctx, http.MethodPost, "/v1/auth/challenge", ChallengeRequest{DeviceIDHash: deviceIDHash}, "", &resp)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(resp.Challenge) == "" {
		return nil, errors.New("autoauth: empty challenge from receiver")
	}
	return &resp, nil
}

// Unlock calls POST /v1/auth/unlock at most once (max_attempts = 1).
// Only an explicit 401 challenge_expired before fuse/BLE touch triggers a single challenge refresh.
func (c *Client) Unlock(ctx context.Context, req UnlockRequest, shareB []byte) (*UnlockResponse, error) {
	shareHdr, err := FormatAuthShareHeader(shareB)
	if err != nil {
		return nil, err
	}
	req.Event = EventAuthRequest
	req.ProtocolVersion = ProtocolVersion

	for attempt := 0; attempt < 2; attempt++ {
		if c.replayMode == ReplayModeChallenge {
			ch, err := c.Challenge(ctx, req.DeviceIDHash)
			if err != nil {
				return nil, err
			}
			req.Challenge = ch.Challenge
		}
		var resp UnlockResponse
		wrote, err := c.doSigned(ctx, http.MethodPost, "/v1/auth/unlock", req, shareHdr, &resp)
		if err == nil {
			return &resp, nil
		}
		var rErr *ReceiverError
		if errors.As(err, &rErr) {
			if attempt == 0 && c.replayMode == ReplayModeChallenge && rErr.StatusCode == http.StatusUnauthorized && rErr.ErrorCode == "challenge_expired" {
				continue
			}
			// Ambiguous 5xx responses (e.g. 500/503/504 from a gateway) after writing the request
			// cannot prove the companion did not type the passcode; treat as uncertain.
			if wrote && rErr.StatusCode >= 500 && !(rErr.StatusCode == http.StatusBadGateway && rErr.ErrorCode == "ble_not_ready") {
				return nil, fmt.Errorf("%w: %v", ErrUnlockUncertain, err)
			}
			return nil, err
		}
		if wrote {
			return nil, fmt.Errorf("%w: %v", ErrUnlockUncertain, err)
		}
		return nil, err
	}
	return nil, errors.New("autoauth: unlock challenge retry exhausted")
}

// Confirmed calls POST /v1/auth/confirmed (never carries Share_B).
// Requires an explicit JSON acknowledgement with valid status, fuse_count, and fuse_locked
// so empty or malformed 200 responses cannot clear cooldown protection.
func (c *Client) Confirmed(ctx context.Context, req ConfirmedRequest) (*ConfirmedResponse, error) {
	req.Event = EventAuthConfirmed
	req.ProtocolVersion = ProtocolVersion
	if c.replayMode == ReplayModeChallenge {
		ch, err := c.Challenge(ctx, req.DeviceIDHash)
		if err != nil {
			return nil, err
		}
		req.Challenge = ch.Challenge
	}
	var raw struct {
		Status     *string `json:"status"`
		FuseCount  *int    `json:"fuse_count"`
		FuseLocked *bool   `json:"fuse_locked"`
	}
	if _, err := c.doSigned(ctx, http.MethodPost, "/v1/auth/confirmed", req, "", &raw); err != nil {
		return nil, err
	}
	if raw.Status == nil || raw.FuseCount == nil || raw.FuseLocked == nil {
		return nil, errors.New("autoauth: incomplete confirmation response from receiver")
	}
	status := strings.ToLower(strings.TrimSpace(*raw.Status))
	switch status {
	case "ok", "confirmed", "accepted":
	default:
		return nil, fmt.Errorf("autoauth: unexpected confirmation status %q", *raw.Status)
	}
	if *raw.FuseCount < 0 {
		return nil, errors.New("autoauth: negative fuse_count in confirmation response")
	}
	return &ConfirmedResponse{
		Status:     status,
		FuseCount:  *raw.FuseCount,
		FuseLocked: *raw.FuseLocked,
	}, nil
}

// Aborted calls POST /v1/auth/aborted (advisory only, never carries Share_B).
func (c *Client) Aborted(ctx context.Context, req AbortedRequest) (*AbortedResponse, error) {
	req.Event = EventAuthAborted
	req.ProtocolVersion = ProtocolVersion
	if c.replayMode == ReplayModeChallenge {
		ch, err := c.Challenge(ctx, req.DeviceIDHash)
		if err != nil {
			return nil, err
		}
		req.Challenge = ch.Challenge
	}
	var resp AbortedResponse
	if _, err := c.doSigned(ctx, http.MethodPost, "/v1/auth/aborted", req, "", &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) doSigned(ctx context.Context, method, path string, payload any, shareHeader string, out any) (bool, error) {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return false, err
		}
	}
	msgID, err := c.newMessageID()
	if err != nil {
		return false, err
	}
	ts := c.now().Unix()
	sig, err := webhooksig.Sign(msgID, ts, body, c.hmacSecrets...)
	if err != nil {
		return false, err
	}

	var wrote atomic.Bool
	traceCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				wrote.Store(true)
			}
		},
	})

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(traceCtx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return false, err
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(HeaderProtocolVersion, strconv.Itoa(ProtocolVersion))
	req.Header.Set(webhooksig.HeaderWebhookID, msgID)
	req.Header.Set(webhooksig.HeaderWebhookTS, strconv.FormatInt(ts, 10))
	req.Header.Set(webhooksig.HeaderWebhookSig, sig)
	if shareHeader != "" {
		req.Header.Set(HeaderAuthShare, shareHeader)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return wrote.Load(), err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return wrote.Load(), err
	}
	if len(raw) > MaxResponseBytes {
		return wrote.Load(), ErrResponseTooLarge
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return wrote.Load(), netguard.ErrRedirectDisallowed
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rErr := &ReceiverError{StatusCode: resp.StatusCode}
		var er ErrorResponse
		if json.Unmarshal(raw, &er) == nil {
			rErr.ErrorCode = er.ErrorCode
			rErr.FuseCount = er.FuseCount
			rErr.FuseMax = er.FuseMax
			rErr.FuseLocked = er.FuseLocked
		}
		if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
			if secs, convErr := strconv.Atoi(ra); convErr == nil && secs > 0 {
				rErr.RetryAfter = time.Duration(secs) * time.Second
			}
		}
		return wrote.Load(), rErr
	}
	if out != nil {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return wrote.Load(), errors.New("autoauth: empty response body from receiver")
		}
		if err := json.Unmarshal(trimmed, out); err != nil {
			return wrote.Load(), err
		}
	}
	return wrote.Load(), nil
}
