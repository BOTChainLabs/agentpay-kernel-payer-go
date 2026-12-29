# Changelog

All notable changes to this SDK are documented here.

## Unreleased

- `FetchWithPayment` / `FetchWithPaymentRequired` match `PAYMENT-REQUIRED` `resource.url` by scheme/host/path and require every published query parameter to stay unchanged. A request may add other query parameters; the paid retry still sends the original request URL and hashes that query into `agentpay-request-v1`.

## v0.1.4 — 2026-12-16

- Added `FetchWithPaymentRequired` to sign and submit payment with an existing 402 challenge.
- Dynamic quote binding now matches the Provider SDK's default semantic headers, including repeated values and `Accept-Language`.
- Signed attempts created from an existing challenge preserve the original request headers on replay.

## v0.1.2 — 2026-10-30

- `WithPaymentConstraints`: declarative Runtime Config terms validated on the single 402 (`PAYMENT_CONSTRAINT_MISMATCH`).
- Callers should not probe Provider unpaid before `FetchWithPayment` when constraints are available.

## v0.1.1 — 2026-10-30

- `FetchWithPayment` options: `WithPaymentIntentID`, `WithConsentEvidenceID`, `WithOnSigned`.
- `WithOnSigned` runs after Wallet SIGNED and before the `PAYMENT-SIGNATURE` request; hook errors abort the paid send and still return the attempt (`ON_SIGNED_FAILED`).
- Stable intent id is used for `payment-approvals` (`payment-approval:{id}`) and `payment-authorizations` Idempotency-Key.
- Explicit `PaymentIntentID` max **111** bytes (rejects longer); no silent truncation of `payment-approval:{id}`.

## v0.1.0 — 2026-10-30

- Initial public release of the Kernel payer SDK.
- `FetchWithPayment`, `Retry`, optional `EnsureReady`.
- Clients for AgentPay Preflight and Wallet `payment-approvals` / `payment-authorizations` / `payment-readiness`.
- Explicit `WalletAuthMode` (`project` / `public`): public wallets omit Wallet `X-API-Key`.
- AgentPay Preflight never sends `X-API-Key`; Wallet `APIKey` is project-mode only.
