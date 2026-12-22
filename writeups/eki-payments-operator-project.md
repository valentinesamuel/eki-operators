# Eki payments-operator: onboarding a merchant with one YAML file

*A Kubernetes operator, built with Go and kubebuilder, that takes a small online business from "signed up" to "ready to take payments" and back out again, without anyone running a checklist by hand.*

**Stack:** Go · kubebuilder v4.16 · controller-runtime v0.25 · k3d · aws-sdk-go-v2 · LocalStack (S3) · Taskfile

**Status:** Phases 0 to 8 done. Phase 9 (a merchant-facing API) and an envtest suite with CI are next.

---

## Contents

1. [The short version](#the-short-version)
2. [The business behind it](#the-business-behind-it)
3. [Architecture](#architecture)
4. [The Merchant resource](#the-merchant-resource)
5. [How one reconcile works](#how-one-reconcile-works)
6. [Building it, phase by phase](#building-it-phase-by-phase)
7. [Design decisions](#design-decisions)
8. [Deep dive: rotating API keys](#deep-dive-rotating-api-keys)
9. [Developer workflow](#developer-workflow)
10. [Loose ends I fixed, and what's next](#loose-ends-i-fixed-and-whats-next)

---

## The short version

You apply this:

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
    url: http://sink.default.svc.cluster.local/events
```

The operator then, without further input:

- creates an isolated namespace `merchant-lagos-bakery` with a resource quota sized by plan
- deploys a webhook relay with its own randomly generated signing secret, kept at 0 replicas until KYC passes
- opens an account at the payment provider, using an idempotency key so a retry never opens a second one
- checks the provider for the KYC result every 30 seconds
- once approved, issues API keys, rotates them on schedule with an overlap window, creates a versioned, private S3 bucket for statements, and scales the relay up
- when the Merchant is deleted, offboards in order: stops traffic, revokes keys, closes the account, and tags the statements bucket as offboarded without ever deleting it

---

## The business behind it

I wanted a project with a believable reason to exist, so I invented a company.

**Eki** (Edo for "market", as in *Ekioba*) gets small Nigerian online sellers ready to accept payments, then runs everything around those payments for them. Eki sits on top of a licensed payment provider such as Paystack or Flutterwave. **The provider moves the money. Eki never holds or moves funds.** The closest real-world comparisons are Bumpa and Shopify Payments.

> Eki is fictional. This is a portfolio project: the business is designed to be realistic, and the operator is built the way a production team would build one.

### Who's who

| Party | Real-life example | In this project | What they do |
| --- | --- | --- | --- |
| **Eki** | Bumpa, Shopify Payments | The operator | Onboards merchants, delivers signed payment notifications, rotates keys, keeps statements |
| **Merchant** | A Lagos bakery, an Instagram shop | A `Merchant` object, `lagos-bakery` | Sells online and needs to know the moment it has been paid |
| **Payment provider** | Paystack, Flutterwave | `fakeprovider` | Licensed. Runs KYC, moves money, issues API keys |
| **Customer** | Someone buying a cake | `send-event.sh` | Pays on the provider's checkout page |
| **Merchant's server** | `api.lagosbakery.ng` | `sink` | Receives Eki's notifications and checks the signature |

### Money vs messages

![Eki only sends messages; the provider and the banks move the money](images/money-vs-messages.png)

The same thing as a mermaid diagram (solid lines are money, dotted lines are messages):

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

Eki is never on the money path. That one rule shaped most of the design.

### KYC in one paragraph

KYC ("know your customer") checks that a merchant is a real, legal business before it can receive money. The **provider** runs it, because it's the licensed party paying money out. Eki opens the merchant's account at the provider and then waits. Until KYC is approved the merchant gets no relay traffic, no API keys and no bucket. In this project the fake provider approves an account after a delay (`KYC_DELAY`, 20 seconds by default in my version) and rejects any business whose name contains "reject".

---

## Architecture

```mermaid
flowchart TB
    subgraph cluster["k3d cluster: eki-cluster"]
        direction TB
        OP["payments-operator<br/>(MerchantReconciler)"]
        API[(Kubernetes API<br/>Merchant CRD)]
        subgraph def["namespace: default"]
            FP["fakeprovider<br/>accounts · KYC · keys"]
            SINK["sink<br/>plays the merchant"]
        end
        subgraph mns["namespace: merchant-lagos-bakery"]
            Q["ResourceQuota 'plan'"]
            WS["Secret webhook-signing"]
            AK["Secret api-keys"]
            RD["Deployment + Service 'relay'"]
        end
    end
    S3[("S3 / LocalStack<br/>valentinesamuel-stmts-lagos-bakery")]
    SE["send-event.sh<br/>plays the customer"]

    API -- watch --> OP
    OP -- "create/update, owner refs" --> mns
    OP -- "HTTP + Idempotency-Key" --> FP
    OP -- "aws-sdk-go-v2" --> S3
    SE -- "POST /events" --> RD
    RD -- "HMAC-SHA256 in X-Signature" --> SINK
    WS -. mounted as env .-> RD
```

### What one Merchant creates

| The operator creates | Where | Created when | On offboarding |
| --- | --- | --- | --- |
| Namespace `merchant-<name>` + ResourceQuota by plan | Cluster | Immediately | Deleted by garbage collection (owner reference) |
| Relay Deployment + Service + `webhook-signing` Secret | Merchant namespace | Immediately, relay at 0 until Active | Deleted with the namespace |
| Payment-provider account | `fakeprovider` | Immediately; KYC starts | Closed by the finalizer |
| API keys (current + previous) in `api-keys` Secret | Provider + merchant namespace | After KYC approval | Revoked by the finalizer |
| Statements bucket | S3 (LocalStack) | After KYC approval | **Always kept** |

### Repository layout

```
eki-operators/
├── README.md
└── payments-operator/
    ├── api/v1alpha1/merchant_types.go        # spec, status, validation markers
    ├── cmd/main.go                           # manager setup, wiring clients into the reconciler
    ├── internal/controller/
    │   ├── merchant_controller.go            # Reconcile, ensureKeys, offBoard, SetupWithManager
    │   ├── phases.go                         # ensureNamespace / Quota / SigningSecret / Relay / Account
    │   └── helpers.go                        # setCond, annTime, annInt, bucketName
    ├── internal/provider/client.go           # provider.Client interface + HTTP client
    ├── internal/storage/s3.go                # Statements interface (no Delete) + S3 implementation
    ├── hack/                                 # relay, sink, fakeprovider, send-event.sh
    └── Taskfile.yml                          # my shortcuts for the dev loop
```

Splitting each step into its own `ensureX` function keeps `Reconcile` readable as a list of steps.

---

## The Merchant resource

The CRD is cluster-scoped. That matters: a cluster-scoped object can own both cluster-scoped objects (the namespace) and namespaced ones (the relay), but a namespaced object can't own a namespace. So `Merchant` has to be cluster-scoped for garbage collection to work.

```go
// MerchantSpec defines the desired state of Merchant
type MerchantSpec struct {
	// Freezes the merchant without doing anything
	// +optional
	Suspended bool `json:"suspended,omitempty"`

	// Legal name shown on statements.
	// +kubebuilder:validation:MinLength=1
	DisplayName string `json:"displayName"`

	// ISO 3166-1 alpha-2 country code, e.g. NG.
	// +kubebuilder:validation:Pattern=`^[A-Z]{2}$`
	Country string `json:"country"`

	// ISO 4217 settlement currency, e.g. NGN.
	// +kubebuilder:validation:Pattern=`^[A-Z]{3}$`
	SettlementCurrency string `json:"settlementCurrency"`

	// +kubebuilder:validation:Enum=Starter;Growth;Enterprise
	// +kubebuilder:default=Starter
	// +optional
	Plan string `json:"plan,omitempty"`

	Webhook WebhookSpec `json:"webhook"`

	// +kubebuilder:default={}
	// +optional
	APIKeys APIKeySpec `json:"apiKeys,omitempty"`
}
```

The validation that happens **before my code ever runs**:

| Rule | How | Why |
| --- | --- | --- |
| Name at most 54 characters | CEL: `size(self.metadata.name) <= 54` | `merchant-` + name must fit the 63-character namespace limit |
| Webhook must be HTTPS | CEL: `self.startsWith('https://') \|\| self.contains('.svc.cluster.local')` | No plain-HTTP delivery to the outside world; in-cluster allowed for testing |
| Currency/country format | `Pattern` markers | `ngn` is rejected by the API server, not by the operator |
| Plan | `Enum` + `default=Starter` | The quota table only knows three plans |
| Key rotation defaults | `default={}` on the struct, `default=30` / `default=24` inside | Inner defaults apply even when `apiKeys` is left out |

```go
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=mer
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Plan",type=string,JSONPath=`.spec.plan`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 54",message="name must be at most 54 characters"
```

---

## How one reconcile works

Reconcile is told *which* merchant changed, never *what* changed. Every run rebuilds the whole picture from scratch and nudges the world towards the spec. Every step is idempotent, so running it once or a hundred times gives the same result.

```mermaid
flowchart TD
    A[Get Merchant] -->|not found| Z[Done]
    A --> B{deletionTimestamp set?}
    B -- yes --> OFF[offBoard]
    B -- no --> C{finalizer present?}
    C -- no --> C1[Patch: add finalizer] --> D
    C -- yes --> D[ensureNamespace + ensureQuota]
    D --> E[ensureSigningSecret]
    E --> F[ensureAccount]
    F -->|404 for an ID we hold| FAIL["Phase = Failed<br/>relay to 0<br/>no requeue: a human decides"]
    F --> G{KYC / spec}
    G -- pending --> K["KYCReview<br/>relay 0, requeue 30s"]
    G -- rejected --> R["Rejected<br/>relay 0, no requeue"]
    G -- "approved + suspended" --> S["Suspended<br/>freeze account, relay 0"]
    G -- approved --> AC["Active<br/>unfreeze, relay 1"]
    S --> BK[ensure statements bucket]
    AC --> BK
    BK --> KEYS{Active?}
    KEYS -- yes --> EK["ensureKeys<br/>requeue = min(10m, next key event)"]
    KEYS -- no --> RL
    EK --> RL[ensureRelay with replicas]
    K --> RL
    R --> RL
    RL --> ST["set conditions, Status().Update<br/>return RequeueAfter"]
```

### The phase machine

The phase is never stored as a fact. It's recalculated on every run from the provider's answer and the spec.

```mermaid
stateDiagram-v2
    [*] --> KYCReview: account created
    KYCReview --> KYCReview: poll every 30s
    KYCReview --> Active: KYC approved
    KYCReview --> Rejected: KYC rejected
    Active --> Suspended: spec.suspended = true
    Suspended --> Active: spec.suspended = false
    Active --> Failed: provider lost the account
    Rejected --> [*]
    KYCReview --> Offboarding: deleted
    Active --> Offboarding: deleted
    Suspended --> Offboarding: deleted
    Offboarding --> [*]: keys revoked, account closed,<br/>bucket kept
```

![Only KYC unlocks Active; every deletion goes through offboarding](images/merchant-lifecycle.png)

| Provider says | Spec says | Phase | Relay | Requeue |
| --- | --- | --- | --- | --- |
| `kyc: pending` | anything | `KYCReview` | 0 | 30s poll |
| `kyc: rejected` | anything | `Rejected` | 0 | none: a human decides |
| `kyc: approved` | `suspended: true` | `Suspended` (account frozen) | 0 | 10 min drift check |
| `kyc: approved` | `suspended: false` | `Active` (account unfrozen) | 1 | min(10 min, next key event) |
| 404 for an ID we hold | anything | `Failed` + `ProviderAccountMissing` | 0 | none: a human decides |

The real switch from `merchant_controller.go`:

```go
replicas, requeue := int32(0), 10*time.Minute
switch {
case acct.KYC == "pending":
	m.Status.Phase, requeue = "KYCReview", 30*time.Second
case acct.KYC == "rejected":
	m.Status.Phase, requeue = "Rejected", 0
case m.Spec.Suspended:
	m.Status.Phase = "Suspended"
	if !acct.Frozen {
		err = r.Provider.SetFrozen(ctx, acct.ID, true)
	}
default:
	m.Status.Phase, replicas = "Active", 1
	if acct.Frozen {
		err = r.Provider.SetFrozen(ctx, acct.ID, false)
	}
}
```

Three things I like about this block: Reconcile never sleeps (waiting is always `RequeueAfter`), it checks `acct.Frozen` before calling the provider so it isn't chatty, and a missing account is *not* silently recreated.

### What the return value means

| Return | The work queue does | Used for |
| --- | --- | --- |
| `ctrl.Result{}, nil` | Forgets the merchant until the next event | Rejected merchants |
| `ctrl.Result{RequeueAfter: d}, nil` | Re-adds it after `d`, not counted as a failure | KYC polling, next key event, drift check |
| `ctrl.Result{}, err` | Retries with growing backoff | Provider or S3 down |

---

## Building it, phase by phase

The project was planned in small phases, each adding exactly one new operator idea. Here's what each one added and how I checked it.

| Phase | Built | The one new idea |
| --- | --- | --- |
| 0 | Tools, cluster, empty operator | The generate → install → run loop |
| 1 | A Merchant the operator notices | CRD, spec/status, the reconcile loop |
| 2 | Namespace + quota per merchant | Owner references and garbage collection |
| 3 | Relay, sink, `send-event.sh` by hand | Understand the event path before automating it |
| 4 | The operator runs the relay | Managed workloads and generated Secrets |
| 5 | A provider account per merchant | External resources, idempotency keys, finalizers |
| 6 | KYC, Active, Rejected, Suspended | A phase machine driven by `RequeueAfter` |
| 7 | Rotating API keys | Reconciling on time, not on change |
| 8 | Statements bucket on S3 | Cloud resources that are never deleted |

### Phase 0: tools and an empty operator

```bash
brew install go kubectl k3d kubebuilder awscli
k3d cluster create eki-cluster --agents 1

kubebuilder init --domain valentinesamuel.github.io \
  --repo github.com/valentinesamuel/eki-operators/payments-operator
kubebuilder create api --group payments --version v1alpha1 --kind Merchant --namespaced=false

make manifests generate install
make run
```

A single log line in the scaffolded Reconcile proved the loop fires on create, on delete, and on startup for objects created while the operator was stopped. That last one is the level-triggered model in action: the operator catches up on what it missed.

### Phase 1: the operator writes `Pending`

```go
var m paymentsv1alpha1.Merchant
if err := r.Get(ctx, req.NamespacedName, &m); err != nil {
	return ctrl.Result{}, client.IgnoreNotFound(err) // deleted: nothing to do
}
log.Info("reconciling merchant", "name", m.Name, "plan", m.Spec.Plan)

m.Status.Phase = "Pending"
m.Status.ObservedGeneration = m.Generation
return ctrl.Result{}, r.Status().Update(ctx, &m)
```

### Phase 2: namespace and quota, cleaned up for free

```go
func (r *MerchantReconciler) ensureNamespace(ctx context.Context, m *paymentsv1alpha1.Merchant, ns string) error {
	newNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, newNamespace, func() error {
		if newNamespace.Labels == nil {
			newNamespace.Labels = map[string]string{}
		}
		newNamespace.Labels[merchantLabel] = m.Name
		newNamespace.Labels["pod-security.kubernetes.io/enforce"] = "restricted" // tenant isolation
		return controllerutil.SetControllerReference(m, newNamespace, r.Scheme)
	})
	return err
}
```

`CreateOrUpdate` reads the object, runs the function to set the fields I care about, and then creates, updates, or does nothing. `SetControllerReference` is the "I belong to this merchant" tag: delete the Merchant and Kubernetes garbage-collects the namespace with no cleanup code from me. `Owns(&corev1.ResourceQuota{})` means editing the quota by hand wakes the operator, which sets it straight back.

| Plan | CPU requests | Memory requests | Pods |
| --- | --- | --- | --- |
| Starter | 1 | 1Gi | 5 |
| Growth | 4 | 4Gi | 20 |
| Enterprise | 16 | 16Gi | 100 |

```bash
$ kubectl get ns merchant-lagos-bakery -o jsonpath='{.metadata.ownerReferences}'
# → kind: Merchant, controller: true
```

### Phase 3: the event path, by hand

No operator code at all in this phase. I wrote three tiny programs and wired them together with plain YAML so I'd understand exactly what Phase 4 automates.

![Event path: send-event to relay to sink](images/event-path.png)

The relay's whole job, from `hack/relay/main.go`:

```go
// 2. Press the wax seal: HMAC-SHA256 of the exact bytes.
mac := hmac.New(sha256.New, secret)
mac.Write(body)
sig := hex.EncodeToString(mac.Sum(nil))

// 3. Deliver to the merchant with the seal in a header.
req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(body))
...
req.Header.Set("X-Signature", sig)
```

The sink recomputes the HMAC and compares it with `hmac.Equal`, which takes the same time whether the first byte or the last byte differs.

`hack/send-event.sh` plays the customer's payment from a throwaway curl pod, so the relay's Service DNS name resolves:

```bash
kubectl run "send-event-$RANDOM" --rm -i --restart=Never --image=curlimages/curl -- \
  curl -sS -X POST "http://relay.${NS}.svc.cluster.local/events" \
  -H 'Content-Type: application/json' \
  -d "{\"type\":\"charge.succeeded\",\"amount\":${AMOUNT},\"currency\":\"NGN\"}" \
  -w '\nrelay answered HTTP %{http_code}\n'
```

One `hack/Dockerfile` builds any of the three programs with `--build-arg PROG=relay|sink|fakeprovider` into a distroless, non-root image. In my version each program has its own `go.mod`.

Tests I ran by hand: correct secret → `signature valid`; wrong secret → `signature INVALID`; sink scaled to 0 → relay answers `502`; relay scaled to 0 → curl can't connect (which is exactly how Phase 6 gates a merchant).

### Phase 4: the operator runs the relay

Everything I wrote by hand in `manual-relay.yaml`, the operator now writes for every merchant. Two details mattered most.

**The signing secret is generated once and then left alone:**

```go
_, err := controllerutil.CreateOrUpdate(ctx, r.Client, newSecret, func() error {
	if len(newSecret.Data["secret"]) == 0 { // only when missing
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		newSecret.Data = map[string][]byte{"secret": []byte(hex.EncodeToString(b))}
	}
	...
	return controllerutil.SetControllerReference(m, newSecret, r.Scheme)
})
```

Most fields are "make it match the spec on every run". A generated secret is "create once, then don't touch", because the merchant has stored a copy. Regenerating it would break every signature check they do.

**The relay must declare resource requests**, or the Phase 2 quota refuses its pods. It also has to pass the namespace's `restricted` Pod Security level:

```go
c.Resources = corev1.ResourceRequirements{ // the phase 2 quota refuses pods without request
	Requests: corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("50m"),
		corev1.ResourceMemory: resource.MustParse("32Mi"),
	},
	Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
}
c.SecurityContext = &corev1.SecurityContext{
	AllowPrivilegeEscalation: ptr.To(false),
	Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
}
```

```go
func (r *MerchantReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&paymentsv1alpha1.Merchant{}).
		Owns(&corev1.Namespace{}). // a change to my namespace wakes me
		Owns(&corev1.ResourceQuota{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.Secret{}).
		Named("merchant").
		Complete(r)
}
```

Deleting the relay Deployment brings it back within seconds. Deleting the signing Secret also brings it back, **but with a new value**, so the sink starts saying `INVALID`. That was the clearest demonstration of why generated secrets need a proper rotation story.

### Phase 5: a provider account, exactly once

Owner references can't reach things outside Kubernetes. Phase 5 needed two new tools: an **idempotency key** and a **finalizer**.

```go
func (r *MerchantReconciler) ensureAccount(ctx context.Context, m *paymentsv1alpha1.Merchant) (provider.Account, error) {
	if id := m.Status.ProviderAccountID; id != "" {
		return r.Provider.GetAccount(ctx, id)
	}
	acc, err := r.Provider.CreateAccount(ctx, string(m.UID), provider.NewAccount{ // UID = idempotency key
		Reference: string(m.UID),
		Name:      m.Spec.DisplayName,
		Country:   m.Spec.Country,
		Currency:  m.Spec.SettlementCurrency,
	})
	if err != nil {
		return acc, err
	}
	m.Status.ProviderAccountID = acc.ID
	return acc, nil
}
```

If the operator crashes after the provider creates the account but before status is saved, the next run calls `CreateAccount` again with the same UID and gets the same account back. The fake provider keeps a `replays` map from idempotency key to created ID to make that true.

The provider client sits behind an interface, so tests can swap in an in-memory fake:

```go
type Client interface {
	CreateAccount(ctx context.Context, idemKey string, in NewAccount) (Account, error)
	GetAccount(ctx context.Context, id string) (Account, error)
	FindByReference(ctx context.Context, ref string) (*Account, error) // nil if none
	CloseAccount(ctx context.Context, id string) error                 // nil if already closed
	SetFrozen(ctx context.Context, id string, frozen bool) error
	CreateKey(ctx context.Context, id, idemKey string) (Key, error)
	RevokeKey(ctx context.Context, id, keyID string) error // nil if already gone
}
```

The finalizer is added **before** anything is created outside the cluster. I use a merge `Patch` rather than `Update`, and treat a conflict as a quiet one-second requeue instead of an error:

```go
if !controllerutil.ContainsFinalizer(&m, offboardFinalizer) {
	// Patch (not Update): no resourceVersion check, so a stale cache can't cause a 409
	patchBase := m.DeepCopy()
	controllerutil.AddFinalizer(&m, offboardFinalizer) // BEFORE anything is created outside
	if err := r.Patch(ctx, &m, client.MergeFrom(patchBase)); err != nil {
		return requeueOnConflict(err)
	}
}
```

### Phase 6: KYC and the phase machine

Covered in [How one reconcile works](#how-one-reconcile-works). What I tested:

- a new merchant sits in `KYCReview` with the relay at 0 and events can't connect
- after the KYC delay it goes `Active`, the relay scales to 1, and events reach the sink
- `displayName: Reject Me Ltd` ends in `Rejected` and the operator stops requeueing it
- `suspended: true` gives `Suspended`, relay at 0, account frozen at the provider; setting it back reverses all three
- restarting the in-memory provider (so it forgets the account) gives `Failed` with `ProviderAccountMissing`, and the operator does **not** create a new account behind everyone's back

### Phase 7: rotating API keys

See [Deep dive: rotating API keys](#deep-dive-rotating-api-keys).

### Phase 8: a statements bucket that is never deleted

The bucket name is worked out from the merchant every time, never random, so a lost status can't produce a second bucket:

```go
func bucketName(prefix, merchant string) string {
	name := strings.ToLower(prefix + "-stmts-" + merchant)
	if len(name) <= 63 {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return name[:54] + "-" + hex.EncodeToString(sum[:])[:8] // 54 + 1 + 8 = 63
}
```

`Ensure` is create-if-missing, then re-apply settings on every reconcile: block all public access, versioning on, tags `merchant`, `merchant-uid` and `provider-account`. The storage interface **has no Delete method** on purpose:

```go
// Statements is what the controller needs. There is deliberately no Delete.
type Statements interface {
	Ensure(ctx context.Context, name string, tags map[string]string) error
	Tag(ctx context.Context, name string, tags map[string]string) error
}
```

S3 errors surface through a condition, so `kubectl describe mer` explains why:

```go
setCond(&m, "StatementsBucketReady", err == nil, "Ready", "S3Error")
```

When a merchant is offboarded, the bucket is tagged rather than deleted. `PutBucketTagging` replaces the whole tag set, so the usual tags go in again alongside the new ones:

```go
// Mark the statements bucket as offboarded. Never delete it: financial records are kept
if b := m.Status.StatementsBucket; b != "" {
	if err := r.Statements.Tag(ctx, b, map[string]string{
		"merchant": m.Name, "merchant-uid": string(m.UID), "provider-account": id,
		"status": "offboarded", "offboarded-at": r.Clock.Now().UTC().Format(time.DateOnly),
	}); err != nil {
		return ctrl.Result{}, err
	}
}
```

Locally this runs against LocalStack (`S3_ENDPOINT=http://localhost:4566`, path-style addressing). The bucket prefix comes from `BUCKET_PREFIX` and defaults to `valentinesamuel`.

```bash
$ aws --endpoint-url http://localhost:4566 s3api get-bucket-versioning \
    --bucket valentinesamuel-stmts-lagos-bakery
{
    "Status": "Enabled"
}
```

---

## Design decisions

### 1. Idempotency keys on every external create

| Call | Idempotency key | What it prevents |
| --- | --- | --- |
| `CreateAccount` | Merchant UID | Two provider accounts for one merchant after a crash or retry |
| `CreateKey` (first) | `<uid>-rot-0` | An orphaned live key if the Secret write fails |
| `CreateKey` (rotation n) | `<uid>-rot-<n>` | Same, for every rotation |

Duplicate merchant accounts and orphaned live API keys are real, expensive bugs at payment companies. The fix is cheap if it's designed in from day one.

### 2. Offboarding in a fixed order

`kubectl delete` only sets `deletionTimestamp`. The finalizer holds the object (and so its namespace) until cleanup is done.

```mermaid
sequenceDiagram
    participant U as kubectl
    participant K as Kubernetes API
    participant O as Operator
    participant P as Provider
    participant G as Garbage collector
    U->>K: delete merchant lagos-bakery
    K-->>O: Merchant has deletionTimestamp
    O->>K: scale relay to 0 (stop traffic)
    O->>P: find account by UID (if status lost)
    O->>P: revoke current + previous API keys
    O->>P: close account
    O->>O: tag statements bucket status=offboarded
    O->>K: remove finalizer (Patch)
    K->>K: delete Merchant
    K->>G: owner gone
    G->>K: delete namespace, relay, Secrets
    Note over O: statements bucket is tagged, never deleted
```

If the provider is down, the close fails, the finalizer stays, and the operator retries with backoff. A `404` on close counts as "already closed".

### 3. Not every drift should heal itself

The operator happily recreates a deleted Deployment or resets a hand-edited quota. It deliberately does **not** recreate a payment account that vanished at the provider, because that would give the merchant a different account ID with nobody noticing. It stops, scales the relay to 0, sets `Failed` + `ProviderAccountMissing`, and waits for a human.

### 4. State that must survive lives on the object, not in status

Key rotation dates live as annotations on the `api-keys` Secret, not only in `status`. Status should be a report you can rebuild from the world. If status were wiped, dates stored only there would be gone and keys would rotate at the wrong time.

### 5. Two guards on financial records

1. **Code:** the `Statements` interface has no delete path.
2. **IAM:** the operator's identity is meant to get only `s3:CreateBucket`, `s3:ListBucket`, `s3:PutBucketPublicAccessBlock`, `s3:PutBucketVersioning` and `s3:PutBucketTagging`. Even a bug can't delete a bucket. (I've only run against LocalStack so far; the AWS policy is still to do.)

### 6. One relay per merchant is a teaching choice

Each merchant gets its own secret (a leak affects one merchant), a slow merchant only backs up its own relay, and cutting a merchant off is just scaling to 0. But most real platforms run **one shared relay**: a queue of events, a pool of workers, and a row per merchant holding its secret and URL. That's far cheaper than a mostly idle pod per merchant. I chose per-merchant relays because they exercise the operator patterns I wanted to practise: owned workloads, generated Secrets, scaling on state.

### 7. Cluster-scoped Merchant

A namespaced object can't own a namespace, so `Merchant` is cluster-scoped. `req.NamespacedName` therefore has an empty namespace, which is correct.

---

## Deep dive: rotating API keys

Nothing in the cluster changes when a key gets old, so no event will wake the operator. Reconcile has to work out when the next key event is due and ask to be woken then.

### Where the state lives

| Field on Secret `api-keys` | Kind | Holds |
| --- | --- | --- |
| `current_key_id`, `current_secret` | data | The key the merchant should use |
| `previous_key_id`, `previous_secret` | data | Present only during the overlap |
| `…/rotated-at` | annotation | When the current key was issued (RFC 3339) |
| `…/previous-expires-at` | annotation | When the previous key gets revoked |
| `…/rotation` | annotation | A counter, part of the idempotency key |

### The timeline

```mermaid
sequenceDiagram
    participant O as Operator
    participant P as Provider
    participant S as Secret api-keys
    Note over O: merchant becomes Active
    O->>P: CreateKey (idem: uid-rot-0)
    O->>S: current = key0, rotated-at = t0, rotation = 0
    Note over O: RequeueAfter = rotationDays
    O->>P: CreateKey (idem: uid-rot-1)
    O->>S: previous = key0, current = key1,<br/>previous-expires-at = t1 + overlap, rotation = 1
    Note over O,S: overlap: both keys work
    Note over O: RequeueAfter = time to previous-expires-at
    O->>P: RevokeKey(key0)
    O->>S: delete previous_*
    Note over O: RequeueAfter = time to next rotation
```

### The heart of `ensureKeys`

```go
// 1. Overlap over? Revoke the previous key, then forget it.
if prev := string(s.Data["previous_key_id"]); prev != "" && !now.Before(annTime(s, prevExpiresAt)) {
	if err := r.Provider.RevokeKey(ctx, acct, prev); err != nil {
		return 0, err
	}
	delete(s.Data, "previous_key_id")
	delete(s.Data, "previous_secret")
	if err := r.Update(ctx, s); err != nil {
		return 0, err
	}
}

// 2. Current key due, and no overlap running? Rotate.
rotatedAt := annTime(s, rotatedAtKey)
if now.Sub(rotatedAt) >= every && len(s.Data["previous_key_id"]) == 0 {
	n := annInt(s, rotationKey) + 1
	k, err := r.Provider.CreateKey(ctx, acct, fmt.Sprintf("%s-rot-%d", m.UID, n))
	...
}

// 3. When is the next key event?
next := rotatedAt.Add(every).Sub(now)
if len(s.Data["previous_key_id"]) > 0 {
	next = min(next, annTime(s, prevExpiresAt).Sub(now))
}
return max(next, time.Second), nil
```

Details worth pointing out:

- **One overlap at a time.** A new rotation waits until the previous key is revoked, so there are never three live keys.
- **`max(next, time.Second)`** guards against a zero or negative wait, which would mean "don't requeue".
- **A missing `rotated-at` annotation parses as the zero time**, which means "rotate now": the safe direction.
- **A guard against a zero interval.** At one point my cluster had an outdated CRD that never defaulted `apiKeys`, so `rotationDays` was 0. Every pass rotated, every Secret update triggered another pass, and it spun. Now:

```go
if every <= 0 {
	// A zero interval (e.g. an outdated CRD that never defaulted apiKeys) would
	// rotate on every pass, and each Secret update re-triggers this reconcile
	logf.FromContext(ctx).Info("Skipped API key rotation", "reason", "rotationDays not set")
	return 10 * time.Minute, nil
}
```

- **Testable time.** The reconciler holds a `clock.Clock` plus `DayUnit`/`HourUnit`, so tests can use a fake clock. For local testing, `KEY_TIME_UNIT=minute` shrinks "days" and "hours" to minutes, so `rotationDays: 2, overlapHours: 1` rotates every two minutes with a one-minute overlap:

```go
// KEY_TIME_UNIT=minute turns rotation "days" and overlap "hours" into minutes.
// For local testing only: never set it in config/manager/manager.yaml
dayUnit, hourUnit := 24*time.Hour, time.Hour
if os.Getenv("KEY_TIME_UNIT") == "minute" {
	dayUnit, hourUnit = time.Minute, time.Minute
	setupLog.Info("Shortened API key rotation units to minutes", "KEY_TIME_UNIT", "minute")
}
```
- **Failure injection.** The fake provider has a `FLAKY_KEYS=true` mode that issues a key and then reports a `502` on every other call. The idempotency key means the retry gets the same key back, so no orphans.

---

## Developer workflow

The loop I ran dozens of times a day:

```mermaid
flowchart LR
    A[edit *_types.go or markers] --> B[make manifests generate]
    B --> C[make install]
    C --> D[make run]
    D --> E[kubectl apply sample]
    E --> F[watch logs + kubectl get mer -w]
    F --> A
```

I wrapped the repetitive parts in a `Taskfile.yml`:

| Task | What it does |
| --- | --- |
| `task update` | `make manifests generate install` |
| `task run` | `make run` with `PROVIDER_URL`, `RELAY_IMAGE` and `S3_ENDPOINT` set |
| `task apply` / `task delete` | Apply or delete the sample Merchant |
| `task build-hack` | Build `relay` and `sink` images and import them into k3d |
| `task deploy-provider` | Build, import, deploy and port-forward the fake provider |
| `task prep-merchant-sink` | Deploy the sink with the merchant's real signing secret |
| `task pay` | Send a payment event and print the relay and sink logs |

```bash
k3d cluster create eki-cluster --agents 1
cd payments-operator
task update
task deploy-provider          # terminal 1 (keeps the port-forward open)
docker run -d --name localstack -p 4566:4566 localstack/localstack
task run                      # terminal 2
task apply                    # terminal 3
task pay
```

---

## Loose ends I fixed, and what's next

Writing this up made me reread every file, and I found six things to tidy. All six are fixed now:

- [x] The `Plan` print column read `.status.plan`, but the plan lives in `.spec.plan`, so the column was always empty. It now reads `.spec.plan`.
- [x] `status.namespace` stopped being set when I refactored Reconcile in Phase 6. It's set again right after `ensureNamespace`.
- [x] The relay logged `SIGNING_SECRET` at startup, a leftover from debugging. That line is gone: secret values should never reach logs.
- [x] `KEY_TIME_UNIT` and `BUCKET_PREFIX` were hard-coded in `cmd/main.go`. Both are now read from the environment.
- [x] Offboarding now tags the statements bucket `status=offboarded` with an `offboarded-at` date.
- [x] The spec field was `apikeys` in JSON, which breaks the Kubernetes camelCase convention and didn't match my README. It's now `apiKeys`.

Next on the roadmap:

- **Phase 9, a merchant API.** A small read-only HTTP service where a merchant sends its API key and gets back its status and list of statements. It reads what the operator built; it never changes anything.
- **envtest suite + CI running `make test`.** Onboarding with an in-memory fake provider, idempotency under failure, rotation with a fake clock, ordered offboarding, and CEL immutability for `settlementCurrency` and `country`.
- **A label-filtered cache for Secrets.** `Owns(&corev1.Secret{})` makes the manager cache every Secret in the cluster; it should only cache the ones carrying the merchant label.
- **Deploying the operator into k3d** with `make deploy`, a fixed image tag, and RBAC tested for real.

### What a production version would do differently

- One shared relay with a queue, retries with backoff, and a timestamp inside the signature to stop replays.
- A router that receives the provider's webhooks and forwards each to the right merchant. In development, `send-event.sh` posts to a relay directly.
- Many real payment platforms run onboarding as a workflow engine (Temporal, Step Functions) with humans in the loop, and use Kubernetes only for the runtime part. An operator is a credible design, but not the only answer.

---

*This is a learning project, and I'm sure there are things I've got wrong. If you spot one, I'd really like to hear about it. There's also a day-by-day [journal of building it](eki-payments-operator-journal.md).*
