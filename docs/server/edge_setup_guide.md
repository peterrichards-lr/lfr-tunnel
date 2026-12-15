# Multi-Region Edge VPS Gateways Setup Guide

This guide describes how to configure and deploy the distributed multi-region edge architecture for `lfr-tunnel`. It covers single-node setups, multi-region routing, DNS mappings, wildcard SSL certificate provisioning, Nginx configurations, and client usage.

---

## 1. Architectural Overview

The multi-region setup consists of:
1. **Central Control Plane (Orchestrator)**: The primary gateway containing the master SQLite database. It manages user registrations, database records, dashboard pages, and authentication sessions.
2. **Stateless Edge Nodes (Regional Gateways)**: Distributed edge proxies deployed globally (e.g., US, APac). They terminate client tunnels and public visitor HTTP traffic regionally, reducing latency. Edge nodes maintain zero persistent state and validate registrations by proxying to the Control Plane.

```mermaid
graph TD
    subgraph Regional US Edge Node
        US_Visitor[Global US Visitor] -->|HTTP/HTTPS| US_Edge_Nginx[US Edge Nginx]
        US_Edge_Nginx -->|Proxy| US_Edge_Srv[lfr-tunneld US Edge]
        Developer[US Developer CLI] -->|Tunnel Connection| US_Edge_Srv
    end

    subgraph Central UK Control Plane
        US_Edge_Srv -->|Register Handshake Proxy| UK_Control_Srv[lfr-tunneld UK Control Plane]
        UK_Control_Srv -->|Validate & Record| UK_DB[(SQLite DB)]
    end

    style US_Visitor fill:#f9f,stroke:#333,stroke-width:2px
    style Developer fill:#bbf,stroke:#333,stroke-width:2px
    style UK_DB fill:#dfd,stroke:#333,stroke-width:2px
```

---

## 2. Zero-Configuration Standalone Mode (No Edge Nodes)

If you do not require multi-region routing, **you do not need to configure any edge settings**. By default, `lfr-tunneld` runs as a standalone gateway.

To run in standalone mode:
* Set `db_path` in `server-config.yaml` to a valid file path.
* Do **not** set `control_plane_url`, `edge_token`, or `edge_nodes` in the configuration.
* Clients connecting to the standalone server will establish standard tunnels directly to the server.

---

## 3. DNS Configuration

For a multi-region deployment, configure DNS records as follows:

| Domain | DNS Record Type | Target IP | Description |
| :--- | :--- | :--- | :--- |
| `tunnel.lfr-demo.se` | `A` / `AAAA` | `UK_CONTROL_IP` | Primary control plane endpoint. |
| `*.lfr-demo.se` | `CNAME` | `tunnel.lfr-demo.se` | Default client tunnels domain. |
| `us.lfr-demo.online` | `A` / `AAAA` | `US_EDGE_IP` | Regional US Edge node gateway. |
| `*.us.lfr-demo.online` | `CNAME` | `us.lfr-demo.online` | Regional US client tunnels domain. |

> [!NOTE]
> If provisioning an edge node (or the control plane) on AWS, see the
> [AWS EC2 Provisioning Guide](aws_setup_guide.md) first — it covers getting a stable
> `UK_CONTROL_IP`/`US_EDGE_IP` (an Elastic IP) before these DNS records are created.

---

## 4. Wildcard SSL Certificate Provisioning (ACME DNS-01)

Regional edge nodes require wildcard SSL certificates to secure dynamic visitor subdomains (e.g., `*.us.lfr-demo.online`).

Because HTTP-01 challenge validation cannot work for wildcard subdomains without complex dynamic routing, you must use the **ACME DNS-01** challenge, and that needs a credential that can write DNS records.

**Every certificate is issued on the control plane, never on an edge.** Only the control plane holds the DNS-write credential, so a certificate issued on an edge is issued once and can never renew. All four Liferay edges' own certificates expired on 2026-11-02 that way: they were left over from an edge-side Certbot setup still pointing at a DNS provider the deployment had moved away from (#2438). The control plane renews everything and pushes it to the edges (§5D), where it lands in `/etc/lfr-tunneld/certs/<domain>/`. That is where an edge's nginx reads it.

For each edge, issue its own domain on the control plane with whichever DNS-01 plugin your DNS provider needs (`dns-route53` for Liferay's):

```bash
# on the control plane; its certbot timer renews this from then on
sudo certbot certonly --dns-route53 \
  --cert-name us.lfr-demo.se -d "us.lfr-demo.se" -d "*.us.lfr-demo.se"

# push it now rather than waiting for the next renewal (it starts a powered-off edge and stops it again)
sudo /etc/letsencrypt/renewal-hooks/deploy/50-lfr-distribute-certs
```

`setup-edge-vps.sh` issues nothing. At the end it checks the edge for every certificate it needs and prints these commands for any that are missing.

---

## 5. Gateway Configuration

### A. Central Control Plane Configuration (`server-config.yaml`)

On the control plane VPS, list authorized edge nodes and their token hashes:

```yaml
domains:
  - "lfr-demo.se"
bind_addr: ":443"
db_path: "/var/lib/lfr-tunneld/lfr-tunnel.db"

# Authorized Edge Nodes list
edge_nodes:
  - id: "edge-us" # a node ID, not an AWS region name -- keep these distinct even if
                   # the node happens to live in a region with a similar-looking name
    token_hash: "4a2371ab6fbd2742e0fce40b2f3c1f94ecc8c02ad15f5455cd68bdf4e04f947a" # SHA-256 hash of plaintext token
```

#### Rotating an Edge Node's Token

An edge token is long-lived and has no expiry. Rotating one used to mean a flag day — edit
central's config, restart it, re-provision every edge — with a window in which no edge could
authenticate. Central now accepts more than one hash per node, so a rotation is a rolling change
(#1491):

```yaml
edge_nodes:
  - id: "edge-us"
    token_hash: "<current>"
    additional_token_hashes:
      - "<incoming>"        # both authenticate while the rotation is in progress
```

1. Generate the new token and its hash, exactly as when registering a node.
2. Add the hash to `additional_token_hashes` on central and `sudo systemctl reload lfr-tunneld`.
3. Re-provision the edges one at a time with the new plaintext token. Each keeps working before
   and after, because both hashes are accepted.
4. Remove the old value from `token_hash` and reload central again. **This is the step that
   actually revokes the old token** — until then it still authenticates.

Both hashes are accepted on the `/api/internal/*` endpoints *and* on the control channel, where
the hash is used as an HMAC key rather than compared. A rotation that only covered the first would
leave an edge authenticating for registration while silently failing to establish its control
channel, losing schedule pushes, shutdown warnings and lease kicks.

#### Withdrawing an Edge Token

`sudo systemctl reload lfr-tunneld` re-reads `edge_nodes` and applies it immediately. If it answers
"Job type reload is not applicable", the unit predates `ExecReload` and nothing was reloaded: use
`sudo kill -HUP "$(systemctl show -p MainPID --value lfr-tunneld)"` (setup guide §8.11.7, #2681).
Units installed by provisioning since #2683 have it, on central and on edges (an edge's comes
from `resources/server/lfr-tunneld-edge.service`). Removing a
node, or removing a hash from one, takes effect on the next request — no restart, and no
interruption to any tunnel on any edge (#1309).

This used to require a restart, which meant an operator responding to a suspected leak had to
choose between revoking the credential and keeping the fleet up. Reload removes the choice, so
withdraw first and investigate afterwards.

Check it landed. The reload names what changed, by node id and never by value:

```bash
sudo systemctl reload lfr-tunneld
sudo journalctl -u lfr-tunneld -n 20 --no-pager | grep 'Edge node'
```

Three things to know before relying on it:

- **`edge_nodes` and the country-database keys are re-read, and nothing else.** `country_db_path`,
  its `geolite2_db_path` alias and `country_db_provider` reload too (#1998) — §8.11.7 of the
  [server setup guide](setup_guide.md) covers that half. Every other field still needs a restart
  (#1454). The reload says so in its own log line, so a field that looks reloaded but is not
  cannot mislead you.
- **A config that does not parse changes nothing.** The running list is kept and the failure is
  logged, so a SIGHUP against a half-saved file cannot de-authenticate the fleet. Verify with
  `lfr-tunneld -check-config` first if you want to know before signalling (#1455).
- **The two halves fail independently.** A mistyped `country_db_path` does not stop a token
  withdrawal from landing, and a rejected `edge_nodes` list does not stop a vendor swap. Each
  keeps its own previous value, so neither can half-apply the other's.

#### Registering a New Edge Node with the Control Plane

Track your nodes' plaintext tokens locally in a gitignored `edge_nodes.txt` (format in
[edge_nodes.txt.example](https://github.com/peterrichards-lr/lfr-tunnel/blob/master/edge_nodes.txt.example)), then render the registry:

```bash
./bin/lfr-tunnel-ops render-edge-nodes
```

This hashes each token with SHA-256 locally — the plaintext is never printed, logged or
uploaded — and **derives** each `url` from `scripts/liferay/dns/lfr-demo-production.yaml`
rather than letting you type it. That matters: the url used to be hand-written, and three
of four came to name retired `aws-edge-*` hosts which resolve, through the zone wildcard,
to the control plane itself, so central advertised its own address as three separate
regions for weeks (#1449). A url written in the file is now checked against the spec and a
mismatch is an error.

The output contains token hashes and is for placing on the control plane — do not commit
it. Verify the result afterwards with `lfr-tunnel-ops check-config`, which re-checks the
live file against the same spec.

If you would rather do it by hand, the steps are: 

1. Generate a random plaintext token and its SHA-256 hash (never uploaded in plaintext):
   ```bash
   TOKEN="edge-<name>-$(openssl rand -hex 32)"
   echo -n "$TOKEN" | shasum -a 256 | awk '{print $1}'
   ```
2. SSH to the control plane and add an entry to its `server-config.yaml`'s `edge_nodes`
   list (`id`, `token_hash`, `url`) using the hash from step 1 — keep the plaintext
   `$TOKEN` for the edge node's own config in §B below, and record it in your local
   `edge_nodes.txt`.
3. Restore the file's ownership/permissions after editing —
   `chown lfr-tunnel:lfr-tunnel /etc/lfr-tunneld/server-config.yaml && chmod 600 ...`
   (substitute whatever user `lfr-tunneld` actually runs as on your system). **This step
   is easy to get wrong and will silently break the service**: setting it to
   `root:root` instead locks out the service user entirely, causing an immediate
   `permission denied` crash loop on the *next* restart — verify with
   `systemctl status lfr-tunneld` before moving on.
4. `sudo systemctl restart lfr-tunneld`. This briefly interrupts **every** currently
   active tunnel across **every** edge node, not just the new one — plan this for a
   quiet moment, or batch it with other pending edge-node registrations to only
   restart once.

Consider this section a candidate for automation (a script wrapping steps 1-4) if
you're registering nodes often enough for the manual process to become tedious.


### Control Plane Shutdown Warning Setting (`server-config.yaml`)

To configure advance WebSocket shutdown warning notifications sent to connected clients before a regional node enters scheduled downtime or soft maintenance:

```yaml
# Advance warning window (in minutes) sent to connected clients prior to node stop
edge_shutdown_warning_minutes: 5
```


### Reserved Subdomains Come From Central

Configure `reserved_subdomains` on central only. Central sends its list to each edge on the
edge's control-channel handshake, and the edge enforces it from then on. An edge's own list, or
the built-in one, applies only until that handshake. See
[Reserved Subdomains](setup_guide.md#89-reserved-subdomains).


### B. Regional Edge Gateway Configuration (`server-config.yaml`)

On the stateless edge node VPS, configure connection settings pointing to the Control Plane:

```yaml
domains:
  - "us.lfr-demo.online"   # regional name, for direct and internal addressing
  - "lfr-demo.online"      # the shared name visitors actually use
tunnel_domains:
  - "lfr-demo.online"      # tunnels are only ever issued here
bind_addr: ":8090" # Port for local proxy / direct tunnels
db_path: "" # Explicitly empty db_path triggers stateless Edge Mode

control_plane_url: "https://tunnel.lfr-demo.se"
edge_token: "edge-us-pre-shared-key-plaintext" # matches the "edge-us" id registered above
```

#### Why `tunnel_domains`

`domains` is what this gateway *answers* on; `tunnel_domains` is what it may *issue tunnels
on*. Without the second list, a tunnel registered through this edge could only ever be
`peters.us.lfr-demo.online` — the serving node baked into the visitor's URL. Move the client
to another gateway, which it now does deliberately ahead of a scheduled stop, and the URL
becomes something else entirely, breaking every link anyone was holding (#1285).

Set `tunnel_domains` to the shared domain on every edge, and the same tunnel is
`peters.lfr-demo.online` wherever it is served from. The region belongs in DNS resolution,
not in the name a visitor types. `scripts/common/setup-edge-vps.sh -a lfr-demo.online` writes
this for you. Entries that aren't also in `domains` are ignored at startup, with a log line
saying so — a gateway cannot issue a host it doesn't serve.

Two things must follow for an apex-issued host on an edge to be reachable by visitors: DNS
has to point that host at the node currently holding it (see `dns_hook` below), and that
node's certificate has to cover `*.lfr-demo.online` rather than only `*.us.lfr-demo.online`
(#1248).

### B2. Dynamic DNS — Only If The Address Can Change

`setup-edge-vps.sh -D <none|cloudflare|route53>`, defaulting to **none**.

A node with a static or elastic address does not need a DDNS updater, and installing one anyway
is actively harmful: it runs every five minutes, and if it cannot reach its provider it fails
and exits 0 — so `systemd` records success while the records go stale.

That is not hypothetical. Provisioning used to install a Cloudflare updater unconditionally and
enable it with the comment *"it will trigger but log a credential error until API token is
updated"* — an updater expected to fail from the moment it was provisioned. When the zones later
moved to Route53 it started failing for a completely different reason, and that failure looked
identical to the one everyone had learned to ignore. It ran broken for two weeks (#1300).

If the address genuinely can change, pick the provider serving your zone. Both reference
implementations live in `scripts/common/`:

| provider | script |
|---|---|
| `cloudflare` | `cloudflare-ddns-edge.sh` |
| `route53` | `route53-ddns-edge.sh` |

The Route53 one validates what it detects before publishing it, prefers instance metadata over a
third-party echo service, and **exits non-zero on failure** so a broken updater shows up as a
failed unit rather than a successful one.

Re-running provisioning with `-D none` removes any updater a previous run installed, so retiring
one is a re-provision rather than manual cleanup on every node.

---

### C. DNS That Follows The Tunnel (`dns_hook`)

Configured on the **control plane**, not on the edges — it is the only gateway that knows
which node holds which lease.

```yaml
# On the control plane's server-config.yaml
dns_hook: "/usr/local/bin/lfr-dns-hook-route53.sh"
dns_withdraw_grace: 90s   # optional; this is the default
```

Once `tunnel_domains` is set, a tunnel's name no longer says where it lives —
`peters.lfr-demo.online` is the same name on every gateway. The `*.lfr-demo.online` wildcard
sends it to the control plane, which is right only while the control plane is the one serving
it. For a tunnel held by an edge, a visitor has to reach that edge, so the control plane
publishes a specific record when the tunnel starts and withdraws it when it stops (#1247). A
specific record beats the wildcard, so the two coexist, and when the record is withdrawn the
name falls back to the wildcard — and therefore to the control plane's offline page rather
than to NXDOMAIN.

**The hook, not a DNS SDK.** `lfr-tunneld` has no cloud credentials and no provider code, for
the same reasons as the power hook in `pkg/ops`: the most exposed host in the deployment
should not carry a DNS-write credential, and one deployment's provider does not belong in
provider-neutral code. The contract is two commands:

```
<hook> upsert <fqdn> <target>   publish or replace the record, exit 0 on success
<hook> delete <fqdn>            withdraw it, exit 0 on success
```

`<target>` is a hostname that already resolves to the serving gateway (an edge's configured
`url`, or the control plane's), so a hook may write a CNAME, an ALIAS, or resolve it and write
an A record. `scripts/common/lfr-dns-hook-route53.sh` is the reference implementation — it
writes a short-TTL CNAME, with AWS credentials scoped to `route53:ChangeResourceRecordSets`
and `route53:ListResourceRecordSets` on the zones in play and nothing else. Supporting a
different provider means writing a sibling of that script, not patching `lfr-tunnel`.

**More than one tunnel domain.** A gateway can issue tunnels on several domains — here both
`lfr-demo.se` and `lfr-demo.online`, with users choosing per reservation — and each lives in
its own hosted zone. A single pinned zone id would send half the records to the wrong zone,
where Route53 rejects them, so the hook resolves the zone from the name it is writing:

```bash
# Explicit, and avoids an API call:
LFT_DNS_ZONES="lfr-demo.se=Z123456,lfr-demo.online=Z789012"

# Or set nothing and let it look the zone up, which needs route53:ListHostedZonesByName:
#   (no configuration at all -- the zone is found from the name)

# Or pin one zone, correct only for a single-domain deployment:
LFT_DNS_ZONE_ID="Z123456"
```

The longest matching domain wins, so a more specific entry overrides a broader one regardless
of the order they are written in.

**Why withdrawal waits.** A lease is cleaned up on *any* disconnect, including a laptop
sleeping. Deleting immediately would hammer the provider on ordinary reconnect churn and blank
the record on every blip, so a withdrawal waits out `dns_withdraw_grace` and abandons itself
if anything claims the name in the meantime. That is also what makes a planned move safe: the
new gateway publishes as it registers, and the old gateway's pending withdrawal then knows it
is stale rather than deleting the record that just replaced it.

### D. Distributing Renewed Certificates To The Edges (`#1302`)

The control plane renews the wildcards; an edge renews nothing. Something has to carry a
renewal outward, or an edge keeps serving the previous certificate until it expires -- a cliff
rather than a degradation.

Three scripts, on the principle that the receiving account never writes to the final location:

| script | runs as | does |
|---|---|---|
| `lfr-distribute-certs.sh` | root on the control plane | Certbot **deploy hook**; bundles and sends |
| `lfr-receive-certs.sh` | `certsync` on each edge | reads stdin into a staging directory |
| `lfr-install-certs.sh` | root on each edge, via one sudoers entry | validates, installs, reloads nginx |

On each edge:

```
# ~certsync/.ssh/authorized_keys
restrict,command="/usr/local/bin/lfr-receive-certs" ssh-ed25519 AAAA...control-plane

# /etc/sudoers.d/lfr-certsync
certsync ALL=(root) NOPASSWD: /usr/local/bin/lfr-install-certs
```

`restrict` disables pty, port, agent and X11 forwarding; the forced command means whatever the
caller asks for is ignored. A key that leaks from the control plane buys exactly one thing:
the ability to *offer* this node a bundle.

**What the installer refuses,** because offering is not the same as being trusted:

- a private key that does not match its certificate
- a certificate covering any name this node does not serve, read from the node's **own**
  `domains`/`tunnel_domains` rather than passed in
- a certificate no newer than the one installed -- a distribution mechanism that can roll back
  is one that can be used to
- anything with no `subjectAltName` at all

It then runs `nginx -t` before reloading, because this fires unattended from a renewal hook
where nobody is watching.

On the control plane:

```
# /etc/letsencrypt/renewal-hooks/deploy/50-lfr-distribute-certs
LFT_EDGE_TARGETS="certsync@in.lfr-demo.se,certsync@us.lfr-demo.se,..."
LFT_CERT_KEY=/etc/lfr-certsync/certsync.key     # root:root 0600
LFT_POWER_HOOK=/usr/local/bin/lfr-power-hook-aws.sh
LFT_POWER_HOOK_ENV="AWS_REGION=us-east-2,ap-northeast-1,sa-east-1,ap-south-1"
```

The key lives in its own root-owned directory rather than beside the server's configuration:
that directory belongs to the service account, which could otherwise replace the key that
reaches every edge.

`AWS_REGION` names the regions the **edges** are in, not the one the control plane runs in --
they are rarely the same, and a hook pointed at the control plane's own region finds no
instances and quietly wakes nothing. It takes a comma-separated list because the nodes one
control plane serves are routinely spread across regions; commas rather than spaces because
the value is passed through as a single word of environment.

#### Provisioning it

Two scripts install the whole chain, and they are safe to re-run:

```bash
# 1. The sending half. Prints the public key the edges need.
./scripts/common/setup-certsync-central.sh \
    -s tunnel.example.com -i ~/.ssh/central.pem -u ubuntu \
    -t "certsync@in.example.com,certsync@us.example.com" \
    -R "ap-south-1,us-east-2"

# 2. The receiving half, once per edge. -H collects that node's host key.
./scripts/common/setup-certsync-edge.sh \
    -s in.example.com -i ~/.ssh/in.pem -u ubuntu \
    -k "ssh-ed25519 AAAA...  # printed by step 1" \
    -H /tmp/edge-known-hosts

# 3. Re-run step 1 with -H so the control plane knows every node's host key.
./scripts/common/setup-certsync-central.sh ... -H /tmp/edge-known-hosts

# 4. Prove it, rather than assume it.
ssh ubuntu@tunnel.example.com 'sudo /etc/letsencrypt/renewal-hooks/deploy/50-lfr-distribute-certs'
```

**Host keys are collected, not scanned.** `-H` reads each node's host key over the session
already used to administer it, and installs it in the control plane's `known_hosts` before
anything is ever sent. The alternative -- letting the first delivery trust whoever answers on
port 22 -- puts a private key on the wire during exactly the one connection an impostor would
want to intercept. A node whose key could not be obtained is reported, and delivery to it
fails loudly rather than falling back to trust.

**The edge provisioner self-tests.** It finishes by running the privileged installer through
the sudoers grant, as `certsync`, against an empty staging directory. That exercises the
grant, the script and the parsing of the node's own domains, and installs nothing. A node that
cannot do this would otherwise have failed months later, at renewal, with an expired
certificate.

**The control plane needs to reach each edge on port 22.** This is the step most likely to be
missed, because nothing else in the deployment needs it: the edges' firewall rules are usually
written for operator access, and a control plane added later is silently dropped. It presents
as a delivery timeout, not as a permission error.

**Sleeping nodes are woken, not skipped.** `us` and `apac` power down for eight hours a day and
will sometimes be asleep when a renewal lands. With a power hook configured, such a node is
started, delivered to, and returned to the state it was found in -- the same contract deploys
use. Without one it is skipped *loudly*, and the hook exits non-zero: a renewal that reports
success while a node missed the new certificate is the same failure as a DDNS updater exiting
0 while doing nothing (#1300).

**Keep the TTL short.** This record follows a client between gateways; a long TTL pins
visitors to a node that no longer holds the tunnel for as long as it lasts. The reference hook
defaults to 60 seconds.

Unset `dns_hook` and none of this happens — DNS is left entirely alone, which is correct for a
single-gateway deployment where the wildcard already points at the only gateway there is.

---

## 6. Nginx Reverse Proxy Configuration

### Central Control Plane Nginx Configuration
No special Nginx changes are needed on the Control Plane. Standard proxying to port `8080` (or whichever port `lfr-tunneld` binds) handles `/api/internal/` edge register calls automatically.

### Regional Edge Node Nginx Configuration

On the Edge node, configure Nginx to proxy client WebSocket handshakes and terminate SSL for regional visitor subdomains:

Do not hand-write this. It is generated from the same template central uses, so the two cannot
drift apart (#1442):

```bash
make ops-bin
./bin/lfr-tunnel-ops render-nginx-config -role edge \
  -domains us.lfr-demo.online \
  -apex-domains lfr-demo.online \
  -redirect-domain lfr-demo.online -port 8090 \
  -trusted-proxy <the control plane's address>
```

`-trusted-proxy` is not optional in practice. Without it the edge emits no `real_ip` block at
all, and every request another gateway forwards here is attributed to that gateway rather than
to the visitor: the per-tunnel IP whitelist, the rate limiter's auto-ban and every audit entry
then name it (#1450). Pass the control plane's **exact** address.

That is now enforced, not just advised (#1792). `render-nginx-config` refuses a `-trusted-proxy`
that names more than one host in globally routable space -- `0.0.0.0/0`, `::/0`, a public `/24` --
because `set_real_ip_from` lets **anything** inside the range assert an arbitrary visitor address
in `X-Forwarded-For`, which is the forgeable path #1325 closed. A bare address, a `/32` or a `/128`
are the same one host and are all accepted. A wider prefix is accepted only when it lies entirely
inside space no internet host can occupy (RFC1918, CGNAT `100.64.0.0/10`, link-local, loopback,
IPv6 ULA `fc00::/7`) -- the load-balancer-subnet case. `check-config` reports an **error** for an
over-wide entry in a live config, so a box provisioned before this guard is covered too.

Given it, the rendered block trusts three things: the control plane, loopback (the hop central's
own gateway appends, #1750), and **every other edge in the fleet** (#1757). That last set is
derived from the committed DNS spec via `-dns-spec`, never typed -- see below.

`setup-edge-vps.sh` calls exactly this during provisioning, and
`lfr-tunnel-ops reconcile-nginx -role edge` pushes it to a box that is already running -- which
is what did not exist before #1442, and why the edges ended up running a hand-written config
with no source in this repo (#1443).

The provisioning script takes the control plane's address as **`-C`**, and **refuses to provision
without it** (#1781). Until then it omitted `-trusted-proxy` entirely, so a freshly provisioned
edge started life with no `real_ip` block at all -- the defect #1450, #1750 and #1757 had just
finished fixing everywhere else. It is refused rather than defaulted because the omission is
invisible from the outside: the rendered config is well-formed, passes `nginx -t`, starts, and
serves traffic, and only the attribution is wrong.

Note `-C` is an **address**, distinct from `-c`, which is the control plane's **URL**. The
address is not derived from the URL: resolving a hostname inside a provisioning script picks
whichever address family or cached answer the resolver happens to return, and the value lands in
a security boundary where a wrong entry is either broken attribution or a trusted stranger. Nor
is it derived from the DNS spec the way the peer edges are -- the spec carries central as the
`${IPV4}`/`${IPV6}` placeholders that `-ipv4`/`-ipv6` substitute at `dns apply` time, and
`edgeAddresses()` deliberately excludes them, so central's address is not in the file to derive.

What the rendered config contains, and why:

| block | purpose |
| --- | --- |
| `map $http_upgrade $connection_upgrade` | once per file; nginx errors on a duplicate `map` |
| `:80` for `<edge>` and `*.<edge>` | redirect to HTTPS. No ACME fallback: an edge issues no vanity certificates, so it has no fall-through window to protect (unlike central, #979) |
| `:443` for `<edge>` | the edge's own hostname. Browser traffic is redirected to the control plane -- there is no portal here -- while `/api/` and `/tunnel` are served locally |
| `:443` for `*.<edge>` | the regional data plane, certificate from `/etc/lfr-tunneld/certs/<edge>/`, issued on and pushed from central like the apex bundle (#2438) |
| `:443` for `*.<apex>` | apex wildcards served edge-direct, certificate from `/etc/lfr-tunneld/certs/<apex>/` where certsync installs the bundle pushed from central |

Three things that are easy to get wrong:

- The shared apex goes in **`-apex-domains`**, never `-domains`. `-domains` renders the apex
  server block too, so every edge would claim the control plane's own hostname -- and nginx
  reports a duplicate `server_name` as a warning, not an error, so it passes `nginx -t` and
  silently steals traffic.
- Forwarded headers are **overwritten**, not appended (`$remote_addr`, never
  `$proxy_add_x_forwarded_for`), because an appended value's leftmost entry is caller-supplied
  and forgeable (#1325). The `real_ip` block above restores the visitor's address *before* those
  lines run, which is what closes the forwarded-hop gap (#1450, #1750, #1757).
- **The peer-edge trusted set is derived, and it is only correct after a reconcile.** Adding an
  edge, or moving one to a new address, means editing
  `scripts/liferay/dns/lfr-demo-production.yaml` (registering a node already requires that
  record) and then re-running `reconcile-nginx -role edge` against **every other** edge. Until
  that happens the fleet's trusted sets are stale, and
  `lfr-tunnel-ops check-config -target <edge>` reports exactly which addresses are missing --
  nothing else surfaces it, because nginx config is not re-rendered by a restart.

  Outside Liferay's own deployment that spec does not exist. `render-nginx-config` then warns
  and trusts no peers, which is correct for a single-edge install that never cross-proxies;
  pass `-dns-spec ""` to say so deliberately, or `-dns-spec <path>` to point at your own.

---

## 7. Client CLI Usage & Latency Probing

### Configuring Regions
Define the available regional endpoints in the client configuration file `~/.lfr-tunnel/config.yaml`:

```yaml
server_url: "https://tunnel.lfr-demo.se"
regions:
  eu: "https://tunnel.lfr-demo.se"
  us: "https://us.lfr-demo.online"
  jp: "https://jp.lfr-demo.se"
```

### Option A: Explicit Region Target
Target a specific region using the `--region` flag:
```bash
lfr-tunnel --region us --subdomain my-tunnel --ports 8080
```

### Option B: Automatic Latency Probing (Default)
If the `--region` flag is omitted, the CLI concurrently probes `/api/healthz` on all configured regions and automatically establishes the tunnel on the lowest-latency regional gateway:
```bash
lfr-tunnel --subdomain my-tunnel --ports 8080
```
*Output:*
```text
[Client] No region specified. Performing latency auto-probing across 2 regions...
[Client] Auto-detected best region: 'us' -> https://us.lfr-demo.online
[Client] Connecting to gateway...
```

---

## 8. Asymmetric Outbound Routing Note

If your Edge VPS or Control Plane gateway has multiple public IP addresses configured, ensure you pin default outbound traffic source to the primary IP as described in the [asymmetric routing guide](setup_guide.md#9-asymmetric-outbound-routing-workaround-dual-ip-vps). This ensures that edge-health heartbeat requests, SMTP connections, and Let's Encrypt validation checks are not dropped by the provider's firewall.


<!-- markdownlint-disable MD049 -->
---
*Last Updated: 2026-12-15* | *Last Reviewed: 2026-12-15*
