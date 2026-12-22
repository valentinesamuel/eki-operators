# Building a Kubernetes operator for a payments platform: my learning journal

*Five days, nine phases and a lot of `kubectl get mer -w`. These are my notes from building the Eki payments-operator: what I tried, what broke, and what finally made sense.*

If you'd rather read the finished design than the journey, there's a separate [project write-up](eki-payments-operator-project.md).

---

## Why I started

I'd used Kubernetes plenty: Deployments, Services, Helm charts, `kubectl` in a panic at the wrong time of night. But operators felt like magic. Something watches a custom resource and "makes it so". I could explain that sentence, but I couldn't have built one.

So I set myself a project with two rules:

1. **It had to have a believable business reason.** No "hello world" CRD that creates a ConfigMap.
2. **Every phase had to add exactly one new idea**, and I had to prove it worked before moving on.

The business I picked is a made-up company called **Eki**, a platform that gets small Nigerian online sellers ready to accept payments on top of a licensed provider like Paystack. The provider moves the money. Eki does everything around it: sets the merchant up, waits for KYC, delivers signed payment notifications, rotates API keys, keeps statements. One YAML file should onboard a merchant end to end, and deleting it should offboard them safely.

Here's my mental model on day one versus by the end:

```mermaid
flowchart LR
    subgraph before["Day 1: what I thought an operator was"]
        A1[YAML] --> A2[magic] --> A3[stuff exists]
    end
    subgraph after["Day 5: what it actually is"]
        B1[Merchant changed] --> B2[work queue: 'lagos-bakery']
        B2 --> B3["Reconcile: read everything,<br/>fix the next thing, report"]
        B3 -->|"RequeueAfter / error / done"| B2
        B4[owned object changed] --> B2
    end
```

---

## Dec 17: writing the plan before writing code

Before touching code I wrote a long guide for myself: the business, who's who, the Merchant lifecycle, and the nine phases. Writing it was humbling. I kept hitting questions I couldn't answer yet, like "who actually runs KYC?" (the provider, because it's the licensed party paying money out) and "why does the Merchant have to be cluster-scoped?" (because a namespaced object can't own a namespace).

The lifecycle diagram I drew that day turned out to be the thing I came back to most:

![Merchant lifecycle](images/merchant-lifecycle.png)

**What I learned:** writing the "why" down first made every later decision faster. When I got stuck in Phase 6, the answer was usually already in a table I'd written on day one.

---

## Dec 18: scaffolding, the first reconcile, and doing it by hand

This was the longest day: Phases 0 to 3.

### Phase 0: the generate → install → run loop

```bash
k3d cluster create eki-cluster --agents 1
kubebuilder init --domain valentinesamuel.github.io \
  --repo github.com/valentinesamuel/eki-operators/payments-operator
kubebuilder create api --group payments --version v1alpha1 --kind Merchant --namespaced=false
make manifests generate install
make run
```

I put one log line in the empty `Reconcile` and played with it. The experiment that stuck with me: stop `make run`, apply a Merchant, then start `make run` again. The log line appears immediately. The operator never "missed" the event, because it isn't really listening for events. It looks at what exists and works out what to do. That's what people mean by **level-triggered**, and it was the first moment operators stopped feeling like magic.

I also got tired of typing the same three `make` targets within about an hour, so I started a `Taskfile.yml`. It grew all week and probably saved me more time than anything else I built.

### Phase 1: the operator notices a merchant

The smallest useful Reconcile reads the Merchant and writes `Pending` back to its status:

```go
m.Status.Phase = "Pending"
m.Status.ObservedGeneration = m.Generation
return ctrl.Result{}, r.Status().Update(ctx, &m)
```

Two things surprised me:

- Applying `settlementCurrency: ngn` never reached my code at all. The API server rejected it against the `Pattern` marker. **Validation happens before your controller runs.** I'd assumed I'd have to write checks myself.
- I worried that writing status would wake the operator up forever. It wakes it once, and the second write changes nothing, so it settles. That was my first real look at why idempotency matters: it's what stops loops.

### Phase 2: the namespace that cleans itself up

Each merchant gets a namespace `merchant-<name>` and a quota sized by plan. The new idea was owner references:

```go
return controllerutil.SetControllerReference(m, newNamespace, r.Scheme)
```

I deleted the Merchant expecting to write cleanup code next. Instead the namespace went to `Terminating` and disappeared on its own. Kubernetes' garbage collector did it because the namespace said "I belong to this merchant". I sat there a bit stunned that the best cleanup code was none at all.

Then I edited the quota by hand and set `pods: 999`. Within seconds it was back to 5. `Owns(&corev1.ResourceQuota{})` means a change to something I own wakes my reconcile, which puts it back. **Self-healing turned out to be one line in `SetupWithManager`.**

This was also where the odd 54-character limit on the Merchant name finally made sense: `merchant-` plus the name has to fit Kubernetes' 63-character namespace limit.

### Phase 3: wiring the event path by hand

No operator code at all in this phase, on purpose. I wrote three tiny Go programs in `hack/`:

- **relay**: receives a payment event, signs it with HMAC-SHA256 and forwards it with an `X-Signature` header
- **sink**: plays the merchant's server and checks the signature
- **send-event.sh**: plays the customer's payment from a throwaway curl pod

![Event path](images/event-path.png)

Then I wired them up with plain YAML, a namespace, a Secret, a Deployment and a Service, and broke things on purpose:

| I did | I saw | What it taught me |
| --- | --- | --- |
| Sent an event | `relay answered HTTP 204`, sink: `signature valid` | The full path works |
| Gave the sink the wrong secret | `signature INVALID` | Only the secret holder can verify |
| Scaled the sink to 0 | Relay answered `502` | The relay depends on the merchant being up |
| Scaled the relay to 0 | curl couldn't connect | Scaling to 0 cuts a merchant off (I used this later for KYC) |

I nearly skipped this phase because it felt like a detour. I'm glad I didn't. In Phase 4 I knew exactly what every line of the operator's relay code was replacing.

One small thing I did differently from my plan: each `hack/` program ended up with its own `go.mod`, and the shared Dockerfile `cd`s into the program's folder before building.

---

## Dec 19: the operator takes over the relay (Phase 4)

Everything I'd written by hand, the operator now writes for every merchant. Two lessons from this day.

**Lesson 1: the quota I built yesterday blocked the pods I built today.** The relay Deployment existed but never got a pod. The namespace had a ResourceQuota on `requests.cpu` and `requests.memory`, and the API server refuses any pod that doesn't declare both. `kubectl get events` told me exactly that. The fix was a resources block on the container. The namespace also enforces the `restricted` Pod Security level, so the relay needed `runAsNonRoot`, a seccomp profile, no privilege escalation and all capabilities dropped. My own tenant isolation was working, against me.

**Lesson 2: some things must be created once and never "fixed".** Almost everything in a reconcile is "make it match the spec". The signing secret is the exception:

```go
if len(newSecret.Data["secret"]) == 0 { // only when missing
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	newSecret.Data = map[string][]byte{"secret": []byte(hex.EncodeToString(b))}
}
```

To prove it, I deleted the Secret. The operator recreated it within seconds, which felt great until the sink started saying `signature INVALID`. It had healed with a **new** random value, and the "merchant" still had the old one. Self-healing isn't always what you want for secrets. That set up Phase 7 nicely.

---

## Dec 21: outside Kubernetes (Phases 5, 6 and 7)

Three phases in one day, and this is where it started to feel like a real payments system.

### Phase 5: a provider account, exactly once

I wrote a fake payment provider (`hack/fakeprovider`): in-memory accounts, KYC that's worked out from the account's age and name, freezing, API keys, and a `replays` map from `Idempotency-Key` to the ID it created.

The new problem: owner references can't reach anything outside the cluster. So two new tools.

**The idempotency key.** The Merchant's UID goes with every create. If the operator crashes after the provider creates the account but before status is saved, the retry sends the same UID and gets the same account back. I tested this by stopping `make run` within a second of applying a merchant and starting it again. The provider logged exactly one `account … created`.

**The finalizer.** I think of it as a sticky note on the Merchant that says "close the bank account before you throw this away". `kubectl delete` only sets a `deletionTimestamp`; the object stays until my code removes the note. I scaled the provider to 0 and deleted a merchant. It just sat there, with retries in the logs, until I brought the provider back. Then: account closed, merchant gone, namespace gone.

**Where I got stuck: conflict errors.** My logs filled with `the object has been modified; please apply your changes to the latest version`. My reconcile was reading from a cache that can be a moment behind, then calling `Update`, which checks `resourceVersion`. Two things helped:

```go
// Patch (not Update): no resourceVersion check, so a stale cache can't cause a 409
patchBase := m.DeepCopy()
controllerutil.AddFinalizer(&m, offboardFinalizer)
if err := r.Patch(ctx, &m, client.MergeFrom(patchBase)); err != nil {
	return requeueOnConflict(err)
}
```

```go
func requeueOnConflict(err error) (ctrl.Result, error) {
	if apierrors.IsConflict(err) {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return ctrl.Result{}, err
}
```

I also tried only writing status when it had actually changed (comparing against a deep copy, then a status `Patch`). It worked, but when Phase 6 made status richer I went back to a plain `Status().Update` at the end of each pass, and kept the Patch plus quiet requeue for the finalizer. I'm still not certain that was the best trade-off, and I'd like to understand the patterns experienced operator authors use here.

### Phase 6: waiting without blocking

KYC takes time. My instinct was "wait for it". In an operator, you never wait inside Reconcile. You return and ask to be called again:

```go
case acct.KYC == "pending":
	m.Status.Phase, requeue = "KYCReview", 30*time.Second
```

The big idea I keep repeating to myself: **the phase is never stored as a fact.** It's recalculated on every run from what the provider says and what the spec says. `Suspended` isn't a state I move into; it's what Reconcile concludes when KYC is approved and `spec.suspended` is true.

```mermaid
flowchart LR
    P[Provider: KYC result] --> D{Reconcile decides}
    S[Spec: suspended?] --> D
    D --> KR[KYCReview · relay 0 · poll 30s]
    D --> RJ[Rejected · relay 0 · stop]
    D --> SU[Suspended · freeze · relay 0]
    D --> AC[Active · unfreeze · relay 1]
```

The test I enjoyed most: restart the in-memory provider so it forgets every account, then wait for the next check. The operator didn't create a new account. It set `Failed` with a `ProviderAccountMissing` condition, scaled the relay to 0, and stopped. Recreating a payment account silently would give the merchant a different account ID with nobody noticing. **Sometimes the right thing for a controller to do is stop and ask a human.** I hadn't thought of "don't heal this" as a design choice before.

I shortened the fake provider's default KYC delay to 20 seconds so I wasn't staring at a terminal for a minute every time.

### Phase 7: reconciling on time

This phase changed how I think about controllers. Nothing in the cluster changes when an API key turns 30 days old, so **no event will ever wake the operator.** Reconcile has to work out when the next key event is and sleep exactly that long:

```go
next := rotatedAt.Add(every).Sub(now)
if len(s.Data["previous_key_id"]) > 0 {
	next = min(next, annTime(s, prevExpiresAt).Sub(now))
}
return max(next, time.Second), nil
```

Things I learned the hard way or nearly the hard way:

- **Where you store the dates matters.** I put `rotated-at`, `previous-expires-at` and a rotation counter as annotations on the `api-keys` Secret, not in status. Status should be rebuildable; if it were wiped, the dates would be gone.
- **Idempotency again.** Each rotation's `CreateKey` carries `<uid>-rot-<n>`. If the provider issues a key and my Secret update then fails, the retry gets the same key back instead of leaving a live, unknown key at the provider. The fake provider has a `FLAKY_KEYS=true` mode that issues the key and then reports a failure on every other call, just to test this.
- **One overlap at a time**, so there are never three live keys.
- **My spinning bug.** At one point the operator rotated on every single pass. My cluster had an outdated CRD that never defaulted the API key settings, so `rotationDays` was 0, every pass was "due", every Secret update triggered another pass, and round it went. I fixed the CRD and added a guard so it can't happen again:

```go
if every <= 0 {
	logf.FromContext(ctx).Info("Skipped API key rotation", "reason", "rotationDays not set")
	return 10 * time.Minute, nil
}
```

That bug taught me to run `make manifests install` after **every** types change, not just when I remember.

---

## Dec 22: the bucket that is never deleted (Phase 8)

The last phase for now: a statements bucket on S3 for each Active merchant, running against LocalStack locally.

The new idea was a cloud resource the operator creates but must **never** delete, because financial records have to be kept for years. I liked that the guard is structural rather than a comment saying "please don't":

```go
// Statements is what the controller needs. There is deliberately no Delete.
type Statements interface {
	Ensure(ctx context.Context, name string, tags map[string]string) error
	Tag(ctx context.Context, name string, tags map[string]string) error
}
```

The plan is to add a second guard in IAM, so the operator's identity simply has no delete permission. I haven't done the AWS side yet.

A few details I hadn't thought about before:

- **The bucket name is derived, never random.** `valentinesamuel-stmts-lagos-bakery`, cut to 63 characters with a short hash if it's too long. A lost status can't create a second bucket.
- **Settings are re-applied on every reconcile:** block all public access, versioning on, merchant tags. If someone turns versioning off, the next drift check turns it back on.
- **Errors go into a condition** (`StatementsBucketReady=False, reason S3Error`), so `kubectl describe mer` tells you why, not just the operator logs.
- `CreateBucket` needs a `LocationConstraint` everywhere except `us-east-1`. I'd never have guessed that.

```bash
$ aws --endpoint-url http://localhost:4566 s3api get-bucket-versioning \
    --bucket valentinesamuel-stmts-lagos-bakery
{
    "Status": "Enabled"
}
```

---

## Looking back

### The ideas that clicked, in the order they clicked

1. **Level-triggered.** Reconcile is told *which* merchant, never *what changed*. It rebuilds the picture every time.
2. **Owner references.** The best cleanup code is none at all.
3. **Idempotent everything.** Not just "safe to run twice" inside Kubernetes, but idempotency keys on every external create.
4. **Finalizers are sticky notes.** Deletion waits for you, and offboarding order matters: stop traffic, revoke keys, close the account, then let go.
5. **The phase is a conclusion, not a stored fact.**
6. **Not every drift should heal.** A vanished payment account needs a human.
7. **Time is an input.** If nothing will wake you, compute when to wake yourself.

### Loose ends I found while writing this

Going back through every file for this journal, I found six small things I'd missed, and fixed them the same evening:

- The `Plan` print column read `.status.plan` instead of `.spec.plan`, so it was always empty. A one-word fix, but I'd been staring past that empty column all week.
- `status.namespace` had quietly stopped being set when I refactored Reconcile in Phase 6.
- The relay logged its signing secret at startup, a leftover from debugging. That one bothered me most, so it went first.
- `KEY_TIME_UNIT` and `BUCKET_PREFIX` were hard-coded in `cmd/main.go`. They're now read from the environment, so "days" can be minutes on my laptop without editing code.
- Offboarding now tags the statements bucket `status=offboarded` with an `offboarded-at` date, instead of leaving it looking like any other bucket.
- The spec field was `apikeys` in JSON, while Kubernetes convention (and my own README) says `apiKeys`. Renaming a field felt scary until I remembered this is `v1alpha1`, which exists for exactly that.

None of them were hard, but none of them would have surfaced if I hadn't tried to explain the code to someone else. Writing the journal turned out to be a code review.

### What I'd do differently

- **Write the envtest suite alongside each phase**, not "later". I proved every phase by hand with `kubectl`, which taught me a lot, but a test for "exactly one account after a crash" would have been cheap to write while it was fresh.
- **Regenerate and reinstall the CRD after every types change**, every time. My rotation spin bug was really a forgotten `make install`.
- **Think about secrets in logs from the first line.** It's easy to add a debug print and forget it.

### What's next

- **Phase 9:** a small read-only merchant API where a merchant uses its API key to see its status and list its statements
- an **envtest suite** (onboarding, idempotency under failure, rotation with a fake clock, ordered offboarding, CEL immutability) and **CI** running `make test`
- deploying the operator into the cluster for real with `make deploy`, which will test my RBAC markers properly

I'm still very much learning this. One question I keep coming back to: real payment platforms often run onboarding as a workflow engine like Temporal or Step Functions, with Kubernetes only for the runtime part. Where would you draw the line between "this belongs in an operator" and "this belongs in a workflow"? I'd love to hear how others think about it.

---

*Full technical details, diagrams and code: [the project write-up](eki-payments-operator-project.md).*
