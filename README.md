# provider-service

Talks to Xendit, Midtrans, and DOKU for the Payment Orchestration Gateway. The service chooses the provider of a new attempt, creates and finds transactions, and sends refunds. To run the whole system, start at [payment-platform](https://github.com/shoelfikar/payment-platform).

The service has a gRPC server on port 9090. It accepts calls with mTLS. `gateway-service` may only read and change the settings and read the audit log, and `payment-service` may call everything else.

## Providers and methods

"Verified" means that a sandbox completed the payment or the refund, from the create request to the final status. "Not verified" means that the code follows the documentation of the provider, but no sandbox completed it.

| Method | Xendit | Midtrans | DOKU |
|---|---|---|---|
| QRIS | Verified | Not verified | Not verified |
| BCA virtual account | Verified | Verified | Verified |
| OVO | Verified | Not verified | Verified |
| DANA | Verified | Not verified | Verified |
| ShopeePay | Verified | Not verified | Verified |
| Refund of QRIS | Verified | Not verified | Not available |
| Refund of DANA | Verified | Not verified | Verified |
| Refund of ShopeePay | Verified | Not verified, whole amount only | Verified |

Virtual accounts and OVO have no refunds.

## Configuration

| Variable | Content |
|---|---|
| `CREDENTIALS_KEY` | Required. It encrypts the credentials in the database. Use 32 random bytes in base64, such as from `openssl rand -base64 32` |
| `XENDIT_SECRET_KEY` | Required until it is stored. It must start with `xnd_development_`, or the service does not start |
| `MIDTRANS_SECRET_KEY` | Optional. It must start with `SB-Mid-server-` |
| `MIDTRANS_BI_SNAP_CLIENT_ID`, `MIDTRANS_BI_SNAP_CLIENT_SECRET`, `MIDTRANS_BI_SNAP_PARTNER_ID`, `MIDTRANS_PRIVATE_KEY` | Optional, for DANA at Midtrans, which is not verified. Set all four or none |
| `DOKU_CLIENT_ID`, `DOKU_SECRET_KEY`, `DOKU_PRIVATE_KEY` | Optional. Set all three or none |
| `DOKU_QRIS_MERCHANT_ID`, `DOKU_QRIS_TERMINAL_ID` | Optional, for QRIS at DOKU, which is not verified. Set both or none |
| `PROVIDERS_QRIS`, `PROVIDERS_VA`, `PROVIDERS_OVO`, `PROVIDERS_DANA`, `PROVIDERS_SHOPEEPAY` | The order of the providers for each method, such as `doku,xendit`, for the first start. The default is `xendit` |
| `DATABASE_URL` | The address of the database `payment_provider`, with the user of the same name |
| `TLS_DIR` | The folder with `tls.crt`, `tls.key`, and `ca.crt` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | The receiver of the traces, such as `http://jaeger:4317`. If it is empty, no trace is sent |

Write a private key as PKCS #8 in one line of base64, without the first and the last line of the PEM file.

### Stored credentials

The service stores the credentials of a provider in the table `provider_credentials` when it first starts with them. It encrypts them with AES-256-GCM. The stored credentials count from then on, and you can remove the variables of that provider from this service.

If the environment has other credentials than the database, the service writes a warning and uses the stored ones. To replace them, set all variables of the provider and run this command:

```bash
provider-service credentials store
```

The command replaces the credentials of every provider that has some in the environment. It stores nothing if one of them is refused. Restart the service afterwards.

If `CREDENTIALS_KEY` is lost or must change, set a new key and the credentials of every provider, and run the same command. Without the right key, the service does not start.

### Settings of the providers

The table `method_routes` has the order of the providers for each method, and one switch for payments and one for refunds per provider. The first start fills it from the `PROVIDERS_` variables, and switches on the providers that they name. After that, only `UpdateRoutes` changes it, and the variables do nothing.

- A new attempt goes to the first provider in the order that has payments switched on.
- A provider without credentials for the method is skipped, and cannot be switched on. The service writes each skipped provider to the log when it starts.
- Refunds of virtual accounts, of OVO, and of QRIS at DOKU cannot be switched on.
- A change counts at once, without a restart. If two admins change the same method, the last change counts.

The settings apply only to new attempts and new refunds. Older attempts stay at their provider, so do not remove the credentials of a provider that still has open payments.

### Audit log

The table `audit_logs` has every change of the settings and of the stored credentials. The service writes each entry in the same transaction as the change.

- A change of the settings has the ID of the admin, the old values, and the new values of the method.
- A change of credentials has the name of each credential and what happened to it, but never a value. These entries have no admin, because the credentials change only on the server.
- The values of the first start, and a change that stores the same values again, make no entry for the settings.

The credentials of DOKU and of BI-SNAP do not show whether they are live. The sandbox addresses are therefore fixed in the code.

The service applies new files in `migrations/` when it starts. `make databases` in payment-platform creates the database and the user.

## What the caller must know

**The service sends each create request and each refund once.** It never repeats them by itself. The answer has one of these outcomes:

| Outcome | Meaning |
|---|---|
| `OUTCOME_CONFIRMED` | The provider has the transaction |
| `OUTCOME_REJECTED` | The provider refused it |
| `OUTCOME_NOT_SENT` | The request did not reach the provider |
| `OUTCOME_AMBIGUOUS` | The provider may have it. Search for it before you create another one |

A timeout, a broken connection, and a 5xx status are `OUTCOME_AMBIGUOUS`. So is a refusal that says that the reference or the key was already used.

**Store the `provider_key` before you send a request.** DOKU can give the money back again for a refund with another key.

## Xendit

- A QR code and a virtual account end at the `expires_at` of the request.
- A link for DANA or ShopeePay ends 30 minutes after it was made. The time is from our sandbox tests, because Xendit ignores the requested time and does not report its own. The [DANA documentation](https://docs.xendit.co/docs/dana) says 24 hours, so check the time again before you use live keys.
- An OVO request ends after 15 minutes, according to the [OVO documentation](https://docs.xendit.co/docs/ovo). The sandbox pays every OVO request at once, so the tests could not measure the time.
- `customer_phone` must start with `+62`.
- Xendit needs its own payment ID for a refund. It may not exist yet in the first moments after a payment.
- The refusals `REFUND_IN_PROGRESS` and `INELIGIBLE_TRANSACTION` are `OUTCOME_AMBIGUOUS`, because Xendit also sends them for refunds that it made.

## Midtrans

- Most refusals arrive with HTTP 200. The service reads the `status_code` in the body instead.
- The codes 202 and 406 are `OUTCOME_AMBIGUOUS`, because the transaction may exist.
- A search for a QRIS payment does not return its QR code.
- DANA uses [BI-SNAP](https://docs.midtrans.com/reference/direct-debit-api-gopay), which has its own address and credentials. Without them, DANA never goes to Midtrans.

The sandbox completed only payments by virtual account. Its simulator refuses to pay QRIS. OVO, DANA, and ShopeePay are not active in our sandbox account. No refund succeeded there.

## DOKU

- Virtual accounts, DANA, and ShopeePay use the [SNAP API](https://docs.doku.com/developers/accept-payments/direct-api/snap/integration-guide/e-wallet/dana.md). Their transaction ID is the `X-EXTERNAL-ID` of our request, which is the `provider_key`.
- The code 409, and the code `4042718`, are `OUTCOME_AMBIGUOUS`, because the `reference_id` already has a payment.
- The sandbox refuses a DANA or ShopeePay payment of exactly Rp20,000,000, and an OVO payment of more than Rp10,000,000.
- A refund of more than the remaining money is refused with 403.

### Payments that DOKU calls a success

For DANA and ShopeePay, the sandbox can report `SUCCESS` for a payment that nobody paid, after its time is over. The service therefore also reads the `service_code` of the [non-SNAP status API](https://docs.doku.com/developers/get-started-with-doku-api/check-status-api/non-snap.md).

- The codes 56 and 58 count as paid.
- The code 55 does not count as paid, and goes only to the log. In our tests it appeared for unpaid payments, but also for two payments that were paid through a second link. Check such a payment by hand.

The meaning of these codes comes from 21 sandbox payments, not from the documentation. Ask DOKU about it before you use live credentials.

### OVO

OVO uses the [non-SNAP API](https://docs.doku.com/developers/accept-payments/direct-api/non-snap/e-wallet/ovo-push-payment.md). DOKU answers only after the customer acts, or after about 70 seconds, so the service waits up to 90 seconds.

DOKU also writes `FAILED` when OVO gave no answer. The service therefore reads the `response_code`:

| Code | Result |
|---|---|
| 00 | Paid |
| 13, 14, 17, 56, 58, 61, 63, 64, 65, 67 | Refused. The sandbox tests cover only 14 and 61 |
| 68, and every other code | Unknown, because the customer may have paid |

### QRIS

QRIS needs the two IDs that DOKU gives after the registration. Without them, QRIS never goes to DOKU. A search needs the transaction ID of DOKU, so the service cannot find a payment whose create answer got lost.

## Develop

```bash
make test
make lint
make vuln
docker build -t provider-service .
```
