# API Server Architecture

Activity is a [Kubernetes aggregated apiserver][apiserver-aggregation] that
provides [audit log] querying capabilities backed by [ClickHouse].

## Overview

Activity follows the Kubernetes [aggregated API server
pattern][apiserver-aggregation], seamlessly integrating with the Kubernetes API
surface.

**Key Characteristics:**
- **Ephemeral Resources**: `AuditLogQuery` executes immediately and returns
  results without persistence
- **ClickHouse Storage**: High-performance querying of time-series audit data
- **CEL Filtering**: Powerful filtering using [Common Expression Language][cel]
- **Scope-aware**: Multi-tenant query isolation based on user context
- **Observable**: Full [OpenTelemetry] tracing and [Prometheus] metrics
- **Declarative-friendly time ranges**: Supports relative time range queries
  with the `now-30d` syntax

[opentelemetry]: https://opentelemetry.io
[cel]: https://cel.dev
[apiserver-aggregation]:
    https://kubernetes.io/docs/concepts/extend-kubernetes/api-extension/apiserver-aggregation/
[clickhouse]: https://clickhouse.com/docs
[audit log]: https://kubernetes.io/docs/tasks/debug/debug-cluster/audit/
[prometheus]: https://prometheus.io

## Architecture Diagram

```
┌──────────────────────────────────────────────────────────────┐
│                      Kubernetes API Server                   │
│                                                              │
│  ┌────────────────────────────────────────────────────────┐  │
│  │          APIService Registration                       │  │
│  │  activity.miloapis.com/v1alpha1 → activity-apiserver   │  │
│  └────────────────────────────────────────────────────────┘  │
└──────────────────────────────┬───────────────────────────────┘
                               │ Proxied requests for
                               │   activity.miloapis.com
                               ▼
┌──────────────────────────────────────────────────────────────┐
│              Activity API Server (Aggregated)                │
│                                                              │
│  ┌────────────────────────────────────────────────────────┐  │
│  │  HTTP Layer (OpenTelemetry Instrumentation)            │  │
│  └─────────────────────┬──────────────────────────────────┘  │
│                        ▼                                     │
│  ┌────────────────────────────────────────────────────────┐  │
│  │  REST Storage (AuditLogQuery)                          │  │
│  │  - Validation & scope extraction                       │  │
│  └─────────────────────┬──────────────────────────────────┘  │
│                        ▼                                     │
│  ┌────────────────────────────────────────────────────────┐  │
│  │  ClickHouse Storage Layer                              │  │
│  │  - CEL → SQL compilation                               │  │
│  │  - Cursor-based pagination                             │  │
│  └─────────────────────┬──────────────────────────────────┘  │
└────────────────────────┼─────────────────────────────────────┘
                         ▼
              ┌──────────────────┐
              │   ClickHouse     │
              └──────────────────┘
```

## Core Components

### API Server Core

Implements the Kubernetes API server pattern with:
- Audit data queried from ClickHouse
- OpenTelemetry HTTP instrumentation for all requests
- Separate metrics endpoint (`:8080`) from secure API (`:6443`)
- OpenAPI v3 documentation generation

### REST Storage

Handles `AuditLogQuery` resource operations:
- Ephemeral resource (only `Create` implemented)
- Extracts user scope from context
- Validates time ranges (RFC3339 or relative format like "now-7d")
- Validates filters and page sizes
- Converts errors to Kubernetes API errors

### ClickHouse Storage

Manages all ClickHouse interactions:
- Compiles CEL filters to SQL
- Injects scope-based filtering
- Implements cursor-based pagination
- Tracks performance metrics

### CEL Filter Engine

Translates CEL expressions to ClickHouse SQL.

**Supported fields:**
- `auditID`, `verb`, `stageTimestamp`
- `objectRef.{namespace,resource,name}`
- `user.username`
- `responseStatus.code`

**Example:**
```cel
verb == 'delete' && objectRef.namespace == 'production'
```

### Scope Management

Multi-tenant query isolation extracted from user context:
- **Platform**: All events
- **Organization**: Organization-scoped events
- **Project**: Project-scoped events

## Request Flow

```mermaid
sequenceDiagram
    actor User
    participant kubectl
    participant K8s API Server
    participant Activity API
    participant REST Storage
    participant CEL Engine
    participant ClickHouse

    User->>kubectl: kubectl apply -f query.yaml
    kubectl->>K8s API Server: POST /apis/activity.miloapis.com/v1alpha1/auditlogqueries

    Note over K8s API Server: Authentication & Authorization
    K8s API Server->>K8s API Server: Authenticate user
    K8s API Server->>K8s API Server: Check RBAC permissions

    K8s API Server->>Activity API: Proxy request via APIService
    Note over Activity API: OpenTelemetry trace started

    Activity API->>REST Storage: Create(ctx, query)

    Note over REST Storage: Validation Phase
    REST Storage->>REST Storage: Extract scope from user context
    REST Storage->>REST Storage: Validate time range & page size

    Note over REST Storage,CEL Engine: CEL Filter Compilation
    REST Storage->>CEL Engine: Compile(filter expression)
    CEL Engine-->>REST Storage: SQL WHERE clause

    Note over REST Storage: Scope Filter Injection
    REST Storage->>REST Storage: Combine CEL + Scope + Time filters

    REST Storage->>ClickHouse: SELECT * FROM events WHERE ...
    ClickHouse-->>REST Storage: Event rows

    REST Storage->>REST Storage: Generate pagination cursor
    REST Storage-->>Activity API: AuditLogQuery with results

    Activity API-->>K8s API Server: Response
    K8s API Server-->>kubectl: Response
    kubectl-->>User: Display results + cursor
```

## Pagination

The API uses cursor-based pagination for efficient, consistent results.

**How it works:**
- A page ends at `limit` results or at `--max-page-bytes` of JSON, whichever
  comes first
- A single result larger than that is returned on a page of its own
- The cursor holds the position of the last result
- Next page uses cursor in `spec.continue`
- Empty cursor (`""`) indicates end of results; a short page does not

**Best practices:**
- Complete pagination within 1 hour
- Use identical parameters between pages
- Don't persist cursors

## Memory and Concurrency

The server holds a page in memory while it decodes the results and writes the
response, which takes several times the size of the page. Three flags bound
this:

| Flag | Default | Bounds |
|------|---------|--------|
| `--max-page-bytes` | 4194304 | JSON size of the results on a page |
| `--max-concurrent-searches` | 6 | Searches served at once |
| `--max-concurrent-searches-per-user` | 2 | Searches served at once for one user |

With the defaults, six full pages at once peaked at about 310 MiB, so they suit
a 512 MiB memory limit. Raise the limit before raising the flags.

These limits cover audit log, activity and event queries, policy previews, and
lists of activities and events. A search waits up to 10 seconds for its turn,
then gets a `429 Too Many Requests` response with a `Retry-After` header.
Kubernetes clients retry these on their own.

A search holds its turn until its response is written, and has 30 seconds to
write it. After that the server ends the response and the client sees a
connection error. A full page needs about 1.1 Mbit/s to arrive in that time
without compression, so a client on a slower link should accept gzip or ask for
a smaller `limit`. The server also closes any connection that accepts no data
for 30 seconds.

## External References
- [Kubernetes API Conventions][api-conventions]
- [Aggregated API Servers][apiserver-aggregation]
- [Common Expression Language (CEL)][cel]
- [ClickHouse Documentation][clickhouse]

[api-conventions]:
    https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md
