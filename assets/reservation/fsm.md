# Client asset reservation purchase

The client uses named actions and `OnRecover`, as in static-address Loop In.
Tests use the real SQLite store with node doubles, not real asset transfers.

```mermaid
stateDiagram-v2
    RequestQuote --> ProbeRoutes: exact quote saved
    RequestQuote --> QuoteFailed: invalid quote or one-minute deadline
    RequestQuote --> QuoteRejected: server refuses funding admission
    ProbeRoutes --> AwaitApproval: main probe succeeded or explicitly skipped
    AwaitApproval --> PayPrepay: exact quote and limits approved
    PayPrepay --> WaitForDelivery: local payment settled
    WaitForDelivery --> VerifyReservation: outpoint and proof available
    VerifyReservation --> Ready: local proof and chain checks pass
    Ready --> Expired: execution cutoff reached
    VerifyReservation --> Expired: delivered or recovered after the cutoff
    RequestQuote --> CancelPrepay: canceled or expired quote
    ProbeRoutes --> CancelPrepay: probe failure, timeout, or expired quote
    AwaitApproval --> CancelPrepay: canceled or expired quote
    PayPrepay --> CancelPrepay: canceled or terminal failed payment
    CancelPrepay --> CancelPrepay: repeated cancellation
    CancelPrepay --> QuoteRejected: funding refused and local payment resolved
    CancelPrepay --> Canceled: server canceled and local payment resolved
    CancelPrepay --> WaitForDelivery: payment settled instead
```

An `OutOfRange` quote refusal ends in `QuoteRejected` before any probe or
payment. This terminal state is saved, excluded from active lists and restart
recovery, and cannot resume when inventory returns. The CLI reports
`cannot initiate swap: rpc error: code = OutOfRange desc = amount above current maximum`.
A new attempt requires a fresh purchase ID. Transient quote RPC errors and missing quotes retry for at most one minute
from persisted purchase creation. Invalid quotes end immediately in
`QuoteFailed`, before any probe or payment. An invoice dated ahead of the
local clock is not invalid: the server repeats its saved quote, so the same
deadline retries it until the clock has passed the invoice timestamp. That state is terminal and excluded
from recovery; server invoices expire independently. A restart cannot reset
the quote deadline.
The same terminal state and CLI error represent a later funding refusal: the
server must confirm cancellation with `funding_unavailable`, and the client
must first resolve its own payment. An in-flight held prepay stays tracked and
is never resent or treated as canceled solely because of server status.
New servers hold the prepay while preparing funding and settle after Bitcoin
publication. The client requires local settlement before delivery verification.

On startup the manager sends `OnRecover` for each active purchase. After
a bounded action pass, the waiting action supplies its wake-up source.
Approval waits for a command or quote expiry, an in-flight prepay waits
for a terminal LND payment update, and a verified output waits for a
block or spend. Commands and shutdown interrupt the active subscription.
A disconnected stream is reopened after backoff and checked against the
saved purchase. Quote availability and proof export use bounded retries
because the server exposes their status through unary RPCs.

Every state accepts `OnRecover`. `AwaitApproval` waits for explicit consent.
The transition to `PayPrepay` saves the prepay routing cap and `SkipProbe` in
the same transaction; that state records consent. If the write fails, recovery
waits for approval again. If it succeeds, recovery resumes payment with those
saved choices. Before sending, save the exact payment hash, paying node,
and LND request. Look up that payment first on every recovery. A timeout or a
different paying node must never be reported as payment-not-found. A terminal
failed payment is canceled, not paid again. Settlement resumes delivery even
after quote expiry or a lost cancellation reply.

Entry writes precede actions. If a write fails, make no further node call and
reload the durable record before the next event. No observer notification can
substitute for a committed state. Normal approval requires a successful main
probe. Before approval, `SkipProbe` preserves the preference to skip automatic
probing across restarts. Approval must explicitly set it again to permit payment
without a successful probe. Recovery tracks the single saved probe payment
and cancellation. A failed probe cancels the unpaid purchase. A new attempt
uses a fresh purchase ID; recovery never replaces or revives the old quote.
Quote validation and payment limits remain mandatory. Each invoice must match
its own RFQ; the prepay and probe may use different rates. Approval displays
the exact BTC prepay and implied prepay/probe prices.

Server status is only a delivery hint. A paid purchase keeps waiting for
delivery, but it notifies the operator once per live FSM when no delivery
arrives within `DeliveryAlertDelay` of prepay settlement, or as soon as the
server reports it `EXPIRED` or `NEED_ADMIN`. Waiting continues afterward, so a
late delivery still completes the purchase. Before asking tapd, compare the
proof's anchor block with the local node's block at that height. tapd reports
an unverifiable proof and an invalid one alike, so a node that has not reached
the anchor block yet retries instead of parking a paid purchase; a different
block at that height is definitive. Verify the full exported proof with
tapd and the shared deposit kit, then check exact output, local keys, amount,
three required confirmations, known spends, and the original CSV clock.
Spend and expiry tracking follow Instant Out's LND notifications. Recovery
restores the watches and fully verifies the saved proof once. Routine Ready
checks refresh chain state without repeating tapd proof verification. A watch
interval ending without a block is normal, not an error. No wallet history or
synchronous unspent assertion is required.
Client `Ready` means verified and before the execution cutoff, including
after late recovery. Server delivery must precede the execution cutoff,
without an additional minimum window. A delivery first verified at or after
the cutoff goes directly to `Expired`, and a `Ready` reservation expires when
the cutoff is reached. A spend observed before CSV maturity still needs
attention. A later swap must still enforce the saved execution cutoff and its
own claim margin.

Genuine inconsistencies enter `NeedAdminAttention` and notify the operator.
A temporary paying-node RPC failure before probe dispatch retries the same
quote until expiry. Later temporary failures of the probe lookup, its
dispatch, or the server status read also keep the purchase and retry while
the probe deadline and the quote allow. Every pass looks up the saved probe
before dispatching, so a retry cannot send it twice. A definitive mismatch between the delivered proof and
the active chain removes readiness and its advertised deadlines. Real node adapters and
runtime registration remain separate steps; no RPC or CLI is enabled here.

ProbeRoutes persists its node, request, and deadline before `SendPaymentV2`.
It validates the server receipt/cancellation report and the local payment-level
`FAILURE_REASON_INCORRECT_PAYMENT_DETAILS` before saving success. Live
`SendPaymentV2` and recovery `TrackPaymentV2` updates supply the route fee,
which is saved before failed attempts can be pruned. Missing route history
leaves the estimate unavailable and does not invalidate successful delivery. Failure or timeout enters `CancelPrepay`, which
requests cancellation before waiting for the local probe payment to resolve.
Explicit skip releases just the probe invoice before approval. Successful
probes also release their hold invoice; they never settle.
Recovery checks completed probe evidence before applying the probe deadline,
but an expired purchase quote still cancels. Check the deadline after status
lookups and immediately before dispatch so slow RPCs cannot start a late probe.
