# Postmortem: reloads that changed a listener dropped requests, twice, for two different reasons

**Date:** 2026-11-19, during development · **Severity if in production:** sev-3. A fraction of a percent of requests failed during each reload that changed a listener's timeouts or protocol. Clients that don't retry would have seen errors on every such config push. · **Status:** fixed · **Blameless:** the author wrote both versions.

## Summary

edge-lb promises that a config reload drops nothing. The first test of that promise (`TestReloadUnderLoadDropsNothing`: 30 reloads under keep-alive load, changing endpoints and policy) passed from the start. A second test then changed something that needs a new server: a listener's idle timeout, which forces a new `http.Server`. It failed in two different ways in a row:

1. **Rebinding with SO_REUSEPORT reset connections.** 4 of 5,003 requests failed with `connection reset by peer`.
2. **After that was fixed, `http.Server.Shutdown` closed new connections without replying.** 6 of 4,862 requests failed with `EOF` on connections that had never been used before.

Both are fixed. Now 10 runs of 10 listener rebinds under load (about 96,000 requests) and 10 runs of 30 in-place reloads (about 250,000 requests) see 0 errors.

## Impact

None in production; this was found by a test before the first commit. If shipped: every reload that changed a listener's `read_header` or `idle` timeout, or its protocol, would have failed roughly 0.1% of in-flight requests. The failures were on fresh connections, which Go's HTTP client (and most others) won't retry automatically. Reloads that only change routes, clusters, endpoints, certificates or connection limits were never affected; those swap state in place without touching sockets.

## Detection

`TestReloadRebindsChangedListenerWithoutErrors`, written specifically because the first reload test never exercised a socket change. The test's error message includes whether the failed request's connection was fresh or reused (`httptrace.GotConnInfo`). That detail is what separated the two causes.

```
10 listener rebinds under load: ok=4999 errors=4  first_error="read: connection reset by peer"
10 listener rebinds under load: ok=4856 errors=6  first_error="EOF (conn reused=false idle=false)"
```

## Root cause 1: closing a SO_REUSEPORT socket drops its accept queue

The first design bound the new socket with `SO_REUSEPORT` alongside the old one, started serving on the new one, then shut the old one down. During the overlap, the kernel splits incoming connections between the two sockets. Connections that have completed the handshake but are still waiting in the old socket's accept queue when it closes are reset. This is a known property of SO_REUSEPORT on Linux, and it's why HAProxy and Envoy pass listening file descriptors to the new process instead of rebinding.

**Fix:** never close a socket that a successor still needs. Each bound socket has one acceptor goroutine. It hands accepted connections over a channel to whichever server generation is current (`socket` and `genListener` in `internal/lb/listener.go`). A reload that changes a listener's timeouts creates a new `http.Server` on the same socket. The old generation just stops reading from the channel. Nothing waits in a kernel queue that's about to disappear, and SO_REUSEPORT isn't needed at all, so the same code works on Windows.

## Root cause 2: `http.Server.Shutdown` drops a connection's first request

With the handoff in place, errors dropped from 4 to 1 per run, but some runs still failed with `EOF` on brand-new connections. Go's HTTP client retries a request that fails on a *reused* connection, because the server may have closed it as idle. A failure on a fresh connection is returned to the caller, so these were real client errors.

The cause is in `net/http` (Go 1.27.4, `server.go` around line 2084). After reading a request, `conn.serve` checks:

```go
if c.server.shuttingDown() {
    return
}
```

It returns, closing the connection without writing a response, even if this is the connection's first request. The drain path called `Shutdown()` on the old generation. A connection that generation had accepted just before the handoff, whose request was read after `Shutdown()` began, was closed unanswered. That behaviour is reasonable when the whole server is going away. It's wrong for a handoff, where the client should simply be served.

**Fix:** the drain doesn't call `Shutdown()`. In `drainListener` (`internal/lb/server.go`) it:
1. stops the generation accepting (closes its `genListener`), and waits for its `Serve` loop to return;
2. calls `SetKeepAlivesEnabled(false)`. Every connection then gets `Connection: close` on its next response and closes after it. Idle connections are closed straight away, which Go and other clients treat as retryable on a reused connection;
3. waits until the generation's connection count, tracked through `ConnState`, reaches zero, or the drain timeout passes;
4. only then calls `Close()`.

SIGTERM uses the same path, so a normal shutdown drains the same way.

## What went well

- The test reported whether the connection was fresh or reused. Without that, the two failure modes looked like one flaky test.
- The deliberate bug `drop-on-reload` (close and rebind everything on reload) was already in place, and `TestInjectedBugsAreCaught` confirmed the zero-drop check catches it.

## What went wrong

- The first reload test covered only the easy kind of reload, and passed. Zero drops was being claimed for every reload while only one kind had been tested.
- A standard-library shutdown function was assumed to be safe for a handoff without reading what it does to connections in flight.

## Action items

- [x] Socket handoff with one acceptor per socket (`internal/lb/listener.go`).
- [x] A drain that doesn't call `Shutdown()` (`internal/lb/server.go`).
- [x] `TestReloadRebindsChangedListenerWithoutErrors`. It passed 10 times out of 10 before commit.
- [ ] Not done: handing sockets to a *new process* (binary upgrade without a restart). Today an upgrade means a restart, and the restart drains through the same code, but the listening socket closes. See Limits in the README.
