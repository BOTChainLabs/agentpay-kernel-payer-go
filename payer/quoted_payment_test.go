package agentpaypayer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestFetchWithPaymentRequired(t *testing.T) {
	const (
		quoteID  = "quote_confirmed"
		intentID = "intent_confirmed"
		evidence = "confirmation_123"
		target   = "/demo/paid-quote?z=2&a=1"
		body     = "{\n  \"prompt\": \"你好\"\n}\n"
		// Provider agentpay-request-v1 for the original target, headers, and body.
		binding = "0xb743fb5ccc4c1187cfc221721778752bb4d41374cc53c288d49ba779d1a3b49d"
	)
	for _, saveFails := range []bool{false, true} {
		name := "signed and retried"
		if saveFails {
			name = "persistence fails"
		}
		t.Run(name, func(t *testing.T) {
			var (
				preflights, approvals, authorizations, paid atomic.Int32
				saved                                       atomic.Bool
			)
			signature := base64.StdEncoding.EncodeToString([]byte(`{"x402Version":2}`))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/payments:preflight":
					preflights.Add(1)
					var in preflightRequest
					if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.RequestBindingHash != binding ||
						!strings.Contains(string(in.PaymentRequired), quoteID) {
						t.Errorf("Preflight did not use the original challenge and request binding: %v, hash %q", err, in.RequestBindingHash)
					}
					_, _ = io.WriteString(w, `{"data":{"ready":true,"payment_context_token":"context"}}`)
				case "/v1/wallets/wal_1/payment-approvals":
					approvals.Add(1)
					var in struct{ Consent Consent }
					err := json.NewDecoder(r.Body).Decode(&in)
					if err != nil || in.Consent != (Consent{Type: "EXPLICIT", EvidenceID: evidence}) ||
						r.Header.Get("Idempotency-Key") != "payment-approval:"+intentID {
						t.Errorf("incorrect approval consent or idempotency key: %v", err)
					}
					_, _ = io.WriteString(w, `{"approval_token":"approval"}`)
				case "/v1/wallets/wal_1/payment-authorizations":
					authorizations.Add(1)
					if r.Header.Get("Idempotency-Key") != intentID {
						t.Error("incorrect authorization idempotency key")
					}
					_, _ = io.WriteString(w, `{"authorization_id":"auth_1","status":"SIGNED","payment_payload":{"x402Version":2}}`)
				case "/demo/paid-quote":
					if !saved.Load() {
						t.Error("Provider received a request before the signed attempt was saved")
					}
					actualBody, err := io.ReadAll(r.Body)
					if err != nil || string(actualBody) != body || r.Method != http.MethodPost || r.RequestURI != target ||
						r.Header.Get("Content-Type") != "application/json" || len(r.Header.Values("Accept")) != 0 ||
						!slices.Equal(r.Header.Values("Accept-Language"), []string{"zh-CN", "en;q=0.8"}) {
						t.Errorf("Provider did not receive the original request: %v", err)
					}
					if r.Header.Get(PaymentSignatureHeader) != signature || r.Header.Get(QuoteIDHeader) != quoteID {
						t.Error("Provider did not receive the original quote and signature")
					}
					if paid.Add(1) == 1 {
						w.Header().Set("Retry-After", "1")
						w.WriteHeader(http.StatusAccepted)
						return
					}
					w.WriteHeader(http.StatusOK)
				default:
					t.Errorf("unexpected request to %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			resource := server.URL + target
			challenge := paymentRequiredFixture(resource)
			extra := challenge["accepts"].([]map[string]any)[0]["extra"].(map[string]any)
			extra["quoteId"], extra["permit2Nonce"] = quoteID, "42"
			raw, err := json.Marshal(challenge)
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(http.MethodPost, resource, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Add("Accept-Language", "zh-CN")
			req.Header.Add("Accept-Language", "en;q=0.8")
			client, err := New(Config{
				WalletBaseURL: server.URL, AgentPayBaseURL: server.URL,
				WalletID: "wal_1", APIKey: "wallet-key", HTTPClient: server.Client(),
				KernelAddress: "0x1111111111111111111111111111111111111111", ExternalAgentID: "agent_1",
			})
			if err != nil {
				t.Fatal(err)
			}
			var sealed []byte
			ctx := context.Background()
			res, attempt, err := client.FetchWithPaymentRequired(ctx, req, base64.StdEncoding.EncodeToString(raw),
				WithPaymentIntentID(intentID), WithConsentEvidenceID(evidence),
				WithOnSigned(func(_ context.Context, attempt *PaymentAttempt) error {
					if saveFails {
						return errors.New("save failed")
					}
					data, err := json.Marshal(attempt)
					if err == nil {
						sealed = data
						saved.Store(true)
					}
					return err
				}),
			)
			if attempt == nil || attempt.QuoteID != quoteID || attempt.AuthorizationID != "auth_1" {
				t.Fatalf("missing signed attempt: %v", err)
			}
			if saveFails {
				if !errors.Is(err, ErrOnSignedFailed) || res != nil || paid.Load() != 0 {
					t.Fatalf("save failure should stop submission, got error %v and %d submissions", err, paid.Load())
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				_ = res.Body.Close()
				if res.StatusCode != http.StatusAccepted || res.Header.Get("Retry-After") != "1" {
					t.Fatalf("expected original 202 and Retry-After, got %d", res.StatusCode)
				}
				var restored PaymentAttempt
				if err := json.Unmarshal(sealed, &restored); err != nil {
					t.Fatal(err)
				}
				res, err = client.Retry(ctx, &restored)
				if err != nil {
					t.Fatal(err)
				}
				_ = res.Body.Close()
				if res.StatusCode != http.StatusOK || paid.Load() != 2 {
					t.Fatalf("expected two signed submissions and a successful replay, got %d and %d", paid.Load(), res.StatusCode)
				}
			}
			if preflights.Load() != 1 || approvals.Load() != 1 || authorizations.Load() != 1 {
				t.Fatalf("unexpected call counts: %d Preflight, %d approval, %d authorization", preflights.Load(), approvals.Load(), authorizations.Load())
			}
		})
	}
}
