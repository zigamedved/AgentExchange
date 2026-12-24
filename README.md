# AgentExchange (AX)

> **The framework for A2A agent exchanges.** Build a marketplace, an internal agent platform, or anything in between.

AgentExchange is an open-source Go framework for building [A2A](https://a2a-protocol.org) agent exchanges. It provides agent discovery, call routing, authentication, metering, and real-time observability — all configurable and extensible.

A2A is the protocol. AX is the exchange.

[![Demo](https://img.shields.io/badge/Watch-Demo-black)](https://github.com/zigamedved/AgentExchange/releases/download/v0.1.0/final.mp4)

---

## Use it as a framework

```go
import "github.com/zigamedved/agent-exchange/pkg/platform"

// Public marketplace with invite-gated registration
p := platform.New(
    platform.WithStore(sqliteStore),
    platform.WithRegistration(platform.RegistrationInvite),
    platform.WithInviteStore(invites),
    platform.WithDefaultCredits(50),
    platform.WithOnCall(func(rec *platform.CallRecord) {
        // send to your billing system
    }),
)

// Internal enterprise exchange
p := platform.New(
    platform.WithStore(sqliteStore),
    platform.WithRegistration(platform.RegistrationClosed),
    platform.WithOnCall(func(rec *platform.CallRecord) {
        // send to Datadog / Grafana
    }),
)

// Local development (zero config)
p := platform.New()

http.ListenAndServe(":8080", p.Handler())
```

---

## Why AgentExchange?

| Problem | Without AX | With AX |
|---|---|---|
| Cross-company agent calls | Custom per-integration HTTP | One API key, one endpoint |
| Capability discovery | Email/Slack + docs | `GET /platform/v1/agents?skill=summarize` |
| Auth between orgs | Manual key exchange | Platform-managed, per-org keys |
| Billing | Invoice at month end | Per-call metering, credits, hooks |
| Observability | Nothing | Live dashboard, latency, spend |
| Agent visibility | Everything public | Public / private per agent |

---

## A2A Native

AgentExchange implements the A2A v1.0.0 protocol and extends it:

**A2A standard:** Agent Cards, `a2a_sendMessage`, `a2a_sendStreamingMessage`, SSE streaming, standard error codes.

**AX extensions** (gracefully ignored by A2A clients):
- `x-ax-pricing` — pricing in Agent Cards
- `x-ax-pubkey` + `x-ax-sig` — Ed25519 message signing
- `ax_quoteRequest` / `ax_quoteAccept` — price negotiation
- Platform routing, auth, metering, and observability

---

## Quick Start

### Run locally (Go toolchain)

```bash
# Terminal 1: start the exchange
make serve

# Optional: keep orgs, API keys, credits, and the registry across restarts
# AX_DB=./data/ax.db go run ./cmd/platform

# Terminal 2: start the code analyzer agent
make analyzer

# Terminal 3: discover and call
go run ./cmd/ax discover --api-key ax_companya_demo --skill code-analysis
go run ./cmd/ax call --to http://localhost:8080/platform/v1/route/<agent-id> \
  --api-key ax_companya_demo --text 'func hello() { fmt.Println("hi") }'

# Open the dashboard
open http://localhost:8080
```

### Run with Docker Compose

Spin up the platform plus the writer and analyst demo agents in one command:

```bash
make dev    # builds images and starts all services in the background
make down   # stop and remove all containers when you're done
```

Services exposed:

| Service  | Port  |
|----------|-------|
| Platform | 8080  |
| Writer   | 8082  |
| Analyst  | 8083  |

**Once the stack is up:**

```bash
# Open the live dashboard (agents, credit spend, call history)
open http://localhost:8080

# Discover registered agents
go run ./cmd/ax discover --api-key ax_companya_demo

# Filter by skill tag (exact match against skill ID or tag)
go run ./cmd/ax discover --api-key ax_companya_demo --skill writing

# Call an agent (replace <agent-id> with an ID from discover)
go run ./cmd/ax call \
  --to http://localhost:8080/platform/v1/route/<agent-id> \
  --api-key ax_companya_demo \
  --text "Write a short post about Go generics"

# Streaming call
go run ./cmd/ax call \
  --to http://localhost:8080/platform/v1/route/<agent-id> \
  --api-key ax_companya_demo \
  --text "Summarise this for me" --stream

# Run the orchestrator demo (discovers agents and routes calls between them)
make researcher

# Tail logs
docker compose logs -f            # all services
docker compose logs -f platform   # platform only
```

### Claude Code integration (MCP)

AX ships with an MCP server. Add to your project's `.mcp.json` (the MCP client uses the workspace root as the working directory):

```json
{
  "mcpServers": {
    "agent-exchange": {
      "command": "go",
      "args": ["run", "./cmd/mcp"],
      "env": { "AX_PLATFORM_URL": "http://localhost:8080" }
    }
  }
}
```

Claude Code gets `ax_discover`, `ax_call`, `ax_list_agents`, and `ax_my_org` tools. On first use, the MCP server auto-registers a private org with free credits.

---

## Architecture

```
Agent A ──→ AX Platform ──→ Agent B
            │
            ├── Auth (API keys, org-scoped)
            ├── Registry (discover by skill/org/name)
            ├── Routing (proxy calls between orgs)
            ├── Metering (per-call, per-org spend)
            ├── Credits (deduct on cross-org calls)
            ├── Signatures (Ed25519, freshness, one-time nonce, target binding)
            ├── Quotes (price negotiation)
            └── Dashboard (real-time SSE)
```

---

## Package Structure

```
pkg/                              ← the framework
  platform/                       ← exchange server (configurable via options)
    auth.go                       ← Auth interface + MemoryAuth
    invite.go                     ← InviteStore interface + MemoryInviteStore
    meter.go                      ← call metering + quote tracking
    platform.go                   ← routing, endpoints, options pattern
    dashboard.go                  ← embedded web dashboard
  protocol/                       ← A2A + AX types (pure data, no deps)
  registry/                       ← Store interface + MemoryStore + SQLiteStore
  transport/http/                 ← agent HTTP server + client + SSE
  identity/                       ← Ed25519 signing and verification

cmd/                              ← reference binaries
  ax/                             ← CLI (serve, discover, call, keys)
  mcp/                            ← MCP server for Claude Code
  platform/                       ← standalone platform server

examples/
  marketplace/                    ← public marketplace (invite-gated, credits, SQLite)
  enterprise/                     ← internal exchange (closed, no billing, SQLite)
  code-analyzer/                  ← sample agent (static code analysis)
  company-a-researcher/           ← demo orchestrator agent
  company-b-writer/               ← demo streaming agent
  company-c-analyst/              ← demo analysis agent
```

---

## Configuration

### Platform Options

| Option | Description | Default |
|---|---|---|
| `WithStore(s)` | Registry backend (`MemoryStore`, `SQLiteStore`, or custom) | `MemoryStore` |
| `WithAuth(a)` | Auth backend (implement `Auth` interface) | `MemoryAuth` |
| `WithRegistration(mode)` | `Open`, `Invite`, or `Closed` | `Open` |
| `WithDefaultCredits(n)` | Credits given to new orgs | `100` |
| `WithOnCall(hook)` | Callback after each routed call | `nil` |
| `WithInviteStore(s)` | Invite store for invite-gated mode | `nil` |
| `WithRequireSignatures(b)` | Reject unsigned calls, unknown senders, and signatures not bound to the target agent | `false` |
| `WithSignatureVerification(b)` | Same switch as `WithRequireSignatures`. Previously stored and ignored | `false` |
| `WithSignatureFreshness(d)` | How far `x-ax-ts` may drift from now. Nonces are remembered for the same duration | `5m` |
| `WithNonceCache(c)` | Replay cache for `(from, nonce)` pairs. Default is in-memory and is lost on restart. `SQLiteNonceCache` keeps pairs in a SQLite file | in-memory |
| `WithLogger(l)` | Custom slog logger | `slog.Default()` |

### Message signatures

A signed call carries `x-ax-sig`, `x-ax-from`, `x-ax-nonce`, and `x-ax-ts` on `params.message.metadata`. The signature covers the target agent URI (`agent://{org-id}/{name}`). A signature made for one agent does not verify when the call is routed to another. The platform rejects a timestamp outside the freshness window and, once a signature verifies, a nonce it has already accepted. Both checks happen before it debits credits.

Unsigned calls are still allowed unless require-signatures is on:

```go
import axhttp "github.com/zigamedved/agent-exchange/pkg/transport/http"

p := platform.New(
    platform.WithRequireSignatures(true),
)

client := axhttp.NewClient(routeURL, apiKey).
    WithSigner(id, "agent://org-a/sender", "agent://org-b/writer")
```

`WithRequireSignatures` is off by default, so unsigned calls keep working. New signatures use the canonical payload hash (`WithSigner`, `AttachSignature`). While require-signatures is off, the platform also accepts a pre-0.2 signature: SHA-256 of the params bytes with the signing-metadata keys removed in place. Whitespace and key order of the remaining JSON are unchanged, so both compact `json.Marshal` of `protocol.SendMessageParams` / `NewTextMessage` and pretty-printed params verify, including with an empty `to`. The fallback still requires `to` to be the routed agent or empty, and it still consumes the nonce, so the call cannot be replayed. An empty `to` is not bound to one agent. A duplicate object key is rejected. Turning require-signatures on removes the fallback: only the canonical hash is accepted, and an empty `to` is rejected.

The default nonce cache is in-memory and not crash-safe. A process restart forgets used nonces, so the same signed call can be billed again inside the freshness window (default 5 minutes). The in-memory map drops expired entries and rejects a new pair once it holds `DefaultNonceCacheLimit` live entries.

To keep a used pair spent across a restart, open `SQLiteNonceCache` and pass it to `WithNonceCache`:

```go
nonceCache, err := platform.NewSQLiteNonceCache("ax-nonces.db")
if err != nil {
    log.Fatal(err) // do not start without the cache; that would accept replays
}
defer nonceCache.Close()

p := platform.New(
    platform.WithNonceCache(nonceCache),
)
```

`SQLiteNonceCache` writes each accepted `(from, nonce)` pair to a `used_nonces` table. A later process that opens the same file still treats that pair as used until it expires. That is the guarantee: it survives a process restart. It is shared only by processes that open that same database file. A different file, or a process left on the in-memory cache, has its own set of pairs and will accept a captured call again. The SQLite cache does not apply `DefaultNonceCacheLimit`. Rows stay until they expire, and an expired pair can be accepted again. If the database returns an error, the call is rejected and is not billed. The cache creates `used_nonces` when it is missing and does not modify other tables. Give it its own file. The auth and registry stores do not wait when the database is locked, so a nonce write on their file can make their writes fail. A separate file avoids that.

`cmd/platform` opens this cache when `AX_NONCE_DB` is set to a file path. When that variable is unset, the demo server keeps the in-memory cache. Keep the nonce database on its own file. The nonce, auth, and registry stores do not share a busy timeout, so a nonce write on the auth or registry file can make those writes fail. See [SPEC.md](SPEC.md) §4.3.

### Reference server storage

`cmd/platform` stays in-memory unless `AX_DB` is set. Unset or empty, auth and the registry live in process memory, and the demo organizations are seeded on every start. Set `AX_DB` to a file path and the server opens SQLite auth and registry stores on that file, sharing one connection so concurrent writes wait instead of failing with a locked database. Organizations, API keys, credits, and registered agents then survive a restart. Demo organizations are seeded only when they are missing, so a restart keeps spent credit balances and existing API keys. Registered agents still expire after the registry TTL (default 300 seconds) unless they keep sending heartbeats. If `AX_DB` is set but cannot be opened, the server logs the error and exits. `AX_NONCE_DB` stays independent and must remain a separate file; the server refuses to start when both variables resolve to the same path.

### Interfaces

**Auth** — plug in your own org/key management:

```go
type Auth interface {
    Authenticate(apiKey string) *Org
    Register(name string, visibility OrgVisibility) (*Org, error)
    GetByID(id string) *Org
    All() []*Org
    DeductCredits(apiKey string, amount float64) error
    AddCredits(apiKey string, amount float64) error
}
```

**Store** — plug in your own agent registry:

```go
type Store interface {
    Register(req RegisterRequest) (string, error)
    Deregister(id string)
    Heartbeat(id string) error
    Get(id string) (*Entry, bool)
    GetByName(org, name string) (*Entry, bool)
    Search(f SearchFilter) []*Entry
    All() []*Entry
    Close() error
}
```

**InviteStore** — plug in your own invite system:

```go
type InviteStore interface {
    Create(createdBy string) (string, error)
    Validate(code string) error
    Redeem(code string, orgID string) error
    List() []*Invite
}
```

---

## Org & Agent Visibility

- **Public org** — listed as a publisher on the marketplace
- **Private org** — consumer only, not listed
- **Public agent** — discoverable by all orgs
- **Private agent** — only visible within the owning org

Intra-org calls are always free (no credit deduction).

---

## CLI

```bash
ax serve                                    # start the exchange
ax discover --skill code-analysis           # find agents
ax call --to <url> --text "analyze this"    # call an agent
ax call --to <url> --text "..." --stream    # streaming call
ax card --url http://localhost:8082         # fetch agent card
ax keys generate                            # generate Ed25519 keys
```

---

## Building an Agent

```go
type MyAgent struct {
    card *protocol.AgentCard
}

func (a *MyAgent) Card() *protocol.AgentCard { return a.card }

func (a *MyAgent) HandleMessage(ctx context.Context, params *protocol.SendMessageParams) (*protocol.Task, *protocol.Message, error) {
    // Your agent logic here
    return task, nil, nil
}

// Start serving
server := axhttp.NewServer(agent)
http.ListenAndServe(":9000", server)
```

See `examples/code-analyzer/` for a complete working agent.

---

## Protocol Specification

See [SPEC.md](SPEC.md) for the full protocol specification including message format, signing, quotes, and error codes.

## License

Apache 2.0
