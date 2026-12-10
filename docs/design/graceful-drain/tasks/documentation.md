# Graceful Drain — Documentation Plan

Design: [../graceful-drain-design.md](../graceful-drain-design.md)

Drain changes observable pod behaviour — pods take longer to terminate, and clients see a new retryable error during rollouts — so it needs user-facing documentation rather than design notes alone.

## User Guide (`docs/guides/`)

### When I want to deploy a new gateway version without disrupting users

When a platform engineer rolls out a gateway upgrade during working hours, they want to know what clients will experience so that they can decide whether a maintenance window is needed.

**Cover:**

- What a rollout looks like from the client's side: calls that fit inside the drain deadline complete, new sessions against the draining pod get a retryable error, the replacement pod is already serving
- The deadline boundary explicitly: a call that outlasts `drainDeadline` may lose its response when the bounded teardown begins. That is the contract, not a defect, and long-running tools should be sized against it
- Why `maxSurge` matters, and why node drain, eviction and crash are different from `kubectl rollout restart`
- That endpoint propagation is not something the gateway can bound; if a cluster is slow to converge, raising the propagation delay is the lever
- What is explicitly not promised: side-effecting tool calls whose response was lost, and streams already in progress

### When I want to understand why pods take longer to terminate

When a platform engineer notices termination taking tens of seconds after upgrading, they want to know whether that is expected so that they do not mistake a correct drain for a hung pod.

**Cover:**

- The termination sequence: `preStop` propagation delay, drain wait, bounded teardown
- How `terminationGracePeriodSeconds` is derived, and why it is computed rather than defaulted
- How to tell a slow drain from a stuck one

### When I want to observe drain behaviour

When a platform engineer investigates a slow rollout, they want the relevant signals so that they can diagnose it without reading pod logs.

**Cover:**

- The drain span and its matching structured log record: drain duration, requests completed, requests outstanding at the deadline, and whether termination was forced
- Why these are spans and logs rather than Prometheus metrics: the scrape endpoint closes before the pod exits
- What repeated forced terminations across rollouts indicate, and what to do about it
- Why drain-window telemetry is exported at all, given that OTel shutdown ordering was previously wrong

### When my client sees errors during a deploy

When an MCP client developer sees failures coincide with a gateway rollout, they want to distinguish retryable gateway errors from upstream tool failures so that their retry logic does the right thing.

**Cover:**

- The exact contract: HTTP 503 with `Retry-After`, JSON-RPC error code -32000, and what the client should do with it
- Whether the official Go SDK retries this transparently or surfaces it — Task 8 establishes which, and the guidance is either "your client will retry" or "your client must retry"
- Why a side-effecting tool call whose response was lost cannot be retried safely by the gateway on the client's behalf
- Existing sessions are unaffected by drain; reconnection is not required

### When my agent runs unattended across a rollout

When a non-interactive agent hits a gateway rollout mid-task, with no human to retry for it, its author wants the agent to recover on its own so that a routine deploy does not fail an unattended job.

**Cover:**

- Treat HTTP 503 with JSON-RPC -32000 on `initialize` as retryable, honouring `Retry-After` rather than retrying in a tight loop
- Bound the retries, so an agent does not spin through a long outage such as a node drain with no second replica
- A `tools/call` whose response was lost is not the same case: retry it only if the tool is idempotent, since the gateway cannot know whether the side effect happened
- Edge case: an agent holding an idle `GET /mcp` stream sees it close at the end of the drain and must reconnect, while its gateway session stays valid

### When I want my MCP server to behave well behind a gateway that drains

When an MCP Developer runs a server behind the gateway, they want to know what a gateway rollout does to their server so that they can size tool latency and session lifetime against it.

**Cover:**

- Drain never closes backend sessions that remain valid; the replacement pod keeps using them, so a routine rollout ends none of the server's sessions
- Tools that routinely run longer than `spec.drain.deadlineSeconds` may lose their response during a rollout; either keep them inside the deadline or ask the platform engineer to raise it
- Edge case: until the hairpin `DELETE` reaches the upstream (#1363), every legacy session the gateway stops using is only reclaimed by the server's own idle timeout, whether it expired, its pod was killed, or its client disconnected without terminating. The `go-sdk` default `SessionTimeout` of zero never closes them, so servers should set one

## Security Architecture (`docs/design/security-architecture.md`)

### When I want to confirm a draining pod cannot be exploited

When a security reviewer assesses the drain feature, they want assurance that a terminating pod cannot be induced into a weaker enforcement posture so that graceful shutdown does not become an attack window.

**Cover:**

- Draining changes when traffic stops arriving, never what happens to traffic that arrives; `failure_mode_allow` stays `false`
- The drain response is process-derived and cannot be induced by a client header
- No credential persistence is introduced, which is what kept durable cross-replica cleanup out of scope in #1363

## Release Notes (`docs/release-notes/`)

### When I want to know what changes for me on upgrade

When a platform engineer reads the release notes before upgrading, they want to know which observable behaviours change so that they can decide whether anything in their tooling or alerting needs adjusting first.

**Cover:**

- `terminationGracePeriodSeconds` is now set on the generated Deployment where it was previously defaulted — observable behaviour change, per `.claude/rules/breaking-changes.md`
- Pods take longer to terminate by design
- New retryable error during rollouts, and what clients should do with it

## API Reference (`docs/reference/`)

### When I want to tune drain timing for my cluster

When a platform engineer finds the default propagation delay too short for their cluster, they want to know which field to set and what it bounds so that they can fix it without rebuilding the controller.

**Cover:**

- `spec.drain.propagationDelaySeconds` and `spec.drain.deadlineSeconds` on `MCPGatewayExtension`, their defaults, and how to measure what the delay should be
- That `terminationGracePeriodSeconds` is derived from them and not settable directly
- That `deadlineSeconds` is a policy choice, not a value derived from any Envoy timeout: raising it completes more in-flight requests and lengthens every rollout

## Not required

No manual test cases: the rollout-under-load e2e covers the drain guarantee, which meets the bar in `.claude/rules/manual-test-cases.md` for adequate automated coverage.
