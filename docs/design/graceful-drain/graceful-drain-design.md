# Graceful Drain Design

## Problem

`failure_mode_allow` is `false` on the ext_proc filter (`internal/controller/mcpgatewayextension_controller.go`). That is deliberate and must stay: a router that is down must never become an auth bypass. The consequence is that any request Envoy sends to a router whose gRPC server has gone away is rejected with a local 5xx rather than degraded.

Pod termination produces exactly that window. When a pod is marked Terminating, endpoint removal and the `preStop` hook begin **in parallel**, and endpoint removal is eventually consistent: it propagates through the endpoints controller, then to istiod, then into the gateway's Envoy configuration. Until that completes Envoy still routes to the terminating pod.

Nothing in the process currently accounts for that window:

- There is no notion of a draining state. The process serves normally until SIGTERM, then tears down.
- `/readyz` gates on `mcpBroker.IsReady()` (`cmd/mcp-broker-router/broker.go`), which reports whether any upstream is reachable — not whether this pod is terminating.
- The pod spec sets no `preStop` hook and no `terminationGracePeriodSeconds` (`internal/controller/broker_router.go`), so the default 30s applies with nothing using it.

Two prior fixes bounded the teardown but did not drain anything. #1362 registered SIGTERM, so the shutdown path runs at all under Kubernetes. #1390 bounded `GracefulStop`, bounded the broker shutdown, and moved telemetry flushing last so drain-window traces and OTLP log export survive. What remains is coordination: nothing tells the pod to stop taking new work, and nothing waits for the work it already has.

## Summary

Add an explicit lifecycle state to the broker/router process — `serving`, `draining`, `terminating` — driven by pod lifecycle rather than inferred. A `preStop` hook sleeps long enough for endpoint removal to reach Envoy while the pod keeps serving normally. SIGTERM then moves the process into `draining`: `/readyz` starts failing, new stateful backend sessions are refused with a retryable response, and the process waits for in-flight HTTP and ext_proc work up to a deadline before running the bounded teardown that already exists. `terminationGracePeriodSeconds` is computed from the sum of the budgets so the two cannot drift apart.

## Goals

- An explicit, observable process state: `serving`, `draining`, `terminating`.
- `/readyz` fails while draining; `/healthz` stays healthy until the process genuinely cannot operate.
- No new stateful backend sessions once draining begins, with a retryable response where the protocol and response state allow one.
- In-flight HTTP and ext_proc work is waited for within a configured deadline.
- `preStop` and `terminationGracePeriodSeconds` wired so the drain fits inside the grace period by construction.
- Drain observability that survives the pod: see [Where drain telemetry goes](#where-drain-telemetry-goes).
- A rollout-under-load e2e that asserts the drain guarantee.

## Non-Goals

- **Durable cleanup of backend sessions owned by a departing pod.** Declined in #1363: replaying an upstream `DELETE` from another process requires that session's credentials, and persisting per-user credentials for later replay is a security trade the gateway should not make. Legacy sessions are left to Redis TTL and the upstream's own session timeout. As #1363 now records, that timeout is the only upstream cleanup there is today: the timer's hairpin `DELETE` is answered by the broker and never reaches the upstream.
- **Live session migration.** Reusing a backend session ID from Redis is not the same problem as transferring an active SDK transport or an in-flight request.
- **Zero client-visible errors.** See [What this cannot promise](#what-this-cannot-promise).
- **Configurable replica count.** `replicas` is hardcoded to `int32(1)` (`replicas := int32(1)` in `internal/controller/broker_router.go`) with no field in `api/v1`. Out of scope here.
- **Making broker cleanup context-aware.** `mcpBrokerImpl.Shutdown` discards its context; #1390 bounded the *wait* rather than the work. The deeper fix belongs with in-flight work tracking, see [Future Considerations](#future-considerations).

## Job Stories

### When a platform engineer rolls out a new gateway version

When a platform engineer runs `kubectl rollout restart` during business hours, they want in-flight tool calls to finish and clients to see retryable errors rather than transport resets, so that a routine deploy is not a customer-visible incident.

### When a platform engineer drains a node

When a platform engineer cordons and drains a node hosting the gateway, they want the pod to stop accepting new work before it stops serving, so that the disruption is bounded and attributable rather than a burst of unexplained 5xx.

### When an MCP client is mid tool call

When an MCP client has a `tools/call` in flight and the serving pod begins terminating, they want that call to complete if it can, so that a deploy does not surface as a failed user action.

### When an MCP client starts a new session during a rollout

When an MCP client initializes a new session against a pod that has begun draining, they want a retryable protocol error rather than a connection reset, so that the client SDK can reconnect to a healthy pod instead of surfacing a hard failure.

### When a non-interactive agent is fanning out tool calls

When an agent issues many concurrent `tools/call` requests across a rollout, they want failures to be distinguishable from upstream tool errors, so that the agent's retry logic can act on them safely rather than treating a side-effecting call as failed.

### When an MCP developer tests their server against the gateway

When an MCP developer runs their server behind the gateway and redeploys it during development, they want drain behaviour to be identical whether or not their server supports session termination, so that they are not debugging gateway lifecycle behaviour while trying to debug their own tool.

### When an MCP developer's tool is slow

When an MCP developer's tool takes longer than the drain deadline to return and the pod is terminating, they want the truncation to be attributable to the gateway drain rather than to look like a fault in their server, so that they do not chase a bug that is not theirs.

### When a platform engineer investigates a slow rollout

When a rollout takes longer than expected, they want drain duration, requests completed during drain, and forced terminations emitted as a span and a structured log record, so that they can tell a slow drain from a stuck one from telemetry the departing pod actually managed to export.

## Design

### Prerequisites

Both merged:

- #1362 — SIGTERM registered, so the shutdown path executes under Kubernetes at all.
- #1390 — `GracefulStop` bounded with a fallback to `Stop`, broker shutdown bounded, telemetry flush moved last with its own budget. Current budgets are `serverDrainTimeout` 8s, `brokerDrainTimeout` 5s, `grpcDrainTimeout` 10s, `telemetryFlushTimeout` 4s (`cmd/mcp-broker-router/main.go`).

### Why `preStop` sleeps rather than triggers the drain

Two mechanisms could withdraw traffic before teardown, and the choice is not arbitrary.

**Readiness cannot do it.** The generated probe is `PeriodSeconds: 10`, `FailureThreshold: 3` (the `ReadinessProbe` in `internal/controller/broker_router.go`). Failing `/readyz` therefore takes up to 30 seconds to mark the pod unready — longer than the entire 27s shutdown budget. Readiness gating is worth having for observability and for cases where the pod is not being deleted, but it cannot be the mechanism that stops traffic during termination.

**Pod deletion does it, and `preStop` buys the time.** Endpoint removal starts when the pod is marked Terminating, independent of readiness. `preStop` runs in the same window, so a sleep there lets propagation complete while the process is still serving.

That ordering also decides what `preStop` should *do*. Having `preStop` trigger the drain would mean the process starts refusing work while Envoy is still routing to it — turning requests that would have succeeded into errors. Serving normally through propagation and draining only once traffic should have stopped is strictly better. So `preStop` sleeps; SIGTERM initiates the drain.

### Flow

```mermaid
sequenceDiagram
    participant K as kubelet
    participant EP as endpoints/istiod
    participant E as Envoy
    participant P as broker-router pod
    participant C as MCP client

    Note over P: state = serving
    K->>P: pod marked Terminating
    par endpoint withdrawal
        EP->>E: remove pod from cluster
    and preStop
        K->>P: preStop sleep (drainPropagationDelay)
        C->>E: requests
        E->>P: still routed here
        P-->>C: served normally
    end
    K->>P: SIGTERM
    Note over P: state = draining
    P->>P: /readyz starts failing
    C->>E: new session request
    E->>P: (only if propagation lagged)
    P-->>C: retryable error, no new backend session
    P->>P: wait for in-flight HTTP + ext_proc work (drainDeadline)
    Note over P: state = terminating
    P->>P: bounded teardown from #1390
    P->>K: exit
```

### Component Responsibilities

| Component | Responsibility |
| --- | --- |
| Controller (`broker_router.go`) | Emits `preStop` hook and `terminationGracePeriodSeconds` on the generated Deployment, derived from the drain budgets so they cannot drift. |
| Broker/router `main.go` | Owns the lifecycle state; registers SIGTERM; sequences drain then the existing bounded teardown. |
| Health handlers (`broker.go`) | `/readyz` fails while `draining` or `terminating`; `/healthz` reflects only whether the process can still operate. |
| Router (`Router202511`) | Refuses to initialize new stateful backend sessions while draining; returns a retryable error. Existing sessions continue to route. |
| ext_proc server | Tracks in-flight **requests** so the drain can wait on them. Keeps accepting and serving streams throughout — see [What draining does not do](#what-draining-does-not-do). |
| Broker HTTP server | `http.Server.Shutdown` is started at the beginning of the drain rather than in the teardown, so HTTP requests drain concurrently with in-flight ext_proc requests under `drainDeadline`. Open streams with no request in flight are not waited on. The `serverDrainTimeout` call in the teardown remains as the backstop for anything still open. |
| Drain telemetry | Emits an OTLP span and a structured log record with drain duration, requests completed, requests outstanding at the deadline, and whether termination was forced. Not Prometheus — see [Where drain telemetry goes](#where-drain-telemetry-goes). |

### Router concerns versus broker concerns

The binary hosts both halves of the component, and the drain touches each differently. Worth being explicit, since "independent deployment of router and broker" is a stated Non-Goal in both `router-2026-07-28` and `single-gateway-dual-protocol` — contemplated and deferred rather than ruled out.

| Half | What the drain does to it |
| --- | --- |
| **Router** (ext_proc, gRPC) | Counts in-flight requests and waits for them; refuses new backend session initialization with a retryable response; `GracefulStop` bounded with a fallback to `Stop` (merged in #1390). Keeps accepting streams throughout. |
| **Broker** (HTTP `/mcp`) | `brokerServer.Shutdown` started at the beginning of the drain; upstream manager teardown via `activeMCP.Stop`; pooled user sessions closed, each a blocking upstream `DELETE`, bounded by `brokerDrainTimeout` (merged in #1390). |
| **Neither, or both** | Lifecycle state, `preStop`, the grace period, telemetry flush. Readiness gates both halves at once only because the Service exposes `http` and `grpc` off a single pod. |

Tool and prompt caches need nothing on drain. They are process-local and the replacement pod rebuilds them from upstreams; there is no durable state to flush and nothing a departing pod owes them.

**If the two are ever split, drain order becomes load-bearing.** The router hairpins `initialize` back through Envoy to the broker, so a broker that drains first breaks router work still in flight. The router must reach `terminating` before the broker begins draining, which in separate deployments means either an explicit dependency between their termination sequences or a broker drain long enough to outlast the router's. Readiness would also need splitting, since a single pod-level probe currently gates both ports. Nothing in this design blocks that split; it simply assumes today's single process, and this paragraph is the note that says what changes if that stops being true.

### State machine

| State | Entered by | `/healthz` | `/readyz` | New stateful sessions | In-flight work |
| --- | --- | --- | --- | --- | --- |
| `serving` | process start | 200 | `IsReady()` | accepted | served |
| `draining` | SIGTERM | 200 | 503 | refused, retryable | HTTP and ext_proc drained concurrently, up to `drainDeadline` |
| `terminating` | drain deadline reached or work complete | 200 until teardown | 503 | refused | abandoned to the bounded teardown |

The state is a single atomic value read on the request path. `/healthz` deliberately stays green through `draining` and `terminating`: a draining pod is not unhealthy, and failing liveness would invite the kubelet to restart a pod that is intentionally going away.

### What draining does not do

Two things a draining pod must keep doing, both of which an earlier draft of this design got wrong.

**It keeps accepting ext_proc streams.** Refusing a stream is not a polite signal — with `failure_mode_allow: false`, Envoy turns a failed ext_proc stream into a local 5xx. Refusing streams while draining would manufacture exactly the failure this design exists to remove, and would be worst precisely in the window the design admits is unbounded, where propagation is slower than `drainPropagationDelay`. Refusal is scoped to new backend *session initialization*, which the router answers with an immediate response rather than a transport failure.

**It keeps serving existing sessions.** Backend session mappings outlive pod replacement by design, so a draining pod continues routing requests that already have one.

### What counts as in-flight work

`ExtProcServer.Process` runs one goroutine per ext_proc stream, looping on `stream.Recv()` until the stream ends (`internal/mcp-router/ext_proc_adapter.go`). A stream's lifetime is the HTTP stream's lifetime, and MCP streamable-HTTP clients hold a long-lived `GET /mcp` SSE response open — so counting *streams* would count idle held-open connections as work. Every termination would then burn the full `drainDeadline` waiting on connections that have nothing in flight, and `grpcDrainTimeout` behind it on the same streams, turning a worst-case bound into the normal cost of every rollout.

The tracked unit is therefore an **in-flight request**: incremented when a request's headers are received, released when that request's terminal response has been sent. An idle SSE stream holds no in-flight requests and does not delay the drain.

> **Note:** Open verification. Whether Envoy holds the ext_proc stream open for the duration of an SSE body under the current `response_body_mode` has not been confirmed against a live gateway. It belongs with the propagation measurement in Task 6a, since both are cluster-observable facts this design currently assumes.

### Where drain telemetry goes

Drain outcomes cannot be reported as Prometheus metrics, and an earlier draft of this design assumed they could.

`NewMetricsProvider` builds a Prometheus **pull** exporter (`internal/otel/metrics.go`) served from the metrics HTTP server — the code comment says "no OTLP endpoint needed". There is nothing to flush: `MetricsProvider.Shutdown` stops the MeterProvider and no value leaves the process. Scraping cannot rescue it either, because `metricsServer.Shutdown` runs early in the teardown and the pod exits inside a single scrape interval. Any counter incremented during drain is written to a registry nobody will ever read. #1390's ordering change saves traces and OTLP log export; it does not and cannot save pull-based metrics.

Drain outcome is therefore reported on the two transports that do leave the process before it exits:

- **An OTLP span** covering the drain, with duration, requests completed, requests outstanding at the deadline, and whether termination was forced. Traces flush last, inside `telemetryFlushTimeout`.
- **A structured log record** carrying the same fields. `MultiHandler` (`internal/otel/logging.go`) fans records to stdout as well as OTLP, so this survives even with OTLP disabled — and stdout is what an e2e can assert against.

Prometheus counters may still be registered for steady-state observability, but nothing — design, tasks, or e2e — may depend on a drain-time metric being scraped. If push metrics are wanted later, that means an OTLP metric exporter with an explicit `ForceFlush` inside the telemetry budget, which is a larger change than this design takes on.

### The retryable response

The refusal needs a concrete contract, since documentation and three e2e cases turn on it.

A draining pod answers a request that would create a new backend session with **HTTP 503** and a `Retry-After: 1` header, carrying a JSON-RPC error body with code **-32000** (implementation-defined server error) and a message identifying gateway drain. 503 is the correct HTTP semantic — the condition is transient and the request should be retried elsewhere — and the router already returns typed HTTP statuses through `RouterError`, so this needs no new mechanism.

> **Note:** Open verification. Whether the official Go SDK retries a 503 from `initialize` transparently, or surfaces it to the caller, has not been confirmed. The job story above assumes an SDK that reconnects. Task 8 must observe actual client behaviour and, if the SDK surfaces it, the guidance in the user documentation changes from "your client will retry" to "your client must retry". The gateway's contract is unaffected either way.

### Linearization point for session refusal

Refusing new sessions is a race unless the check has a defined position. `initializeMCPServerSession` calls `InitForClient` inside `initGroup.Do`, so a lifecycle check placed *before* `Do` can admit a caller that goes on to create a backend session after the transition to `draining` — the outcome the refusal exists to prevent.

The check therefore belongs **inside** the singleflight function, after the existing cache lookup and before `InitForClient`. That makes the atomic state read the linearization point: any initialization that observes `serving` proceeds to completion and is accounted for as in-flight work; any that observes `draining` is refused before an upstream session exists. Callers that joined an already-running `Do` share its result, which is correct — that session was admitted while the pod was still serving.

The transition to `draining` therefore does not need to cancel work already admitted; it only has to be visible to the next observation. This is why the drain waits for in-flight work rather than interrupting it.

### Budget arithmetic

`preStop` consumes `terminationGracePeriodSeconds` — the grace clock starts when the pod is marked Terminating, and `preStop` runs inside it. The merged teardown already spends 27s, so the default 30s grace period leaves no room for a `preStop` sleep or a drain wait. The controller must therefore compute the grace period rather than leave it defaulted:

```text
terminationGracePeriodSeconds = drainPropagationDelay   (preStop sleep, 5s)
                              + drainDeadline           (HTTP + ext_proc drained concurrently, 15s)
                              + brokerDrainTimeout       (5s, merged)
                              + grpcDrainTimeout         (10s, merged)
                              + telemetryFlushTimeout    (4s, merged)
                              + safetyMargin             (5s)
                              = 44s
```

Three things this arithmetic gets right that an earlier draft did not.

`serverDrainTimeout` does not appear as a separate term. Task 5 starts `brokerServer.Shutdown` at the beginning of the drain, so the HTTP drain happens *inside* `drainDeadline`; charging both would bill the same wait twice. The `serverDrainTimeout` call remains in the teardown as a backstop, but it can only be reached with an already-drained server, so it contributes nothing to the worst case. `metricsServer.Shutdown` shares it and is likewise not a separate term.

`drainDeadline` is a policy choice, not a derived value, and it is deliberately **not** tied to the ext_proc `message_timeout`.

An earlier revision set it to 8s on the reasoning that exceeding the 10s `message_timeout` would mean waiting on work Envoy had already abandoned. That was wrong. `message_timeout` bounds each individual ext_proc message — how long Envoy waits for *this process* to answer one `RequestHeaders` or `ResponseHeaders` exchange — not the lifetime of the HTTP request. A `tools/call` that spends a minute in an upstream tool completes every ext_proc exchange in milliseconds and is never close to the message timeout. Capping the drain below it would have cut healthy long-running requests at 8s, which is the opposite of what a drain is for.

So the deadline answers a different question: how long is it worth holding a terminating pod open for work that may still finish? Longer completes more requests and lengthens every rollout; shorter frees the pod sooner and abandons more. The default is 15s, which covers typical tool calls, and `spec.drain.deadlineSeconds` exists precisely because the right answer varies — a deployment fronting slow tools will want more, and CI can set it low to keep rollout-restart tests quick.

The only hard bound is the grace period: the deadline plus the other budgets must fit inside `terminationGracePeriodSeconds`, and since the controller derives that from the effective values, raising the deadline raises the grace period rather than risking a mid-drain kill.

The grace period is paid on every rollout, not only bad ones: `RestartDeploymentAndWait` (`tests/e2e/kubectl_helpers.go`) blocks until the old pod is gone, and with `replicas=1` and `maxUnavailable=0` that is the full period on every e2e that restarts the deployment. That is the cost side of a generous `drainDeadline`, and the reason it is a CRD field rather than a constant — CI can set it low while a production deployment fronting slow tools sets it high.

The constants live in an importable package (`internal/drain`) rather than in `cmd/mcp-broker-router`, because `main` cannot be imported and the controller must derive the pod spec from the same source. Duplicating them would reintroduce exactly the drift this arithmetic exists to prevent.

Two distinct claims are involved here and only one of them is guaranteed. The **local** arithmetic is sound by construction: the process cannot spend more than the sum of its own budgets, so it cannot outlast a grace period computed from them. The **propagation** assumption is not. Whether endpoint removal reaches Envoy within `drainPropagationDelay` depends on the endpoints controller, istiod convergence and cluster load, none of which the gateway controls, and Istio publishes no bound for it. 5s is a starting value drawn from common practice, not a guarantee. It must be validated against a real cluster before the design claims anything about it, and it should be tunable so an operator on a slow or large cluster can raise it. If propagation exceeds the delay, the pod stops accepting new stateful sessions while Envoy is still routing to it — the drain degrades to retryable errors rather than losing work, but the window is not eliminated.

### API Changes

The two operator-facing budgets are exposed on `MCPGatewayExtension`, following the shape `BackendPingIntervalSeconds` already establishes:

```go
// Drain configures graceful shutdown behaviour.
// +optional
Drain *DrainConfig `json:"drain,omitempty"`

type DrainConfig struct {
    // PropagationDelaySeconds is how long preStop sleeps to let endpoint
    // removal reach Envoy before the drain begins. Defaults to 5.
    // +optional
    PropagationDelaySeconds *int32 `json:"propagationDelaySeconds,omitempty"`

    // DeadlineSeconds bounds the wait for in-flight work before teardown
    // begins. Raising it completes more requests and lengthens every
    // rollout. Defaults to 15.
    // +optional
    DeadlineSeconds *int32 `json:"deadlineSeconds,omitempty"`
}
```

An earlier revision made these constants and deferred the CRD, on the reasoning that the controller owns the Deployment so there is nothing for an operator to override anyway. That reasoning was right about the mechanism and wrong about the need. `drainPropagationDelay` is the design's one unbounded assumption: endpoint propagation depends on cluster size, istiod load and CNI, none of which the gateway controls or can predict. A default that is correct on a kind cluster is not necessarily correct on a large production one, and an operator who discovers that cannot rebuild the controller to fix it. That is not a hypothetical future trigger, it is the expected case for someone.

The teardown budgets merged in #1390 stay as constants. They bound the process's own shutdown, which does not vary by cluster, and exposing them would invite operators to tune values whose only effect is how long a dying pod lingers.

The derivation invariant is preserved: the controller computes `terminationGracePeriodSeconds` from whatever the effective values are — CRD override or default — so the pod spec and the process can still never disagree. Raising either field raises the grace period with it; there is no combination an operator can set that makes the drain outlast the pod.

### Data storage

None. The lifecycle state is process-local and deliberately not persisted: it describes this pod's relationship to its own termination, and has no meaning to another replica.

## Failure-mode inventory

| Failure | Current behaviour | After this design |
| --- | --- | --- |
| Rollout while requests are in flight | Envoy routes to a terminating pod during propagation; ext_proc fails closed; local 5xx | `preStop` sleep covers propagation; requests served normally |
| New session arrives after SIGTERM | Backend session initialized, then abandoned mid-teardown | Refused with a retryable error; no orphaned backend session created |
| In-flight `tools/call` at SIGTERM | Cut at the socket when the servers stop | Waited for within `drainDeadline`; completes if it can |
| Long-lived ext_proc stream at SIGTERM | Bounded by `grpcDrainTimeout` (#1390), forced at 10s | Requests on it are waited for within `drainDeadline`; the stream itself is not, and the bounded teardown closes it |
| Drain exceeds its deadline | n/a | Forced into `terminating`, recorded in the drain span and log record, bounded teardown proceeds |
| `preStop` + drain exceeds grace period | Pod killed mid-drain | Grace period computed from the same budget constants, so the process cannot outspend it |
| Endpoint removal slower than `drainPropagationDelay` | Requests hit a terminating pod; ext_proc fails closed; local 5xx | Not eliminated. New sessions get a retryable error instead of a reset; existing sessions still route. Mitigated by raising the delay, not by the grace period |
| Node drain or eviction | Same as rollout, but no replacement pod is ready | Drain still bounded and clean; the window is an outage regardless |
| Crash or SIGKILL | Nothing runs | Nothing runs. Backend sessions are left to Redis TTL and the upstream's own timeout, the same as every legacy session today (#1363) |
| Upstream slow during teardown | Broker shutdown could block unboundedly | Bounded by `brokerDrainTimeout` (#1390) |

## Security Considerations

- **`failure_mode_allow` stays `false`.** Nothing in this design changes it. A draining router must still reject rather than bypass; the point is to stop traffic arriving, not to soften what happens when it does.
- **`/healthz` and `/readyz` must not leak state.** Both remain unauthenticated status codes with no body describing internal condition.
- **No new credential persistence.** The drain closes nothing that requires replaying upstream credentials, which is what kept #1363's durable-cleanup half out of scope.
- **Retryable errors must not be forgeable.** The drain response is generated by the router from process state, never from a client-supplied header, consistent with the existing rule that `x-mcp-*` metadata is router-set.

## Relationship to Existing Approaches

This builds directly on the bounded teardown from #1390 rather than replacing it: drain is what happens *before* that sequence, and the sequence remains the backstop when the drain deadline is hit. The existing Redis session store is unaffected — backend session mappings survive pod replacement exactly as they do today, and the drain deliberately does not close handles for sessions that remain valid, since a replacement pod is expected to keep using them.

## What this cannot promise

Not zero client-visible errors. If an upstream tool performs a side effect and the pod dies before delivering the response, the gateway cannot know whether retrying is safe. Once a streaming response has started, a broken stream may not be replaceable with a well-formed JSON-RPC error. The achievable goal is bounded disruption, completion of requests that can safely finish, and retryable signalling where possible.

On the ceiling: no rollout `Strategy` is set, so Kubernetes defaults apply and at `replicas=1` that means `maxSurge=1`, `maxUnavailable=0` — during `kubectl rollout restart` the replacement pod is Ready before the old one terminates, so draining genuinely avoids disruption. For node drain, eviction or crash there is no second pod and the window is an outage regardless of how clean the drain is.

## Future Considerations

- **Context-aware broker cleanup.** `mcpBrokerImpl.Shutdown` discards its context; `activeMCP.Stop` blocks on `<-a.manager.done` and the pooled-session drain performs a blocking upstream `DELETE` per entry. #1390 bounded the wait, not the work. Threading a context through would make the bound real, and the in-flight tracking added here is the natural place to build from.
- **Independent deployment of router and broker.** A stated Non-Goal elsewhere in the project, so not addressed here beyond recording what would change — see [Router concerns versus broker concerns](#router-concerns-versus-broker-concerns).
- **Durable cleanup obligations.** Declined in #1363 on security and lifetime grounds. If `Router202511` outlives expectations, or if a configurable replica count arrives, the analysis in that issue is the starting point.
- **Drain on config change.** The same machinery could quiesce a pod during a disruptive config reload rather than only at termination.

## Execution

See [tasks/tasks.md](tasks/tasks.md) for the implementation plan, [tasks/e2e_test_cases.md](tasks/e2e_test_cases.md) for e2e coverage, and [tasks/documentation.md](tasks/documentation.md) for the documentation plan.
