# Liferay Tunnel (lfr-tunnel) Routing & Architecture Guide

This guide provides a detailed technical overview of how `lfr-tunnel` handles dynamic subdomain routing, SSL offloading, Liferay header injection, connection resilience, user authentication, and data plane security.

---

## 1. Sequence Diagram: Registration & Handshake

This diagram shows the setup process when a developer starts the client CLI (`lfr-tunnel`). The client registers its ports, gets dynamic ports assigned by the gateway daemon (`lfr-tunneld`), and establishes the WebSocket control connection.

```mermaid
sequenceDiagram
    autonumber
    actor Dev as Developer Machine
    participant Client as lfr-tunnel CLI
    participant GW as lfr-tunneld Gateway
    participant ChiselSrv as Embedded Chisel Server

    Dev->>Client: Run: lfr-tunnel --subdomain alpha-se
    Note over Client: Scans workspace for client-extension.yaml<br/>Detects ports (e.g., 8080, 3000)
    
    Client->>GW: POST /api/register (subdomain: alpha-se, ports: [8080, 3000])
    Note over GW: Validates shared auth token<br/>Checks if subdomains are available<br/>Allocates free local ports (e.g. 10001, 10002)
    GW->>ChiselSrv: AddUser(username: session_token, allowedRemotes: [10001, 10002])
    GW-->>Client: 200 OK (session_token, remotes: [R:10001:localhost:8080, R:10002:localhost:3000])
    
    Client->>ChiselSrv: Connect wss://tunnel.domain.com/ (Auth: session_token)
    ChiselSrv-->>Client: Handshake successful & expose local ports 10001/10002 on Gateway
    Note over Client, ChiselSrv: Tunnel active. WebSocket control channel established.
```

---

## 2. Flowchart: HTTP Request Routing & Header Injection

This flowchart explains the routing path of an incoming public HTTP/HTTPS request arriving at the gateway. It details how the request is matched, how headers are rewritten, and how offline fallbacks are served.

```mermaid
graph TD
    A[Visitor visits: https://alpha-se.domain.com/web/guest] --> B{Host Match?}
    
    %% Match Control Domain
    B -->|Host == tunnel.domain.com| C{Path / Handshake?}
    C -->|Path: /api/register| D[Route to Registration API]
    C -->|Header: Upgrade: websocket| E[Proxy to Chisel Server on 127.0.0.1:8081]
    C -->|Other Paths| F[Serve welcome page: Gateway Online]
    
    %% Match Tunnel subdomains
    B -->|Host == *.domain.com| G{Is subdomain registered?}
    
    G -->|No| H[Serve Liferay-themed 502 Offline Page]
    
    G -->|Yes: Map to port 10001| I{Gateway reverse proxies to 127.0.0.1:10001}
    I -->|TCP Connection Refused <br/> local machine off| H
    I -->|TCP Connection Successful| J[Inject Headers:<br/>X-Forwarded-Host: alpha-se.domain.com<br/>X-Forwarded-Proto: https<br/>X-Forwarded-For: visitor-ip<br/>X-Real-IP: visitor-ip]
    J --> K[Forward traffic down WebSocket tunnel]
    K --> L[lfr-tunnel CLI receives request]
    L --> M[Deliver to Local Liferay instance on localhost:8080]
```

---

## 3. Deployment Topology (Production Setup)

In production, it is best practice to run a reverse proxy like **Caddy** or **Nginx** in front of `lfr-tunneld`. This setup simplifies wildcard SSL certificate acquisition (using Let's Encrypt DNS-01 or HTTP-01 challenges) and acts as the public TLS termination point.

```
                      ┌───────────────────────────────────────────┐
                      │              Public Internet              │
                      │       (DNS: *.liferay-tunnel.com)         │
                      └─────────────────────┬─────────────────────┘
                                            │ (HTTPS - Port 443)
                                            ▼
                      ┌───────────────────────────────────────────┐
                      │          Caddy / Nginx Server             │
                      │    - Terminated Wildcard SSL Certificate  │
                      │    - Forwards raw HTTP traffic to gateway │
                      └─────────────────────┬─────────────────────┘
                                            │ (HTTP - Port 80)
                                            ▼
                      ┌───────────────────────────────────────────┐
                      │          lfr-tunneld Gateway              │
                      │    - Listens on 127.0.0.1:80              │
                      │    - Coordinates /api/register            │
                      │    - Runs Chisel Server on localhost:8081 │
                      └─────────────────────┬─────────────────────┘
                                            │
                                  ┌─────────┴─────────┐
                        (Port 10001)│                 │(Port 10002)
                                    ▼                 ▼
                               ┌─────────┐       ┌─────────┐
                               │ Chisel  │       │ Chisel  │
                               │Session 1│       │Session 2│
                               └────┬────┘       └────┬────┘
                                    │                 │
              (WebSockets) ─────────┘                 └────────── (WebSockets)
```

---

## 4. Why Header Injection is Vital for Liferay

Liferay instances build internal redirects, absolute asset links, and OAuth redirect URIs using details from the incoming HTTP request. Without proper header configuration, using a reverse proxy results in broken links and infinite login redirect loops.

Here is how `lfr-tunnel` resolves this:

1. **`X-Forwarded-Host`**
   - **What it does**: Informs Liferay of the public-facing domain name (e.g., `alpha-se.domain.com`).
   - **Why Liferay needs it**: If the gateway forwards the request to `127.0.0.1:10001`, Liferay sees a local address. By injecting `X-Forwarded-Host`, Liferay respects the virtual host configuration and generates links pointing to the public domain name instead of `localhost`.
2. **`X-Forwarded-Proto`**
   - **What it does**: Tells Liferay whether the original request was encrypted (`https`).
   - **Why Liferay needs it**: Because Caddy/Nginx offloads SSL at the boundary, the connection down to `lfr-tunneld` and local Liferay is HTTP. If Liferay does not receive `X-Forwarded-Proto: https`, it will construct URLs using `http://` (unsecure), causing browsers to block mixed content or trigger OAuth redirect mismatches.
3. **`X-Forwarded-For` / `X-Real-IP`**
   - **What it does**: Passes the remote visitor's IP down the pipeline.
   - **Why Liferay needs it**: Used for security auditing, IP-based access policies, and audit logs inside the Liferay instance.

---

## 5. Client Resiliency & Self-Cleaning Resource Management

`lfr-tunnel` is designed for long-term server runtime with zero manual resource maintenance:

- **Infinite Reconnection Loop**: If a developer closes their laptop or loses internet connectivity, the `lfr-tunnel` CLI automatically reconnects in the background using an exponential backoff retry loop.
- **Dynamic Port Reclamation**: When the client goes offline, the gateway Chisel engine drops the TCP port listeners on the VPS. The gateway's cleanup loop detects this:
  1. Every 10 seconds, the gateway sweeps all active leases.
  2. It attempts a fast TCP dial check on `127.0.0.1:LocalPort`.
  3. If the connection fails (refused), the gateway deletes the session lease, frees the port back into the port pool, and removes the credentials from the Chisel user database via `DeleteUser(sessionToken)`.
  4. This prevents memory leaks and ensures developer subdomains are immediately freed for others to use if abandoned.

---

## 6. Configurable Domain Routing

The `lfr-tunnel` routing system is designed to support any domains you control. The gateway operator configures the domains via the `domains` list parameter in `server-config.yaml`. All wildcard subdomain routing, registration validation, and public URL generation are driven by these values.

Any dynamic registration request (`/api/register`) with a `subdomain_prefix` is mapped to a wildcard on **one** of the issuable domains — chosen by `domain_allocation_rule`, see below. Registering on every configured domain was [#1153](https://github.com/peterrichards-lr/lfr-tunnel/issues/1153): a user who never asked for a domain ended up holding all of them.

A `Host` matching neither a **control host** (a configured domain, or `tunnel.`/`portal.`/`api.` on one, plus `localhost`, `127.0.0.1` and each edge node's own name) nor an active lease is answered by the offline page — HTML with a 404 or 503 — rather than routed. Note that a **custom domain** matches no configured domain and is served normally; see [custom_domains.md](custom_domains.md).

### `domains` vs `tunnel_domains`: what a gateway *serves* is not what it *issues*

Two lists, and the difference matters to anything that classifies a hostname:

| Key | Meaning |
|---|---|
| `domains` | every name this gateway **answers on**. On an edge this includes regional names such as `in.example.com` and `aws-edge-in.example.com`, which it needs for direct and internal addressing. |
| `tunnel_domains` | the subset a lease may actually be **issued on**. Empty (the default) means every entry in `domains` is eligible, which is correct for a single-gateway deployment and for the control plane. |

An edge sets `tunnel_domains` to the shared apex on purpose. A lease issued on a regional name puts
the serving node into the visitor's URL, so the URL would change the moment the client moved to
another gateway — exactly what a planned move is meant to avoid. The region belongs in DNS
resolution, not in the name a visitor types
([#1285](https://github.com/peterrichards-lr/lfr-tunnel/issues/1285)).

### Discovering them: `supported_domains` on `/api/version`

`GET <server_url>/api/version` returns a `supported_domains` array. It is **unauthenticated** — no
token, no session — because a client has to be able to ask before it has a tunnel. Its value is
stable, so cache it **in your own application**: the response is sent `no-store`, so an HTTP cache
will not do it for you. Integrations should treat it as a supported field rather than an
implementation detail.

```bash
curl -s https://tunnel.example.com/api/version | jq .supported_domains
# ["example.com", "example.net"]
```

Three things about it that are not guessable from the name:

1. **It is the issuable set, not the served set.** It resolves `tunnel_domains` when that is set and
   falls back to `domains` otherwise. That is deliberately the more useful answer: the question an
   integration is really asking is *"can a subdomain be leased here, so should I split this hostname
   and request one?"* A name a gateway answers on but never issues from would make a caller split it
   and advertise a public URL that no lease backs.
2. **A missing or `null` value means "fall back", never "this gateway serves nothing."** The key
   was added in **v1.43.15**; every gateway since always sends it, and a gateway older than that
   omits it entirely. `null` is also reachable, from a gateway with no `domains` configured. Treat
   both as *use your own configured list* — treating either as an empty set classifies every
   hostname as external.
3. **It does not enumerate custom domains or subdomain leases**, and must not be extended to.
   Those are per-user resources, and this endpoint takes no credentials — it advertises gateway-wide
   configuration.

**The integration pattern**, for something classifying a configured hostname into "a gateway base
domain", "a host on one" or "an external domain":

- Fetch once per gateway and cache it, **keyed on the gateway URL you fetched from** rather than on
  the hostname you are classifying. Two gateways that share a bootstrap domain would otherwise
  overwrite each other's entry.
- **That URL must be a control host.** `/api/version` is only served on the control hosts listed
  above; a *tunnel* host proxies it to the developer's local application. Fetching
  `https://foo.example.com/api/version` does not return a JSON error — it returns whatever that
  laptop serves, or the offline page. Ask the gateway, never the tunnel.
- A built-in list of domains survives as a **seed**, not as the answer: you need one domain to build
  the URL you fetch from. What this removes is hardcoding the *complete* list, which is the part
  that is wrong the moment a deployment adds a gateway you were never told about.
- Never block a classification on the fetch. On a miss, use the seed and carry on — that also keeps
  an offline or dry-run path working with no network at all.

---

## 7. Security Architecture: DDOS & Rate Limiting

Because `lfr-tunnel` routes raw internet traffic directly to developers' local laptops, robust edge-level security is critical to prevent malicious scrapers or volumetric Application-Layer DDOS attacks from crashing local Liferay/Tomcat instances. 

We implemented a **Native Go IPS (Intrusion Prevention System)** and Rate Limiting strategy instead of relying on OS-level tools like `fail2ban` or `iptables`.

### Why Native Go over `fail2ban`?
Integrating web dashboards with `fail2ban` requires the Go application to execute shell commands as `root` (`sudo iptables`), which introduces a massive security vulnerability. By implementing the defense layers entirely natively in Go memory space:
1. It executes in microseconds (no disk I/O or shelling out).
2. It is highly secure (no `root` privileges required).
3. The security model is portable (functions perfectly in a Docker container or on a bare-metal VPS).

### Defense Layers
1. **API Rate Limiting & Auto-Ban IPS**: 
   The control plane (`/api/*`) is protected by a global memory token bucket (10 requests per second). If an IP violates this limit 50 times in a short window, the server automatically executes a ban, writes a `system.auto_blacklisted` event to the SQLite database, and returns a hard `403 Forbidden` for all subsequent requests until an Admin unbans the IP via the Web Dashboard.
2. **Subdomain Data Plane Limiting**: 
   A global Admin ceiling (`MaxTunnelRateLimit`) limits traffic flow across all tunnels. Furthermore, a developer can start the CLI with `lfr-tunnel -rate-limit 5` to restrict incoming traffic hitting their specific laptop to 5 requests per second, protecting fragile local runtime environments from sudden traffic surges.

---

## 8. Client-Side Interceptor Architecture

To achieve feature parity with premium tunneling solutions like `ngrok`, `lfr-tunnel` implements a highly capable **Client-Side Interceptor Engine** (`pkg/client/interceptor.go`). 
Rather than passing the Chisel connection directly to the target local Liferay instance, the `lfr-tunnel` CLI transparently injects a reverse proxy on a dynamic local port *between* the tunnel and Tomcat.

```mermaid
graph TD
    subgraph Gateway ["lfr-tunneld Gateway (VPS)"]
        Visitor["Visitor Request"] --> GWProxy["Gateway Proxy"]
    end
    
    subgraph ClientMachine ["Local Developer Machine"]
        GWProxy -->|"Encrypted Tunnel"| CLIChisel["Chisel Client Connection"]
        CLIChisel --> Interceptor["Interceptor Reverse Proxy (Dynamic Port)"]
        
        Interceptor -->|"Buffer Request/Response"| InspectorDB["In-Memory Payload History"]
        InspectorDB -->|"Serve SPA UI"| InspectorUI["Inspector Dashboard (localhost:4040)"]
        
        Interceptor -->|Is Maintenance Mode?| Decision{Check state}
        Decision -->|Yes| MaintPage["Return 503 Maintenance HTML (Liferay themed)"]
        Decision -->|No| HeaderMod["Inject Custom Headers (-add-header)"]
        
        HeaderMod -->|"Forward Request"| Tomcat["Local Liferay/Tomcat (localhost:8080)"]
    end
```

### Key Capabilities

1. **Header Manipulation (`-add-header`)**:
   SEs can inject arbitrary HTTP headers (e.g., `-add-header "X-Bypass-CORS: true"`) at runtime. The interceptor injects these into every incoming request before Liferay sees them, bypassing restrictive local domain configurations without touching Tomcat config files.
2. **Local Traffic Inspector (`http://localhost:4040`)**:
   The interceptor buffers the last 100 HTTP requests and their corresponding responses (up to 10KB of body payloads each). It serves a rich, real-time SPA dashboard via `//go:embed` on `localhost:4040` (automatically binding to `0.0.0.0` inside containerized execution to support host port mapping, or custom interfaces via the `LFT_INSPECTOR_BIND` environment variable). SEs can watch Webhooks hit their local machine and inspect the exact JSON payloads natively.

   **4040 is a starting point, not a guarantee.** If the port is already held — a second client on the same machine is the usual way — `StartInspector` increments and retries up to ten times, so the second Inspector comes up on 4041. Because the page is embedded, it cannot know which one it is: it ships with a `__LFT_INSPECTOR_PORT__` placeholder that `RenderDashboardHTML` rewrites with the bound port as the page is served, and the translated `client_listening` string carries a `{0}` token the page substitutes the same value into. Before #2190 the port was baked into all six translations and both Inspectors claimed 4040, which is the wrong way round — the log line was correct and the screen was not.
3. **Maintenance Mode**:
   From the Inspector dashboard, developers can instantly toggle **Maintenance Mode**. The interceptor ceases forwarding traffic to Tomcat and immediately returns a `503 Service Unavailable` with a Liferay-branded fallback HTML page. This allows SEs to reboot their local Tomcat without killing the `lfr-tunnel` process or losing their claimed subdomain.

---

## 9. Client Release Integrity & Checksums Architecture

To ensure secure downloads and preserve binary integrity during client self-upgrades (`lfr-tunnel -upgrade`), `lfr-tunnel` compares the local binary's SHA256 hash against a centralized `checksums.txt` file generated during the automated build process.

Because of browser security policies and server-level routing constraints, this checksum verification relies on a decoupled, CORS-free storage design:

### The Problem: CORS and Network Blocks
1. **GitHub Releases CORS Limitations:** Standard client-side `fetch()` requests from the user portal directly to GitHub Release assets (e.g., `releases/latest/download/checksums.txt`) are blocked by browsers. This happens because GitHub redirects these requests to Azure Blob Storage without including the necessary CORS headers on the intermediate `302 redirect` response.
2. **VPS Network Restrictions:** Bypassing this via a server-side proxy endpoint fails because the VPS gateway environment has strict network restrictions (or IP bans from GitHub DDoS defenses) that block outbound HTTPS traffic to `github.com` and `api.github.com` on port 443.

### The Solution: Decoupled 'checksums' CDN Branch
To bridge this gap, the project utilizes a dedicated, unprotected **`checksums`** branch on GitHub:
1. **GitHub Actions Automation (`release.yml`):** During the automated release workflow, the runner compiles the binaries, calculates the SHA256 hashes, generates `checksums.txt`, and commits/pushes this file directly to the unprotected `checksums` branch.
2. **CORS-Enabled CDN Delivery:** Because Fastly's edge CDN for `raw.githubusercontent.com` natively supplies `Access-Control-Allow-Origin: *` CORS headers and is fully reachable by both the browser and the VPS, the client portal can safely fetch the checksums directly from `https://raw.githubusercontent.com/peterrichards-lr/lfr-tunnel/checksums/checksums.txt`.
3. **Dynamic Verification:** The web portal dynamically parses this text file, matches the user's detected operating system to the correct binary filename, and displays the official SHA256 hash immediately below the installation terminal commands for manual or automated verification.

---

## 10. Authentication & User Lifecycle Architecture

To migrate `lfr-tunnel` from a single shared authentication token to a secure, multi-tenant system, the server gateway implements role-based access controls, dynamic OIDC logins, passwordless magic links, and per-user personal access tokens.

```mermaid
graph TD
    subgraph DevMachine ["Developer Machine"]
        CLI["lfr-tunnel CLI"]
        Browser["System Browser"]
    end

    subgraph GWServer ["Gateway Server (lfr-tunneld)"]
        API["Gateway Web Server"]
        DB["SQLite / PostgreSQL"]
        Chisel["Embedded Chisel Server"]
    end

    subgraph IdP ["Identity Provider"]
        SSO["Liferay Portal SSO / OAuth2"]
    end

    CLI -->|"1. lfr-tunnel login"| API
    API -->|"2. Redirect"| Browser
    Browser -->|"3. Authenticate"| SSO
    SSO -->|"4. Auth Code"| API
    API -->|"5. Exchange Code & Sync User"| SSO
    API -->|"6. Write User & Token"| DB
    API -->|"7. Return PAT"| CLI
    CLI -->|"8. Register Tunnel (with PAT)"| API
    API -->|"9. Validate PAT"| DB
    API -->|"10. Authorize Session"| Chisel
```

### 10.1. Self-Registration & Approval Flow
Before Single Sign-On (SSO) is configured, developers can self-register. To prevent open-relay abuse, registrations go through an email-based administrative approval flow.
Domain restrictions (e.g. `allowed_email_domains`) prevent registration from non-corporate email domains.

```mermaid
sequenceDiagram
    autonumber
    actor Dev as "Developer"
    participant GW as "Gateway (lfr-tunneld)"
    actor Admin as "Gateway Administrator"
    
    Dev->{GW}: "Visits /register (Enters Email, Name)"
    Note over GW: Creates User with status='pending'
    GW->>Admin: "Email Notification (Contains Approval Link)"
    
    Admin->>GW: "Clicks Approve Link (GET /admin/approve?user=dev&token=xyz)"
    Note over GW: Updates status to 'approved'<br/>Generates Personal Access Token (PAT)
    
    GW->>Dev: "Email Notification (Contains Claim Link)"
    Dev->>GW: "Visits /claim?token=abc to download PAT"
```

The same admin email carries a **reject** link (`/api/admin/reject`), and both links describe the
decision on `GET` and only perform it on `POST` — the mail is delivered into a chat channel where
link previews and crawlers follow URLs, so a `GET` that decided anything would decide it without a
human (#1143, #1830).

Rejecting sets the user's status to `rejected` and, by default, emails the applicant a short notice
with an optional reason the admin may type and an invitation to reply if it is a mistake. The
audit row (`user.rejected`) is written regardless of whether that email sends; an admin may also
tick **reject silently** to send nothing at all, for a bad actor who got past
`allowed_email_domains`. The domain gate itself stays silent as it always has — it is the
anti-abuse layer, and anyone reaching an explicit rejection has already passed it.

The rejected row is **kept, not deleted**, which is what blocks re-registration with the same
address and — more importantly — what stops SSO from undoing the decision: `handleSSOCallback`
auto-provisions an *unknown* address as an approved user, so a deleted row would let a rejected
person approve themselves by signing in. `approveOnSSOSignIn` refuses `rejected` outright and the
callback answers 403. An admin reverses a rejection deliberately, by changing the user's status
from the admin portal.

### 10.2. OAuth2/OIDC SSO Integration
When OpenID Connect (OIDC) is enabled, signing in to the portal goes through the identity provider (Keycloak, Google, Liferay SSO). SSO signs the user in to the **portal**; it does not mint the CLI's credential. `lfr-tunnel login` still receives a personal access token the user creates in the portal, which the portal hands to the waiting CLI, and the CLI checks it with the gateway before saving it (#2457, #2458).

```mermaid
sequenceDiagram
    autonumber
    actor Dev as "Developer"
    participant CLI as "lfr-tunnel CLI"
    participant Browser as "Default Browser"
    participant GW as "Gateway (lfr-tunneld)"
    participant SSO as "SSO Provider"

    Dev->>CLI: "lfr-tunnel login"
    Note over CLI: Listens on 127.0.0.1:4444/handoff<br/>and on stdin for a pasted token
    CLI->>Browser: "Open the portal"
    Browser->>GW: "GET /api/auth/login?provider=id"
    Note over GW: Generates state, nonce and PKCE verifier
    GW-->>Browser: "Redirect to the identity provider"
    Browser->>SSO: "User signs in"
    SSO-->>Browser: "Redirect to /api/auth/callback"
    Browser->>GW: "Callback with authorization code"
    GW->>SSO: "Exchange code (with PKCE verifier)"
    SSO-->>GW: "ID token"
    Note over GW: Verify ID token, nonce, email_verified<br/>Start portal session
    Dev->>Browser: "Create a token in the portal"
    Browser->>GW: "POST /api/tokens"
    GW-->>Browser: "raw_token (shown once)"
    Browser->>CLI: "POST /handoff (blind, no-cors)"
    Note over CLI: Refuses anything not shaped like a token
    CLI->>GW: "GET /api/client/token-check (X-Auth-Token)"
    GW-->>CLI: "204 valid / JSON 401 refused / anything else: cannot say"
    Note over CLI: Saves unless refused
    CLI-->>Dev: "Authenticated, or saved but not verified, or refused"
```

### 10.3. Passwordless Magic Link Authentication
The Cloud User Portal and Admin Dashboard support passwordless magic links, sending short-lived (e.g. 10m) secure login tokens to users' email addresses. Clicking the verification link authorizes the browser session and automatically invalidates the token in the database.

---

## 11. Database Schema (User, Roles, and Tokens)

The server gateway utilizes a persistent database (SQLite or PostgreSQL) to track user profiles, personal access tokens, subdomains, and audit metrics.

### Database Tables Schema

```sql
-- Users table storing profile data and registration states
CREATE TABLE users (
    id VARCHAR(64) PRIMARY KEY,
    email VARCHAR(255) UNIQUE NOT NULL,
    first_name VARCHAR(100),
    last_name VARCHAR(100),
    role VARCHAR(20) NOT NULL DEFAULT 'user',
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Personal Access Tokens (PATs) table for client connections
CREATE TABLE personal_access_tokens (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id VARCHAR(64) NOT NULL,
    token_hash VARCHAR(64) UNIQUE NOT NULL,
    token_prefix VARCHAR(10) NOT NULL,
    name VARCHAR(100) NOT NULL,
    expires_at TIMESTAMP NULL,
    revoked_at TIMESTAMP NULL,
    last_used_at TIMESTAMP NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);

-- Subdomain Reservations table
CREATE TABLE subdomain_reservations (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id VARCHAR(64) NOT NULL,
    subdomain VARCHAR(100) NOT NULL,
    domain VARCHAR(255) NOT NULL,
    expires_at TIMESTAMP NULL,
    extension_requested INTEGER DEFAULT 0,
    passcode TEXT,
    whitelist_ips TEXT,
    access_mode VARCHAR(10) DEFAULT 'or',
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);
```

---

## 12. Control Plane & Stateless Edge Nodes State Synchronization

This sequence diagram visualizes how administrative actions (e.g., kicking a tunnel, updating rate limits) propagate from the Control Plane database to stateless Edge Nodes in real-time over the `edge_control_ws.go` WebSocket control channel.

```mermaid
sequenceDiagram
    autonumber
    actor Admin as Gateway Admin Dashboard
    participant CP as Control Plane (lfr-tunneld DB)
    participant EConn as Edge Control Connection (edge_control_ws.go)
    participant Edge as Regional Edge Node (Stateless lfr-tunneld)
    participant Tun as Active Tunnel Connection
    
    Admin->>CP: Trigger Admin Action (e.g. Kick Session / Update Rate Limits)
    Note over CP: Commits state change to SQLite DB
    
    CP->>EConn: Publish state update message
    EConn->>Edge: Deliver message over WebSocket Control Channel
    
    Note over Edge: Matches active session in memory registry
    
    alt Kick Tunnel Action
        Edge->>Tun: Close Chisel WebSocket connection
        Note over Edge: Disconnects client CLI immediately
    else Rate Limit Update Action
        Edge->>Edge: Update dynamic traffic/DDOS bucket settings in memory
        Note over Edge: Policy applied instantly to traffic plane
    end
```

### 12.1 Bandwidth reporting: the same channel, upwards

The channel is not one-directional. An edge holds no database, so the bytes a tunnel carries
while an edge is serving it exist only in that edge's memory — and until #1958 they stayed
there. An edge-served session therefore contributed essentially nothing to `tunnel_metrics`,
which was tolerable only while almost every session ran on central; #1947 made edge-served the
common case.

Edges now report byte **deltas** for the leases they hold on the same `edge_control_ws.go`
connection, as an `edge_metrics` frame. The control plane stamps each row with the node the
connection **authenticated as**, never with anything the payload claims, and hands the rows to
`MetricsCollector` so the write lands on a goroutine `Stop` waits for.

Properties worth knowing when reading these figures:

- **Deltas, taken once.** `Registry.TakeByteDeltas` advances each lease's watermark in the same
  critical section it reads it, so a reconnecting edge cannot replay what it already sent.
- **An outage costs resolution, not totals.** Nothing is taken off the leases while the channel
  is down; the first report afterwards covers the whole gap.
- **Nightly power-offs flush first.** Every edge stops daily (00:00–08:00 local). A graceful
  stop, a drain announcement and a scheduled-shutdown warning each report before the process
  ends.
- **Worst case, stated:** an *ungraceful* stop loses at most one reporting interval of that one
  node's traffic — 30 seconds by default (`edge_metrics_interval_seconds`).

---

## 13. Transparent Multi-Region Failover & Zero-Session-Loss Resilience

`lfr-tunnel` provides enterprise-grade multi-region availability across regional edge nodes (`us`, `apac`, `sa`, `in`) and the central control plane without sacrificing local developer session state or forcing browser re-logins.

```
[ Developer Machine ]                [ Edge Node (US) ]                 [ Central Gateway ]
   (Local Tomcat / LDM)                 (Going Offline)                       (Online)
         │                                    │                                  │
         │ 1. 5m Shutdown Warning Broadcast ◄─┤                                  │
         │    (Fires LDM warning_received)    │                                  │
         │                                    │                                  │
         │ 2. Edge Offline / Tunnel Drop ────X                                   │
         │    (Purges region_cache.json)                                         │
         │                                                                       │
         │ 3. Probe & Reconnect (1-3s) ─────────────────────────────────────────►│
         │    (Claims same subdomain)                                            │
```

### Key Credibility & Reliability Guarantees
1. **Zero Domain Modification**: All public domain wildcards (`*.lfr-demo.se`, `*.lfr-demo.online`) are registered without regional distinction. The public URL (`https://my-sub.lfr-demo.se`) remains identical before and after failover.
2. **Zero Session Loss**: Because Liferay Tomcat runs locally on the developer's machine and the public domain origin does not change, browser `JSESSIONID` cookies, OAuth redirect tokens, and `localStorage` states are **100% preserved**. Developers experience zero forced re-logins or session purges.
3. **Local State Protection**: the client runs the `warning_received`, `stopping` and `started` lifecycle hooks registered in its `config.yaml`, so a wrapper can pause local syncs before transit drops and resume them once failover completes. LDM registers its hooks on the first `ldm share start` from v2.26.16 (LDM-#2507). Earlier LDM versions shipped the handler but never registered it, so they received no hooks. On Windows these hooks currently fail when LDM started the client, because `ldm tunnel-event` inherits LDM's PyInstaller environment (LDM-#2708). Hooks run without a console window from v1.52.18 (#2674).
4. **Choosing where to fail over**: the client probes every remaining gateway with a 1.5s latency probe and moves to the fastest one that can carry a session. If none answers, which is usually the client's own network struggling rather than every gateway being down, it probes once more allowing 5s. If that also hears nothing, it registers with the fastest region still offered in its last successful measurement; failing that, with the gateway that just served it the region list (it answered moments ago); and only when there is neither, with the first region by name. It logs that the choice was not measured (#2677). Before #2677 it took whichever gateway map iteration produced first and logged the region as `''`.


<!-- markdownlint-disable MD049 -->
---
*Last Updated: 2026-12-14* | *Last Reviewed: 2026-12-14*
