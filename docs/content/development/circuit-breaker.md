---
title: "Olla Circuit Breaker - Automatic Failure Protection"
description: "Learn how Olla's circuit breaker automatically protects LLM infrastructure by isolating failing endpoints and managing recovery for reliable service operation."
keywords: ["circuit breaker", "failure protection", "endpoint isolation", "automatic recovery", "fault tolerance", "olla reliability"]
---

# Circuit Breaker

The circuit breaker pattern protects your LLM infrastructure by automatically isolating failing endpoints and allowing them to recover.

> :memo: **Default Configuration**
> ```yaml
> # Circuit breaker settings (hardcoded for reliability)
> # Failure threshold: 5 consecutive failures
> # Timeout: 30 seconds
> # Half-open test: 1 request
> ```
> **Key Settings**:
>
> - Opens after 5 consecutive transport failures
> - Waits 30 seconds before testing recovery
- Closes at once, with its count cleared, when a health check finds the endpoint back after an outage
> - One successful request in half-open state closes the circuit
>
> **Note**: These values are currently hardcoded and not configurable via YAML or environment variables.

## How It Works

The Olla proxy engine has a circuit breaker for each endpoint to prevent cascading failures:

```mermaid
stateDiagram-v2
    [*] --> Closed
    Closed --> Open: Failure threshold reached
    Open --> HalfOpen: Timeout expires
    Open --> Closed: Health check finds the endpoint back
    HalfOpen --> Closed: Success
    HalfOpen --> Open: Failure
    Closed --> Closed: Success
```

### States

**Closed (Normal Operation)**

- Requests flow normally to the endpoint
- Failures are tracked
- Transitions to Open when failure threshold exceeded

**Open (Circuit Tripped)**

- All requests immediately fail without contacting endpoint
- Allows the endpoint time to recover
- Automatically transitions to Half-Open after timeout

**Half-Open (Testing Recovery)**

- Limited requests allowed through to test recovery
- Success transitions back to Closed
- Failure returns to Open state

## Implementation Details

The state machine is in `internal/adapter/resilience/circuit_breaker.go`. The proxy engine (`internal/adapter/proxy/olla/service.go`) keeps one breaker per endpoint.

### Configuration

Circuit breaker parameters are currently hardcoded in the implementation:

| Parameter | Value | Description |
|-----------|-------|-------------|
| **Failure Threshold** | 5 consecutive failures | Trips the circuit |
| **Timeout** | 30 seconds | Time before testing recovery |
| **Half-Open Tests** | 1 successful request | Required to close circuit |

### Failure Detection

The circuit breaker tracks these failure conditions:

- Connection timeouts
- Request timeouts
- Connection refused errors
- Connection closed before a response (EOF) on a fresh connection; an EOF on a reused keep-alive connection is the backend's idle timeout racing the request and is not counted
- DNS resolution failures
- Other transport-layer errors

!!! note "HTTP 5xx responses"
    The breaker records a failure only on transport errors (connection refused, timeout, DNS failure). When `RoundTrip` succeeds it calls `RecordSuccess` regardless of `resp.StatusCode`, so a backend returning HTTP 5xx does **not** trip it. This is the gap tracked in [issue #144](https://github.com/thushan/olla/issues/144).

### Recovery Process

1. After 30 seconds in Open state, transitions to Half-Open
2. One request is allowed through as a test
3. If that request succeeds, the circuit closes immediately
4. Any failure returns to Open state

An outage is another matter. Once a health check has found the endpoint back, nothing is left to test: the next request closes the circuit and clears the count, and all requests pass. If requests still fail while the health checks pass, five failures open it again.

## Integration with Health Checking

Health checks do not go through the breaker, so they always ask the endpoint itself. A request that cannot connect takes its endpoint out of use at once, and a health check brings it back. The breaker is for the rest: endpoints that pass their health checks while requests to them fail.

## Observability

### Metrics

Circuit breaker state is tracked internally and affects:

- Request routing decisions
- Structured logging

## Best Practices

### Tuning for Your Environment

While parameters are hardcoded, you can influence behaviour through:

1. **Health Check Intervals**: More frequent checks detect issues faster
2. **Request Timeouts**: Shorter timeouts trigger circuit breaker sooner
3. **Endpoint Priorities**: Route away from flaky endpoints

### Monitoring

Watch for these patterns:

- Frequent circuit trips indicate endpoint instability
- Long recovery times suggest capacity issues
- Cascading trips may indicate broader problems

### Testing Circuit Breakers

Test your circuit breaker behaviour:

```bash
# Simulate endpoint failure
docker stop ollama-instance

# Watch circuit breaker activate
curl http://localhost:40114/internal/status

# Restart endpoint
docker start ollama-instance

# Monitor recovery
watch -n 1 curl http://localhost:40114/internal/status
```

## Limitations

Current implementation limitations:

- Parameters not configurable via YAML
- No per-endpoint customisation
- The Olla proxy publishes a `circuit_breaker.open` event on the internal eventbus when a circuit opens; there are no external webhooks
- HTTP 5xx responses do not trip the circuit breaker (issue #144)

## Future Enhancements

Planned improvements:

- Configurable thresholds and timeouts
- Per-endpoint circuit breaker settings
- Circuit breaker events for monitoring
- Adaptive thresholds based on load
- Manual circuit breaker control API

## Related Documentation

- [Health Checking](../concepts/health-checking.md) - Endpoint monitoring
- [Load Balancing](../concepts/load-balancing.md) - Request distribution
- [Architecture Overview](overview.md) - System design

## Technical Reference

For implementation details, see:

- `internal/adapter/resilience/circuit_breaker.go` - The state machine
- `internal/adapter/health/checker.go` - Health checking
- `internal/adapter/proxy/olla/service.go` - Olla proxy circuit breaker (threshold 5)
- `internal/adapter/balancer/` - Load balancer integration