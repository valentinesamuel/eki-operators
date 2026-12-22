# eki-operators

Kubernetes operators that run **Eki**, a platform that gets small Nigerian online sellers ready to accept payments, and then runs everything around those payments for them.

> Eki is a fictional company. This is a portfolio project: the business is designed to be realistic, and the operators are built the way a production team would build them.

## The business

Eki sits on top of a licensed payment provider, such as Paystack or Flutterwave. **The provider moves the money. Eki never holds or moves funds.** Eki signs merchants up, sets everything up for them, delivers their payment notifications, rotates their keys and keeps their records.

The closest real-world comparisons are Bumpa and Shopify Payments: they bring the shops and the tools, and a payment company underneath moves the money.

The name is Edo for "market", as in *Ekioba*.

### Who's who

| Party | Real-life example | What they do |
| --- | --- | --- |
| **Eki** | Bumpa, Shopify Payments | Onboards merchants, delivers signed payment notifications, rotates API keys, keeps statements |
| **Merchant** | A Lagos bakery, a boutique, an Instagram shop | Sells online and needs to know the moment it has been paid |
| **Payment provider** | Paystack, Flutterwave | Licensed. Runs KYC and the checkout page, moves the money, issues API keys |
| **Customer** | Someone buying a cake | Pays on the provider's checkout page |
| **Banks and card networks** | GTBank, Visa, Verve | Move the money, under the provider |

### Products

| Product | What the merchant gets |
| --- | --- |
| **Payment notifications** | A signed webhook to their server the moment a customer pays (HMAC-SHA256 in an `X-Signature` header) |
| **API keys and the merchant API** | Keys that rotate automatically every 30 days, with an overlap window so nothing breaks. The merchant API reports their status and lists their statements |
| **Monthly statements** | Payment records kept in their own storage bucket, retained for years and never deleted |

### How Eki makes money

Monthly plans: **Starter**, **Growth** and **Enterprise**. A bigger plan buys more capacity. The provider charges its own fee on each payment, separately.

### Where the money goes

```mermaid
flowchart LR
    C[Customer] -- "pays ₦5,000" --> P[Payment provider]
    P -- "settles, minus its fee" --> B[Merchant's bank]
    P -. "charge succeeded" .-> R
    subgraph Eki
        O[Operator] 
        R[Relay]
    end
    O -. "account, KYC, keys" .-> P
    R -. "signed notification" .-> S[Merchant's server]
    O -. "statements" .-> S3[(Statements bucket)]
```

Solid lines are money. Dotted lines are messages. Eki is never on the money path.

### KYC

KYC ("know your customer") checks that a merchant is a real, legal business before it can receive money. The **provider** runs it, because it is the licensed party that pays money out. Eki opens the merchant's account at the provider, then checks every 30 seconds for the result. Until KYC is approved, the merchant gets no notifications, no keys and no bucket.

## What this repo holds

One git repo, one kubebuilder project per business area. Each project builds its own operator binary, with its own permissions and release cycle.

```
eki-operators/
├── payments-operator/     # Merchant onboarding today; payouts, disputes, refunds later
├── storefront-operator/   # planned: merchant-facing extras
└── platform-operator/     # planned: internal tools for Eki's own teams
```

New kinds in the same business area are added to the existing project (`kubebuilder create api`). Unrelated work gets its own project.

### payments-operator

API group `payments.valentinesamuel.github.io`, version `v1alpha1`.

One cluster-scoped `Merchant` resource onboards a business end to end:

```yaml
apiVersion: payments.valentinesamuel.github.io/v1alpha1
kind: Merchant
metadata:
  name: lagos-bakery
spec:
  displayName: Lagos Bakery Ltd
  country: NG
  settlementCurrency: NGN
  plan: Starter
  webhook:
    url: https://api.lagosbakery.ng/webhooks
  apiKeys:
    rotationDays: 30
    overlapHours: 24
```

| The operator creates | Where | On offboarding |
| --- | --- | --- |
| Namespace `merchant-<name>` and a ResourceQuota sized by plan | Cluster | Deleted by garbage collection |
| Webhook relay (Deployment, Service, signing Secret), scaled to 0 until KYC passes | Merchant namespace | Deleted with the namespace |
| Payment-provider account | Provider | Closed by a finalizer |
| API keys (current and previous) | Provider and merchant namespace | Revoked by the finalizer |
| Statements bucket | S3 | **Always kept** |

The merchant's phase (`KYCReview`, `Active`, `Rejected`, `Suspended`) is recalculated on every reconcile from the provider's answers and the spec. `spec.suspended: true` freezes a merchant without deleting anything.

#### Design notes

- **Idempotency keys.** Every create call to the provider carries the Merchant's UID, or a per-rotation key, so a retry never opens a second account or leaves an orphaned API key.
- **Finalizer-ordered offboarding.** Stop traffic, revoke keys, close the account, then let Kubernetes delete the rest.
- **Two guards on financial records.** The code has no path that deletes a bucket, and the operator's IAM identity has no delete permission.
- **One relay per merchant is a teaching choice.** Most real platforms run one shared relay: a queue of events, a pool of workers, and a row per merchant holding its secret and URL. That is far cheaper than one mostly idle pod per merchant. Dedicated relays exist mainly for large enterprise customers or for compliance rules that demand hard separation. This repo uses one per merchant because it exercises the operator patterns: owned workloads, generated Secrets, scaling on state.
- **Simulated outside world.** `hack/` holds a fake payment provider (`fakeprovider`, with KYC delays, freezing, key issuing and an optional flaky mode), the `relay`, a `sink` that plays the merchant's server, and `send-event.sh`, which plays a customer's payment.

#### Not built here

- The router that receives the provider's webhooks and forwards each one to the right merchant's relay. In development, `send-event.sh` posts to a relay directly.
- Checkout and payment links. Customers pay on the provider's checkout page.

## Tech

Go, kubebuilder (v4) and controller-runtime, k3d for local clusters, aws-sdk-go-v2 for S3, LocalStack or an AWS playground for S3 in development.

## Local development

```bash
k3d cluster create eki-cluster --agents 1
cd payments-operator
make manifests generate install
make run
kubectl apply -f config/samples/
```

## Roadmap

- [x] Phase 0: tools, cluster, empty operator
- [x] Phase 1: `Merchant` CRD; the operator writes `Pending`
- [x] Phase 2: namespace and quota per merchant
- [x] Phase 3: relay, sink and `send-event.sh`, by hand
- [x] Phase 4: the operator runs the relay
- [x] Phase 5: one provider account per merchant, with a finalizer
- [x] Phase 6: KYC, Active, Rejected, Suspended
- [ ] Phase 7: rotating API keys
- [ ] Phase 8: statements bucket on S3
- [ ] Phase 9: merchant API
- [ ] envtest suite and CI running `make test`

## Not legal advice

Eki is designed never to hold customers' funds, which is why it can rely on the provider's licence. Whether a real launch would need its own licence depends on Central Bank of Nigeria rules.