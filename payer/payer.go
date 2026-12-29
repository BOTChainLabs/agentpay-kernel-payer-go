package agentpaypayer

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client implements Payer against Wallet + AgentPay HTTP APIs.
// A Client is safe for concurrent use by multiple goroutines.
type Client struct {
	cfg       Config
	http      *http.Client
	wallet    *walletClient
	preflight *preflightClient
}

// New validates Config and returns a Client.
func New(cfg Config) (*Client, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	httpClient := cfg.httpClient()
	return &Client{
		cfg:  cfg,
		http: httpClient,
		wallet: &walletClient{
			baseURL: strings.TrimRight(cfg.WalletBaseURL, "/"),
			apiKey:  cfg.walletAPIKey(),
			http:    httpClient,
		},
		preflight: &preflightClient{
			baseURL: strings.TrimRight(cfg.AgentPayBaseURL, "/"),
			http:    httpClient,
		},
	}, nil
}

// EnsureReady calls POST .../payment-readiness. It may return SETUP_IN_PROGRESS;
// callers should reuse the same logical readiness key via repeated EnsureReady
// with the same ReadyInput (the SDK derives a stable Idempotency-Key).
func (c *Client) EnsureReady(ctx context.Context, in ReadyInput) (ReadyResult, error) {
	if c == nil {
		return ReadyResult{}, wrapError(CodeConfigInvalid, ErrConfigInvalid, "nil client")
	}
	if in.ChainID <= 0 || strings.TrimSpace(in.Asset) == "" || strings.TrimSpace(in.Receiver) == "" {
		return ReadyResult{}, wrapError(CodeConfigInvalid, ErrConfigInvalid, "chain_id, asset, and receiver are required")
	}
	key := fmt.Sprintf("payment-ready:%s:%d:%s", c.cfg.WalletID, in.ChainID, strings.ToLower(strings.TrimSpace(in.Asset)))
	if len(key) > 128 {
		key = key[:128]
	}
	var last ReadyResult
	var lastErr error
	for attempt := 0; attempt < c.cfg.setupAttempts(); attempt++ {
		last, lastErr = c.wallet.ensureReadiness(ctx, c.cfg.WalletID, key, in)
		if lastErr == nil {
			return last, nil
		}
		if !errors.Is(lastErr, ErrSetupInProgress) {
			return ReadyResult{}, lastErr
		}
		if err := sleep(ctx, c.cfg.setupWait()); err != nil {
			return last, lastErr
		}
	}
	if lastErr != nil {
		return last, lastErr
	}
	return last, wrapError(CodeSetupInProgress, ErrSetupInProgress, "payment readiness timed out")
}

// FetchWithPayment sends req; on 402 it runs Preflight → payment-approvals →
// payment-authorizations(auto_setup) and retries with PAYMENT-SIGNATURE.
// Non-402 responses return attempt=nil. pending/unknown responses still return
// the attempt so callers can Retry without creating a new intent.
//
// Optional FetchOption values:
//   - WithPaymentIntentID: stable Wallet idempotency / approval key (recommended
//     for durable callers such as memex invocation_id)
//   - WithConsentEvidenceID: per-call consent evidence override
//   - WithPaymentConstraints: declarative Runtime Config terms checked on the
//     single 402 (no second unpaid probe in the caller)
//   - WithOnSigned: persist before the paid request is sent; error aborts send
func (c *Client) FetchWithPayment(ctx context.Context, req *http.Request, opts ...FetchOption) (*http.Response, *PaymentAttempt, error) {
	if c == nil {
		return nil, nil, wrapError(CodeConfigInvalid, ErrConfigInvalid, "nil client")
	}
	snap, err := snapshotRequest(req)
	if err != nil {
		return nil, nil, err
	}
	snap.Header = applyEffectiveHeaders(snap.Header, snap.Body)
	res, err := c.doSnapshot(ctx, snap, "", "")
	if err != nil {
		return nil, nil, err
	}
	if res.StatusCode != http.StatusPaymentRequired {
		return res, nil, nil
	}
	_ = res.Body.Close()

	return c.payWithChallenge(ctx, snap, res.Header.Get(PaymentRequiredHeader), applyFetchOptions(opts...))
}

// FetchWithPaymentRequired pays using a PAYMENT-REQUIRED header previously
// obtained for req. Pass the original method, URL, body bytes, and headers as
// sent when obtaining the challenge. The SDK sends the signed request directly
// and accepts the same FetchOption values as FetchWithPayment.
func (c *Client) FetchWithPaymentRequired(ctx context.Context, req *http.Request, paymentRequiredHeader string, opts ...FetchOption) (*http.Response, *PaymentAttempt, error) {
	if c == nil {
		return nil, nil, wrapError(CodeConfigInvalid, ErrConfigInvalid, "nil client")
	}
	snap, err := snapshotRequest(req)
	if err != nil {
		return nil, nil, err
	}
	snap.Header.Del(QuoteIDHeader)
	snap.preserveHeaders = true
	return c.payWithChallenge(ctx, snap, paymentRequiredHeader, applyFetchOptions(opts...))
}

func (c *Client) payWithChallenge(ctx context.Context, snap requestSnapshot, paymentRequiredHeader string, fo fetchOptions) (*http.Response, *PaymentAttempt, error) {
	pr, requiredRaw, err := parsePaymentRequiredHeader(paymentRequiredHeader)
	if err != nil {
		return nil, nil, err
	}
	accept, err := assertCanonicalProfile(pr)
	if err != nil {
		return nil, nil, err
	}
	quoteID, _, _, err := extractQuoteBinding(accept)
	if err != nil {
		return nil, nil, err
	}
	if !resourceURLMatchesRequest(pr.Resource.URL, snap.URL) {
		return nil, nil, wrapError(CodePaymentResourceMismatch, ErrPaymentResourceMismatch,
			"resource.url %q does not match request URL %q", pr.Resource.URL, snap.URL)
	}
	if fo.constraints != nil {
		if err := matchPaymentConstraints(*fo.constraints, pr, accept); err != nil {
			return nil, nil, err
		}
	}

	intentID, err := resolvePaymentIntentID(fo.paymentIntentID)
	if err != nil {
		return nil, nil, err
	}

	kernelAddress, externalAgentID, err := c.walletIdentity(ctx)
	if err != nil {
		return nil, nil, err
	}

	serviceID := serviceIDFromExtra(accept.Extra)
	configVersion := configVersionFromExtra(accept.Extra)
	var headers map[string]string
	if quoteID != "" {
		headers = quoteBindingSemanticHeaders(snap.Header)
	} else {
		headers = bindingSemanticHeaders(snap.Header)
	}
	binding := requestBindingHash(serviceID, configVersion, snap.Method, snap.URL, snap.Body, headers)

	contextToken, err := c.obtainPaymentContext(ctx, requiredRaw, accept, serviceID, configVersion, binding, kernelAddress, externalAgentID)
	if err != nil {
		return nil, nil, err
	}

	consentEvidence := firstNonEmpty(
		strings.TrimSpace(fo.consentEvidenceID),
		strings.TrimSpace(c.cfg.ConsentEvidenceID),
		intentID,
	)
	consent := Consent{
		Type:       c.cfg.consentType(),
		EvidenceID: consentEvidence,
	}
	approvalKey := paymentApprovalIdempotencyKey(intentID)
	approval, err := c.wallet.createApproval(ctx, c.cfg.WalletID, approvalKey, contextToken, consent)
	if err != nil {
		return nil, nil, err
	}

	auth, err := c.authorizeWithSetupRetry(ctx, intentID, contextToken, approval.ApprovalToken)
	if err != nil {
		return nil, nil, err
	}
	signature := base64.StdEncoding.EncodeToString(auth.PaymentPayload)
	attempt := &PaymentAttempt{
		Method:          snap.Method,
		URL:             snap.URL,
		Body:            append([]byte(nil), snap.Body...),
		Header:          snap.Header.Clone(),
		IdempotencyKey:  intentID,
		AuthorizationID: auth.AuthorizationID,
		QuoteID:         quoteID,
		PaymentPayload:  append(json.RawMessage(nil), auth.PaymentPayload...),
		SignatureHeader: signature,
		PreserveHeaders: snap.preserveHeaders,
	}
	if fo.onSigned != nil {
		if err := fo.onSigned(ctx, attempt); err != nil {
			return nil, attempt, wrapError(CodeOnSignedFailed, ErrOnSignedFailed, "on-signed hook failed: %v", err)
		}
	}
	paid, err := c.doSnapshot(ctx, snap, signature, quoteID)
	if err != nil {
		return nil, attempt, wrapError(CodePaymentUnknown, ErrPaymentUnknown, "paid request transport failed: %v", err)
	}
	if expErr := checkProviderQuoteExpired(paid, quoteID); expErr != nil {
		return paid, attempt, expErr
	}
	return paid, attempt, nil
}

func applyFetchOptions(opts ...FetchOption) fetchOptions {
	var fo fetchOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&fo)
		}
	}
	return fo
}

// Wallet Idempotency-Key max is 128. Approval keys are "payment-approval:{id}",
// so an explicit intent id must fit without silent truncation (collision risk).
const (
	maxIdempotencyKeyLen          = 128
	paymentApprovalKeyPrefix      = "payment-approval:"
	maxExplicitPaymentIntentIDLen = maxIdempotencyKeyLen - len(paymentApprovalKeyPrefix) // 111
)

func resolvePaymentIntentID(explicit string) (string, error) {
	id := strings.TrimSpace(explicit)
	if id == "" {
		return newIntentID(), nil
	}
	if len(id) > maxExplicitPaymentIntentIDLen {
		return "", wrapError(CodeConfigInvalid, ErrConfigInvalid,
			"PaymentIntentID exceeds %d bytes (must fit under Idempotency-Key 128 with %q prefix)",
			maxExplicitPaymentIntentIDLen, paymentApprovalKeyPrefix)
	}
	return id, nil
}

func paymentApprovalIdempotencyKey(intentID string) string {
	return paymentApprovalKeyPrefix + intentID
}

// Retry replays the stored PAYMENT-SIGNATURE against the original request.
// It never starts a new Preflight, approval, or idempotency key.
func (c *Client) Retry(ctx context.Context, attempt *PaymentAttempt) (*http.Response, error) {
	if c == nil {
		return nil, wrapError(CodeConfigInvalid, ErrConfigInvalid, "nil client")
	}
	if attempt == nil || strings.TrimSpace(attempt.SignatureHeader) == "" || strings.TrimSpace(attempt.URL) == "" {
		return nil, wrapError(CodeRetryInvalid, ErrRetryInvalid, "attempt is missing a stored signature")
	}
	snap := requestSnapshot{
		Method: firstNonEmpty(attempt.Method, http.MethodPost),
		URL:    attempt.URL,
		Body:   attempt.Body,
		Header: attempt.Header,
	}
	if !attempt.PreserveHeaders {
		snap.Header = applyEffectiveHeaders(snap.Header, snap.Body)
	}
	res, err := c.doSnapshot(ctx, snap, attempt.SignatureHeader, attempt.QuoteID)
	if err != nil {
		return nil, wrapError(CodePaymentUnknown, ErrPaymentUnknown, "retry transport failed: %v", err)
	}
	if expErr := checkProviderQuoteExpired(res, attempt.QuoteID); expErr != nil {
		return res, expErr
	}
	return res, nil
}

const maxQuoteExpiredInspectBytes = 64 << 10

// checkProviderQuoteExpired detects unbuilt-order quote expiry returned by the
// Provider after signing (HTTP 410, or 4xx/5xx without PAYMENT-RESPONSE whose
// JSON body names QUOTE_EXPIRED). Only applies to dynamic-quote payments
// (non-empty quoteID) so fixed-price HTTP 410 responses remain untouched.
func checkProviderQuoteExpired(res *http.Response, quoteID string) error {
	if res == nil || strings.TrimSpace(quoteID) == "" {
		return nil
	}
	if res.StatusCode == http.StatusGone {
		return wrapError(CodeQuoteExpired, ErrQuoteExpired, "provider reported HTTP 410 (QUOTE_EXPIRED)")
	}
	if res.StatusCode < 400 || strings.TrimSpace(res.Header.Get("PAYMENT-RESPONSE")) != "" || res.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxQuoteExpiredInspectBytes))
	origBody := res.Body
	res.Body = struct {
		io.Reader
		io.Closer
	}{Reader: io.MultiReader(bytes.NewReader(raw), origBody), Closer: origBody}
	if err != nil || len(raw) == 0 {
		return nil
	}
	if responseBodyIndicatesQuoteExpired(raw) {
		return wrapError(CodeQuoteExpired, ErrQuoteExpired, "provider reported QUOTE_EXPIRED (HTTP %d)", res.StatusCode)
	}
	return nil
}

func responseBodyIndicatesQuoteExpired(raw []byte) bool {
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return false
	}
	if errObj, ok := body["error"].(map[string]any); ok {
		if code, ok := errObj["code"].(string); ok && strings.EqualFold(strings.TrimSpace(code), CodeQuoteExpired) {
			return true
		}
	}
	for _, key := range []string{"code", "reason", "detail"} {
		if code, ok := body[key].(string); ok && strings.EqualFold(strings.TrimSpace(code), CodeQuoteExpired) {
			return true
		}
	}
	return false
}

func (c *Client) obtainPaymentContext(ctx context.Context, required json.RawMessage, accept paymentAccept, serviceID string, configVersion int, binding, kernelAddress, externalAgentID string) (string, error) {
	result, err := c.preflight.check(ctx, preflightRequest{
		PaymentRequired:    required,
		PayerAddress:       kernelAddress,
		AccountType:        "KERNEL",
		WalletID:           c.cfg.WalletID,
		ExternalAgentID:    externalAgentID,
		ServiceID:          serviceID,
		ConfigVersion:      configVersion,
		RequestBindingHash: binding,
	})
	if err != nil {
		return "", err
	}
	// Hint is observational only; never used as READY authority or to craft Approve.
	_ = result.WalletReadinessHint

	if result.Ready && result.Token != "" {
		return result.Token, nil
	}
	if result.Token != "" {
		// Token present without ready is unexpected today; prefer the token and
		// let payment-authorizations(auto_setup) finish Permit2 setup.
		return result.Token, nil
	}
	if result.isQuoteExpired() {
		return "", wrapError(CodeQuoteExpired, ErrQuoteExpired, "AgentPay preflight reported QUOTE_EXPIRED")
	}
	if !result.needsPermit2Approval() {
		return "", wrapError(CodePreflightBlocked, ErrPreflightBlocked, "AgentPay preflight did not return a payment_context_token")
	}

	// Current AgentPay only mints context after allowance is ready. Use the
	// Wallet payment-readiness facade (not raw permit2-approval) once, then
	// Preflight again. auto_setup still covers races after the token exists.
	chainID, err := chainIDFromNetwork(accept.Network)
	if err != nil {
		return "", wrapError(CodePreflightBlocked, ErrPreflightBlocked, "payment network is invalid: %v", err)
	}
	if _, err := c.EnsureReady(ctx, ReadyInput{
		ChainID:  chainID,
		Asset:    accept.Asset,
		Receiver: accept.PayTo,
	}); err != nil {
		return "", err
	}
	result, err = c.preflight.check(ctx, preflightRequest{
		PaymentRequired:    required,
		PayerAddress:       kernelAddress,
		AccountType:        "KERNEL",
		WalletID:           c.cfg.WalletID,
		ExternalAgentID:    externalAgentID,
		ServiceID:          serviceID,
		ConfigVersion:      configVersion,
		RequestBindingHash: binding,
	})
	if err != nil {
		return "", err
	}
	if result.Token == "" {
		if result.isQuoteExpired() {
			return "", wrapError(CodeQuoteExpired, ErrQuoteExpired, "AgentPay preflight reported QUOTE_EXPIRED after readiness")
		}
		return "", wrapError(CodePreflightBlocked, ErrPreflightBlocked, "AgentPay preflight still missing payment_context_token after readiness")
	}
	return result.Token, nil
}

func (c *Client) authorizeWithSetupRetry(ctx context.Context, intentID, contextToken, approvalToken string) (authorizationResponse, error) {
	var lastErr error
	for attempt := 0; attempt < c.cfg.setupAttempts(); attempt++ {
		auth, err := c.wallet.createAuthorization(ctx, c.cfg.WalletID, intentID, contextToken, approvalToken, true)
		if err == nil {
			return auth, nil
		}
		lastErr = err
		if !errors.Is(err, ErrSetupInProgress) {
			return authorizationResponse{}, err
		}
		if sleepErr := sleep(ctx, c.cfg.setupWait()); sleepErr != nil {
			return authorizationResponse{}, lastErr
		}
	}
	if lastErr != nil {
		return authorizationResponse{}, lastErr
	}
	return authorizationResponse{}, wrapError(CodeSetupInProgress, ErrSetupInProgress, "payment-authorizations setup timed out")
}

// walletIdentity returns Kernel + external agent ids without mutating Client.
// Values come from Config when set; otherwise one Wallet GET fills locals only.
func (c *Client) walletIdentity(ctx context.Context) (kernelAddress, externalAgentID string, err error) {
	kernelAddress = strings.TrimSpace(c.cfg.KernelAddress)
	externalAgentID = strings.TrimSpace(c.cfg.ExternalAgentID)
	if kernelAddress != "" && externalAgentID != "" {
		return kernelAddress, externalAgentID, nil
	}
	w, err := c.wallet.getWallet(ctx, c.cfg.WalletID)
	if err != nil {
		return "", "", err
	}
	if kernelAddress == "" {
		kernelAddress = strings.TrimSpace(w.AccountAddress)
	}
	if externalAgentID == "" {
		externalAgentID = strings.TrimSpace(w.ExternalAgentID)
	}
	if kernelAddress == "" || externalAgentID == "" {
		return "", "", wrapError(CodeWalletNotReady, ErrWalletUnavailable, "wallet is missing account_address or external_agent_id")
	}
	return kernelAddress, externalAgentID, nil
}

type requestSnapshot struct {
	Method          string
	URL             string
	Body            []byte
	Header          http.Header
	preserveHeaders bool
}

func snapshotRequest(req *http.Request) (requestSnapshot, error) {
	if req == nil {
		return requestSnapshot{}, wrapError(CodeConfigInvalid, ErrConfigInvalid, "request is required")
	}
	if req.URL == nil {
		return requestSnapshot{}, wrapError(CodeConfigInvalid, ErrConfigInvalid, "request URL is required")
	}
	body, err := readAllBody(req)
	if err != nil {
		return requestSnapshot{}, err
	}
	header := req.Header.Clone()
	if header == nil {
		header = make(http.Header)
	}
	header.Del(PaymentSignatureHeader)
	u := req.URL.String()
	if req.URL.Scheme == "" || req.URL.Host == "" {
		return requestSnapshot{}, wrapError(CodeConfigInvalid, ErrConfigInvalid, "request URL must be absolute")
	}
	return requestSnapshot{
		Method: firstNonEmpty(req.Method, http.MethodGet),
		URL:    u,
		Body:   body,
		Header: header,
	}, nil
}

func readAllBody(req *http.Request) ([]byte, error) {
	if req.Body == nil {
		return nil, nil
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, 2<<20+1))
	_ = req.Body.Close()
	if err != nil {
		return nil, wrapError(CodeConfigInvalid, ErrConfigInvalid, "read request body: %v", err)
	}
	if len(raw) > 2<<20 {
		return nil, wrapError(CodeConfigInvalid, ErrConfigInvalid, "request body exceeds 2 MiB")
	}
	req.Body = io.NopCloser(bytes.NewReader(raw))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	}
	req.ContentLength = int64(len(raw))
	return raw, nil
}

func (c *Client) doSnapshot(ctx context.Context, snap requestSnapshot, signature, quoteID string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, snap.Method, snap.URL, bytes.NewReader(snap.Body))
	if err != nil {
		return nil, wrapError(CodeConfigInvalid, ErrConfigInvalid, "build request: %v", err)
	}
	if snap.Header != nil {
		req.Header = snap.Header.Clone()
	}
	if signature != "" {
		req.Header.Set(PaymentSignatureHeader, signature)
	}
	if quoteID != "" {
		req.Header.Set(QuoteIDHeader, quoteID)
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client.Do(req)
}

func newIntentID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("payment-intent-%d", time.Now().UnixNano())
	}
	return "payment-intent-" + hex.EncodeToString(b[:])
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
