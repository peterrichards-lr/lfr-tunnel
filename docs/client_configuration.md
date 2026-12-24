# Client Configuration File

The `lfr-tunnel` client reads an optional YAML file — `~/.lfr-tunnel/config.yaml` — for anything
you would otherwise retype on every run: your subdomain, your ports, your gateway, your access
controls.

Nothing forces you to have one. But one of its settings has no equivalent anywhere else:
**`server_url:` names a gateway without pinning the client to it**, while `-pin` and the
`LFT_*` server variables pin, silently disabling region election and failover (#1691). If you
read one section of this page, read [Gateways, regions and
failover](#gateways-regions-and-failover).

A complete, copy-pasteable file lives at
[`resources/client/client-config.example.yaml`](https://github.com/peterrichards-lr/lfr-tunnel/blob/master/resources/client/client-config.example.yaml).
A test asserts it covers every setting the client accepts, so it cannot quietly fall behind this
page or the code.

---

## Where the file lives

| Platform | Path |
| --- | --- |
| macOS / Linux | `~/.lfr-tunnel/config.yaml` |
| Windows | `%USERPROFILE%\.lfr-tunnel\config.yaml` |

That is the whole of the location logic. There is **no environment variable for the config
path** — `LFT_TOKEN_FILE` moves the token file (the one `token_file:` names), not this one — and
if your home directory cannot be resolved at all, the client falls back to `client-config.yaml`
in the current working directory.

`-config <path>` reads a different file instead:

```bash
lfr-tunnel -config ./demo-tunnel.yaml -subdomain your-name-se
```

The two paths fail differently, deliberately:

* **The default path is optional.** If `~/.lfr-tunnel/config.yaml` does not exist, the client
  starts anyway on defaults, environment variables and flags.
* **An explicit `-config` path is not.** If the file you named cannot be opened, or does not
  parse as YAML, the client exits — naming a file and being given the defaults instead is worse
  than being told.

Unknown keys are ignored in silence, so a typo (`sub_domain:`) is not an error and takes no
effect. Check a key against the [reference](#key-reference) rather than against the absence of a
complaint.

### The client writes this file too

The Inspector's **Settings** tab (`http://localhost:4040`) and the system-tray GUI both save
back to `~/.lfr-tunnel/config.yaml`. A save rewrites the whole file from the client's in-memory
config, which means **your comments and any formatting are lost**. Keep a copy of a
hand-maintained file somewhere else if you care about the comments in it.

The file is written `0600` inside a `0700` directory. If you create it yourself, match that:
`auth_token`, `passcode` and `basic_auth` are all credentials.

---

## Precedence

Resolved in this order, each step overriding the one before it:

1. **Built-in defaults** — including the gateway URL compiled into your binary, if the build had
   one.
2. **The config file** — the default path, or `-config <path>`.
3. **`token_file:`**, if the config file sets it — the token is read from the file it names,
   **overriding an inline `auth_token:`**. `$LFT_TOKEN_FILE` moves that path, as it does for the
   fallback below, so the environment still beats the file. A path that cannot be read is a
   fatal error, not a fall-through. See [Keeping the token out of this
   file](#keeping-the-token-out-of-this-file).
4. **Token file fallbacks** — only when `auth_token` is still empty. `$LFT_TOKEN_FILE`, else
   `~/.lfr-tunnel/token` (what `lfr-tunnel login` writes), else `~/.config/lfr/secrets` and
   `~/.config/lfr/secrets.ps1`.
5. **Environment variables** — `LFT_CLIENT_*` is checked first, then the shorter `LFT_*` alias.
6. **Command-line flags.**
7. **`-bootstrap <url>`** or **`LFT_CLIENT_BOOTSTRAP`**, which replaces the gateway after everything
   above — see below.
8. **Region election**, which replaces the gateway again with the closest region's, unless the
   client is pinned or `region:` is set.

**Auto-discovery sits underneath all of that, and only for `ports` and `target_host`.** It runs
*after* the eight steps above — it is the last thing to touch the configuration — but it only
fills a value in where every step above left one empty. It never overrides one, so in priority
terms it is the bottom of the chain rather than the top: for the host, `-target-host` beats
`LFT_TARGET_HOST` beats `target_host:` beats discovery. See
[Leaving `ports` unset](#leaving-ports-unset) and
[Leaving `target_host` unset](#leaving-target_host-unset).

Four consequences worth knowing:

* **`token_file:` is the one key that outranks another key in the same file.** Everywhere else
  the config file is a single layer and later steps beat it wholesale. Writing `token_file:` says
  the token is not in this file, so an `auth_token:` left beside it is stale by construction —
  and quietly preferring the stale one is the "it looked like a setting and did nothing" failure
  this key was filed under (#1709). Steps above it still win: `LFT_CLIENT_TOKEN` and `-token`
  both beat it.
* **A built-in default is not always step 1.** `target_host` has no default in the config at
  all; the `127.0.0.1` you get is applied at the moment the client dials, after discovery has
  had its turn. That is what puts it *below* discovery in the chain, where reading step 1 would
  put it above.
* **An empty value never overrides.** Every override is guarded on "not empty", so
  `LFT_SUBDOMAIN=""` does not clear a `subdomain:` from the file, and `-rate-limit 0` cannot put
  `0` back over a `rate_limit: 100` in the file. Edit the file, or point `-config` at a
  different one.
* **A boolean flag can only turn a setting on -- except `-preserve-host`.** `-insecure-skip-verify`
  sets `true`, and there is no flag spelling that forces `false` back over a `true` in the file.
  `-preserve-host=false` is the exception: for that run it beats `preserve_host: true` in the
  file and also switches off the automatic setting for a detected Liferay port, as
  `preserve_host_auto: false` would. See [`preserve_host` and Liferay](#preserve_host-and-liferay).

### Flag and environment equivalents

Settings not listed here can only be set in the config file.

| Key | Flag | Environment |
| --- | --- | --- |
| `server_url` | `-bootstrap <url>` (no pinning), `-pin <url>` (**pins**) | `LFT_CLIENT_BOOTSTRAP`, `LFT_BOOTSTRAP` (no pinning); `LFT_CLIENT_SERVER`, `LFT_SERVER_URL`, `LFT_SERVER` (all **pin**) |
| `auth_token` | `-token` | `LFT_CLIENT_TOKEN`, `LFT_TOKEN` |
| `token_file` | — | `LFT_TOKEN_FILE` (**moves** the path this key names) |
| `subdomain` | `-subdomain` | `LFT_CLIENT_SUBDOMAIN`, `LFT_SUBDOMAIN` |
| `custom_domain` | `-domain` | `LFT_CLIENT_CUSTOM_DOMAIN`, `LFT_CUSTOM_DOMAIN` |
| `ports` | `-ports 8080,3000` | `LFT_CLIENT_PORTS` |
| `target_host` | `-target-host` | `LFT_TARGET_HOST` |
| `region` | `-prefer-region` | `LFT_CLIENT_REGION`, `LFT_REGION` |
| `passcode` | `-passcode` | `LFT_CLIENT_PASSCODE`, `LFT_PASSCODE` |
| `whitelist_ips` | `-whitelist-ip` | `LFT_CLIENT_WHITELIST_IPS`, `LFT_WHITELIST_IPS` |
| `latency` | `-latency` | `LFT_CLIENT_LATENCY`, `LFT_LATENCY` |
| `bandwidth` | `-bandwidth` | `LFT_CLIENT_BANDWIDTH`, `LFT_BANDWIDTH` |
| `rate_limit` | `-rate-limit` | — |
| `basic_auth` | `-basic-auth` | — |
| `preserve_host` | `-preserve-host`, `-preserve-host=false` | — |
| `preserve_host_auto` | `-preserve-host=false` (turns it off for the run) | — |
| `insecure_skip_verify` | `-insecure-skip-verify` | — |
| `theme` | `-theme` | — |
| `log_dir` | `-log-dir` | `LFT_LOG_DIR` |
| `disable_latency_report` | — | `LFT_DISABLE_LATENCY_REPORT` (`1`, `true`, `yes`) |

---

## Gateways, regions and failover

Three things can name a gateway, and **they do not mean the same thing**. This is the part users
get wrong, and it is invisible when it goes wrong: a pinned client works, it just works from the
wrong continent and stops when that one gateway stops.

| How you supply it | Elects the closest region | Fails over |
| --- | --- | --- |
| `server_url:` in this file | ✅ | ✅ |
| `-bootstrap <url>` | ✅ | ✅ |
| `LFT_CLIENT_BOOTSTRAP` / `LFT_BOOTSTRAP` | ✅ | ✅ |
| `-pin <url>` | ❌ pinned | ❌ |
| `LFT_SERVER_URL` / `LFT_CLIENT_SERVER` / `LFT_SERVER` | ❌ pinned | ❌ |

`server_url:` is a **starting point**: the client asks that gateway for the region list, probes
each region, moves to whichever answers fastest, and re-registers elsewhere if its gateway goes
away. Pinning is intended behaviour for `-pin` — sometimes one specific gateway is exactly
what you want — but it is a different intent, so a bootstrap and a pin together (`-bootstrap`
or `LFT_CLIENT_BOOTSTRAP` with `-pin` or any pinning variable) are refused rather than resolved
by a precedence rule.

**In a container, use `LFT_CLIENT_BOOTSTRAP`** (#2586). The Docker image has no built-in gateway,
so a container always has to name one. Before this variable existed, the only environment
variables for that pinned it, so every Docker client stayed on one gateway and dropped when that
gateway restarted.

The client prints a notice when it is pinned and more than one region exists. If you see it, and
you meant "start here", move the URL into this file.

### `region:` skips the election

```yaml
region: "eu"
```

A `region:` value means **the latency probe never runs**. The client resolves the name against
the region list and connects there, however far away it is. This surprises people who set it
once for a demo, forget it, and later wonder why a machine that moved continents is still on the
old gateway. Failover still works — a `region:` client is not pinned — but the initial choice is
yours, not the network's.

Leave `region:` empty to get the election. Its result is cached in
`~/.lfr-tunnel/region_cache.json` -- for an hour normally, and for 30 minutes when some region
was unavailable when the choice was made; `-refresh-region` re-probes immediately. If the region
you name is offline, the client says so and probes for the next best one instead.

### A running client is told when the gateways change

Edge nodes run to a schedule, so the set of gateways you can elect from changes during the day.
A client that started before its nearest edge woke up used to stay on whatever it elected until
it was restarted.

It no longer does. The gateway reports a short fingerprint of its current gateway list on the
status heartbeat the client already sends every few seconds. When that fingerprint moves, the
client re-probes and moves **only if another gateway is materially closer** -- at least 40ms and
at least 30% faster than the one in use. A move costs a reconnect, so a marginal improvement is
not worth taking, and at most one such move happens every ten minutes however often the gateway
list changes.

Two exceptions, both deliberate:

- A **pinned** client (`-pin`, or the `LFT_SERVER*` variables) never moves. You named a
  gateway; that is the whole point of naming one.
- A client with `region:` set moves only to **the region it named**, and only once that region is
  available again. It is never sent somewhere it did not ask for.

Only the gateway actually serving your tunnel can tell your client this, and today only the
control plane knows the full list -- a session served by a regional edge is covered by
[#1960](https://github.com/peterrichards-lr/lfr-tunnel/issues/1960).

`regions:` is a fallback map of `name: url` for a client that cannot reach any gateway to ask.
The live list is fetched from `<server_url>/api/version` at startup and **replaces** whatever is
in the file, so on a normal deployment there is no reason to set it.

---

## Key reference

Every key below is optional. Types are YAML types; a duration is a Go duration string such as
`200ms`, `1.5s` or `2m`, quoted.

### Gateway and region

| Key | Type | Default | What it does |
| --- | --- | --- | --- |
| `server_url` | string | the gateway compiled into your build, if any | Gateway to start from, **without pinning**. Example: `"https://tunnel.example.com"`. With no compiled-in default and nothing set here, the client exits with instructions rather than guessing. |
| `region` | string | *empty* — elect by latency | Connect to this region and skip the election. Example: `"eu"`. Falls back to probing if the name is not currently online. |
| `regions` | map of string → string | *empty* — fetched from the gateway | Fallback region-name → gateway-URL map. Replaced by the live list whenever the gateway answers. |
| `disable_latency_report` | bool | `false` | Stops the client reporting its region probe round-trips. What is otherwise sent is a region name and a round trip in milliseconds — no IP, and nothing derived from one. |

### Identity

| Key | Type | Default | What it does |
| --- | --- | --- | --- |
| `auth_token` | string | *empty* — read from the token file | Your Personal Access Token. Prefer `~/.lfr-tunnel/token` or `token_file`; see [Secrets](#secrets). |
| `token_file` | string | *empty* | A file to read the Personal Access Token from, so it need not be in this file at all. A leading `~` expands. **Overrides `auth_token`**, and is overridden by `LFT_CLIENT_TOKEN` and `-token`. Unlike the fallbacks, a path that cannot be read **stops the client** rather than leaving it with no token. Example: `"~/.lfr-tunnel/token"`. |
| `subdomain` | string | this machine's hostname | Requested subdomain prefix. Example: `"your-name-se"`. The hostname fallback takes the first label, lowercases it and turns spaces and underscores into dashes; if even that is unavailable it uses `se-dev`. When no subdomain is given, the client first reads your reservations: the machine name is used if it is one of them, otherwise your reservation if you hold exactly one (#2619). With none, or several, it asks for the machine name, and if that is refused as unreserved it says to pass `-subdomain` or reserve one in the portal (#2616). A subdomain you give or configure is never replaced. |
| `custom_domain` | string | *empty* | Your own domain, used instead of a subdomain. Point it at the gateway with a `CNAME` and register it under **Custom Domains** in the portal first — see [Using Your Own Domain](custom_domains.md). The gateway obtains the TLS certificate itself. Example: `"demo.example.com"`. |

### What is exposed

| Key | Type | Default | What it does |
| --- | --- | --- | --- |
| `ports` | list of int | *unset* — discovered, see below | Local ports to publish. The first is the primary; each subsequent port gets its own subdomain, suffixed with the port number. Example: `[8080, 3000]`. |
| `target_host` | string | *unset* — discovered, then `127.0.0.1`; see below | Hostname or IP the tunnel forwards to — a Docker service name, another machine on your LAN. Example: `"liferay"`. |
| `preserve_host` | bool | *unset* — on for a detected Liferay port only, see below | Forward the visitor's `Host` header unchanged instead of rewriting it to `target_host`. Needed when the local application generates absolute URLs from the host it is asked for, which Liferay does. `true` turns it on for every port. **`false` means the same as unset**: older tray and Inspector saves wrote it for everyone, so it does not switch off detection. Use `preserve_host_auto` for that. |
| `preserve_host_auto` | bool | *unset* — on | Whether `preserve_host` turns on by itself for a port identified as Liferay. `false` switches that off, so every port gets the rewritten `Host` unless `preserve_host: true`. |
| `insecure_skip_verify` | bool | `false` | Skip TLS verification when the **local** target serves HTTPS with a self-signed certificate. It has no effect on the connection to the gateway. |

#### Leaving `ports` unset

`ports` is the one key here whose default is not a value but a **decision**. Set it — in this
file, with `-ports`, or via `LFT_CLIENT_PORTS` — and the client publishes exactly that list and
does nothing else.

`-ports` and `LFT_CLIENT_PORTS` take whole numbers from 1 to 65535, separated by commas, with
spaces around each one allowed (`8080,3000` or `8080, 3000`). Anything else — `9999:80`,
`localhost:9999`, `9999 8095`, `9999;8095`, an empty entry — stops the client with an error
that names the bad value. It never falls back to discovery: until #2477 a malformed list was
silently dropped and the client published whatever answered on `8080`. A `ports:` entry in
this file outside 1–65535 is refused the same way.

Leave it out and the client works the ports out for itself, in this order:

1. **In a Liferay workspace** (a `client-extensions/` directory, `gradlew`, or
   `gradle.properties` in the working directory) it walks the tree for `client-extension.yaml`
   files and reads each one's `port`. Port `8080` is always published first, on your plain
   subdomain; each extension is published alongside it on a subdomain suffixed with the
   extension's key.
2. **Otherwise** it looks for a running instance: `docker ps`, then a probe of `8080`, `13000`
   and `3000` on `127.0.0.1`. This step reports a **host** as well as ports — see
   [Leaving `target_host` unset](#leaving-target_host-unset).
   - A container is a candidate when it is an LDM project's portal (the container named after
     its `com.liferay.ldm.project` label), or when its name or image mentions `liferay`, `dxp`
     or `ldm`.
   - Its ports count when they are published on this machine (all interfaces or loopback, as
     LDM binds a portal to `127.0.0.1`) and are `80`, `443`, `8080` or `3000`, or front
     Liferay's own `8080` (LDM gives a second project `8081`).
   - Never candidates: an LDM project's database, tunnel sidecar and client-extension
     containers, and LDM's shared `liferay-proxy-global`, `liferay-search-global` and
     `liferay-docker-proxy`, which serve every project on the machine.
   - The startup log names the container whose ports are published.
   - **More than one candidate stops the client** with an error naming each one and its ports;
     name the port you mean with `-ports`. With `-background` the error is printed before the
     client detaches and written to its log, which is where the tray's Connect shows it. Until
     #2462 discovery published every candidate's ports at once, and on an LDM machine published
     the shared proxy's `80` and `443` rather than the project.
3. **If neither finds anything**, port `8080`.

Worth knowing:

- `ports: [8080]` and no `ports` key at all are **not** the same thing. The first pins you to
  8080; the second is what gets you the scan. Until #1710 the client could not tell them
  apart — it defaulted to `[8080]`, which looked identical to an explicit request, so steps 1
  and 2 were unreachable for everyone.
- Step 2 can publish something other than 8080. A Docker container matching the name test
  above that publishes `80` or `443` and not `8080` will make that port your primary. Set
  `ports` explicitly if you need to be certain what gets published.
- The dashboard shows what was decided: one `Local:` line per published port, the primary
  saying where its list came from — `(Primary, from -ports)`, `(Primary, auto-discovered)` and
  so on. The Inspector's `/api/healthz` and `/api/info` check those same ports.

#### `preserve_host` and Liferay

Liferay builds every absolute link from the `Host` it is asked for. With the rewrite, it is asked
for the local target, so a tunnelled portal links to `http://127.0.0.1:8080` -- localhost links,
or a sign-in redirect loop. So when the client has **identified the target as Liferay** and
nobody set `preserve_host`, it turns it on **for the Liferay port only**:

**Liferay identifies itself.** Every portal page it serves carries a `Liferay-Portal` response
header (for example `Liferay-Portal: Liferay Digital Experience Platform`). So the client asks
each local port once with a `GET /`, sent with the *local* `Host`, and treats a port that
answers with that header as Liferay. That works however the port was chosen:

| How the target was found | The port treated as Liferay |
| --- | --- |
| `ports:`, `-ports` or `LFT_CLIENT_PORTS` | Any of them that answers with the `Liferay-Portal` header. |
| A local port that answered (no container, no workspace), such as a Tomcat bundle | The same: the port that answers with the header. |
| A Liferay workspace in the current directory | `8080`, the first port the workspace scan publishes, straight away. A workspace folder is only a guess (any Gradle project has `gradlew`), so if `8080` then answers **without** the header the client stops treating it as Liferay. The client-extension ports keep the rewrite: their dev servers can refuse a `Host` they do not know. |
| A discovered Liferay or LDM container | The host port in front of the container's own `8080` (for example `8081` for a second LDM project), identified from the image or LDM's label. It is not asked again, so it still works with the header switched off. |

**A Liferay that is still starting is caught when it comes up.** A tunnel is often started next to
a portal that takes minutes to boot, and until then it refuses connections. The client keeps
asking in the background, every 5 seconds for up to 15 minutes, and turns `preserve_host` on for
the port as soon as the header appears. From then on every request keeps its public `Host`,
without reconnecting:

```text
[Client] Liferay identified on port 8080 (Liferay-Portal: Liferay Digital Experience Platform): preserve_host is now on for it, ...
```

The header can be switched off with `http.header.version.verbosity=off` in
`portal-ext.properties`. A Liferay set up like that is not identified this way, so pass
`-preserve-host` (or set `preserve_host: true`) yourself.

Everything else keeps the rewrite, as before: a non-Liferay target, and `-target-host
my-project.local` behind an nginx virtual host, which relies on it to reach the right server
block.

The startup summary says which applies and why, for example:

```text
  preserve_host  on for 8080 (Liferay detected)
  preserve_host  off until Liferay is identified: watching 8080 for its Liferay-Portal header
  preserve_host  on for 8080 (Liferay workspace; confirmed or withdrawn by the port's Liferay-Portal header)
  preserve_host  off (preserve_host_auto: false in the config file), although Liferay was detected on 8080 -- ...
```

Precedence, highest first:

| Setting | Result |
| --- | --- |
| `-preserve-host` | every port, for this run |
| `-preserve-host=false` | no port, for this run: neither the every-port setting nor detection |
| `preserve_host: true` | every port |
| `preserve_host_auto: false` | no port |
| anything else, including `preserve_host: false` | the detected Liferay port, if there is one |

**To switch detection off**, set `preserve_host_auto: false` in the config file, or pass
`-preserve-host=false` for one run. `preserve_host: false` does **not** switch it off: the tray
and the Inspector wrote that line into every config they saved before this feature existed, so
it carries no decision. The Settings checkbox maps to `preserve_host` only -- checked is `true`,
unchecked leaves the key unset -- and neither form shows or writes `preserve_host_auto`, so a
save never switches detection off.

Liferay must also **accept** the public hostname, or it answers every request with HTTP 500 and
logs `Invalid host name`. Preserving the `Host` is what lets Liferay see that hostname at all.
The 500 page is Liferay's generic error page, so the client does not read it. Instead, the first
time a preserved hostname gets a 500 it repeats that `GET` once, in the background, with the
local `Host`. If that one is not a 500, the hostname is what Liferay refused, and the client
prints one hint per hostname naming both fixes: a Virtual Host (Control Panel > Instance
Settings > Virtual Hosts), or `virtual.hosts.valid.hosts` in `portal-ext.properties`, where a
wildcard such as `*.lfr-demo.se` covers every subdomain. The visitor's response is not changed.
[`doctor`](#checking-your-setup-doctor) runs the same check on demand.

#### Leaving `target_host` unset

`target_host` is the second key here whose default is a decision rather than a value, and it is
decided by the same call. Step 2 above does not only report ports — it reports the **host** it
found them on, and that host becomes `target_host` when nothing else supplied one.

Resolved in this order, first match wins:

| # | Source | Beats |
| --- | --- | --- |
| 1 | `-target-host <host>` | everything below |
| 2 | `LFT_TARGET_HOST` | the config file and below |
| 3 | `target_host:` in this file | discovery and below |
| 4 | **Auto-discovery** — the host reported by step 2 above | the built-in default |
| 5 | `127.0.0.1` | — |

Four things follow from that:

- **Only step 2 supplies a host, so anything that skips step 2 skips the host too.** Pinning
  `ports` — in this file, with `-ports`, or via `LFT_CLIENT_PORTS` — turns the whole scan off,
  and the workspace scan (step 1) reports ports and nothing else. In either case `target_host`
  is whatever you set, or `127.0.0.1`. The two keys are decided by one call, so they are not
  independent: you cannot pin your ports and still have the host discovered.
- **A discovered `localhost` is rewritten to `127.0.0.1`, and that is not cosmetic.**
  `localhost` commonly resolves to `::1` ahead of `127.0.0.1`. A target bound only to IPv4 is
  still reached on the second try where `::1` is *refused* — but where `::1` is *filtered*, by a
  firewall that drops rather than rejects, that same fallback is a connection timeout instead of
  a fast retry. This client exists to show a local Liferay to a customer over a public URL, and
  a stall mid-demo costs immeasurably more than the microsecond the literal saves. So the client
  dials the literal, exactly as it does everywhere else it has to pick one.
- **Anything else discovery reports is used verbatim.** Only the exact string `localhost` is
  rewritten, never anything that merely looks loopback-ish. Both discovery paths report
  `localhost` today, so in practice discovery hands you `127.0.0.1` — the same endpoint the
  fallback would have given you, now set explicitly rather than left empty. The rule matters for
  the case that is coming: the `docker ps` path is the one that could reasonably learn to report
  a container name or a network alias, and rewriting a real hostname would forward your traffic
  somewhere else entirely.
- **`-target-host ""` suppresses nothing.** An empty value never overrides (see
  [Precedence](#precedence)), and it does not switch discovery off either — the client tests the
  host it ended up with, not whether you typed the flag.

One asymmetry worth knowing, unrelated to discovery: `LFT_TARGET_HOST` is parsed as a URL and
reduced to its hostname, so `http://liferay:8080` becomes `liferay`. `-target-host` and
`target_host:` are taken literally, so give those two a bare host or IP.

### Who may reach your tunnel

| Key | Type | Default | What it does |
| --- | --- | --- | --- |
| `passcode` | string | *empty* — no passcode | Passcode visitors must enter before the tunnel serves them. Example: `"letmein"`. |
| `whitelist_ips` | string | *empty* — no restriction | Comma-separated IP addresses and CIDR ranges allowed through. Example: `"203.0.113.4, 198.51.100.0/24"`. |
| `basic_auth` | string | *empty* | HTTP Basic Auth, as `"username:password"`. Applied by the gateway, so it protects the public URL, not just the local app. |
| `rate_limit` | int | `0` — let the gateway decide | Requests per second, per subdomain. The gateway lowers your figure to your account's limit and then to its own `max_tunnel_rate_limit`, and applies those to `0` as well — so `0` means "whatever the gateway allows", not "unlimited". Example: `50`. |

`passcode` and `whitelist_ips` combine as **OR**: a visitor who satisfies either one is let
through. Set only the one you mean.

**Guessing is limited** for `passcode` and `basic_auth` (#2759). After 10 different wrong
guesses within about 15 minutes, that visitor address is refused for 15 minutes, even with the
right answer. They get `429` with a `Retry-After` header, and the passcode page says how long to
wait.

* **Counted per visitor address, per tunnel, per credential.** An IPv6 visitor's whole /64 counts
  as one address. A lockout on one tunnel doesn't affect that visitor on other tunnels, and
  passcode and Basic Auth guesses are counted separately.
* **Repeats don't count.** Sending the same wrong value again, as a stale browser tab or script
  does, counts once. A Basic Auth request without credentials, which a browser sends first, doesn't
  count at all.
* **A shared address shares the count.** Everyone behind one office or mobile-network NAT
  address, or on one IPv6 network, is one visitor to this check. Ten different wrong guesses from
  any of them lock all of them out for 15 minutes: of the passcode form, or, because Basic Auth
  has no session, of a Basic Auth tunnel entirely. Visitors who already entered the passcode keep
  their session.
* **Kept by the gateway serving the tunnel, in memory.** A gateway restart ends a lockout early.

### Local behaviour

| Key | Type | Default | What it does |
| --- | --- | --- | --- |
| `maintenance_path` | string | *empty* — built-in page | Path to an HTML file served with `503` while the Inspector's maintenance toggle is on. If the file cannot be read, the built-in page is served instead. Example: `"/Users/you/maintenance.html"`. |
| `latency` | duration | `0s` | Simulated round-trip latency added to every proxied request, for demonstrating a slow link. Example: `"200ms"`. |
| `bandwidth` | string | *empty* — unthrottled | Simulated bandwidth ceiling. Accepts `bps`, `kbps`, `mbps`, `gbps` and byte-per-second forms such as `kb/s`; a bare number is bytes per second. Example: `"512kbps"`. |
| `theme` | string | *empty* — your portal preference | Theme for the injected tunnel banner: `light`, `dark`, `system` or `time`. Example: `"dark"`. |
| `log_dir` | string | `~/.lfr-tunnel/logs` | Where the persistent traffic and error logs are written. A leading `~` is expanded. Changing it applies to the next run: the logs already open cannot be moved. Example: `"~/tunnel-logs"`. |
| `hooks` | map | *empty* — nothing runs | Shell commands run when the tunnel moves between gateways: `warning_received`, `stopping`, `stopped`, `starting`, `started`. Each is passed to `/bin/sh -c` with `LFT_EVENT`, `LFT_NODE_ID`, `LFT_SECONDS_REMAINING`, `LFT_FAILOVER_REGION` and `LFT_SUBDOMAIN` set, bounded at 15 seconds, ended early if you stop the client (with everything it started), and its exit status is logged but cannot veto the move. A pinned (`-pin`) client is never warned off a gateway and never moves, so it fires neither `warning_received` nor `stopping`; since [#1946](https://github.com/peterrichards-lr/lfr-tunnel/issues/1946) it does reconnect to its own gateway after a restart, which fires the other three. See [Client Lifecycle Hooks](getting_started.md#client-lifecycle-hooks-failover-automation) for the full contract. |

---

## Keys that are not settings

One is not a key at all; two were removed. They are listed here so that finding them in the
struct, the example file or someone else's config does not read as a feature you are missing.
`token_file` used to be on this list: it was removed in #1709 as never-implemented and then
implemented properly in #1758, and it is now a real setting — see
[Identity](#identity).

| Key | Status |
| --- | --- |
| `regions_unavailable` | Not a config key. The gateway reports the regions that are currently down, and the client uses that to cache a provisional election rather than a 24-hour one. It cannot be set from the file. |
| `bypass_proxy` | **Removed** (#1709). Never implemented — added with `theme` in July 2026 and read by nothing, in Go or in the UI. |
| `nav_placement` | **Removed** (#1751). Unlike the two above it did work: it selected the Inspector's own navigation layout — `"sidebar"`, or empty for top tabs — from #606 on 17 July 2026 until the dashboard rewrite in #783 deleted the JavaScript that applied it six days later, without saying so. The Go half stayed and kept accepting the key for six weeks, so the Inspector offered to save a setting it could not act on. The July 2026 layout switcher is not coming back; a future Inspector layout option should be designed afresh rather than by reviving this key. |

Leaving either removed key in a config file is harmless. The loader does not reject unknown
keys, so an existing `~/.lfr-tunnel/config.yaml` that still sets them loads exactly as it did
before — they are ignored now, which is what they were doing anyway. The one visible change is
that the Inspector no longer writes them back when it saves the file.

`token_file` is the exception, because it is a setting again: a config file that still carries a
`token_file:` left over from before now **has it honoured**, and the client stops with an error
if the path it names cannot be read. That is the intended behaviour and not a regression — the
path was one you meant to work — but it is the one retired key whose reappearance in an old file
does something.

---

## A complete example

Every setting that does something, with the values a real user is likely to want. Delete what
you do not need; nothing here is required.

```yaml
# ~/.lfr-tunnel/config.yaml

# --- Gateway and region ---

# Start from this gateway but still elect the closest region and fail over.
# Not the same as -pin, which would pin this client here.
server_url: "https://tunnel.example.com"

# Leave empty to elect by latency. Setting it skips the probe entirely.
region: ""

# Fallback name -> URL map. Replaced by the live list the gateway serves.
regions: {}

# Stop reporting this client's region probe round-trip times.
disable_latency_report: false

# --- Identity ---

# Keep your token in ~/.lfr-tunnel/token instead of here.
auth_token: ""
subdomain: "your-name-se"
custom_domain: ""

# --- What is exposed ---

# Omit this key entirely to let the client scan your workspace / discover a running
# instance. Listing ports here pins them and skips discovery.
ports:
  - 8080
  - 3000
target_host: "127.0.0.1"
# Leave unset to turn it on for a detected Liferay port only; true = every port.
# preserve_host: true
# Stop the client turning it on by itself for a detected Liferay port.
# preserve_host_auto: false
insecure_skip_verify: false

# --- Who may reach it. passcode and whitelist_ips combine as OR ---

passcode: ""
whitelist_ips: ""
basic_auth: ""
rate_limit: 0

# --- Local behaviour ---

maintenance_path: ""
latency: "0s"        # e.g. "200ms" to demonstrate a slow link
bandwidth: ""        # e.g. "512kbps"
theme: "system"
log_dir: ""

# --- Run something when the tunnel moves gateway. All optional. ---

hooks:
  warning_received: ""
  stopping: ""
  stopped: ""
  starting: ""
  started: "/usr/local/bin/repoint-virtual-host.sh"
```

The [committed
example](https://github.com/peterrichards-lr/lfr-tunnel/blob/master/resources/client/client-config.example.yaml)
carries the same keys plus `token_file`, so that it stays a complete record of everything the
parser accepts. It carries no removed key: a test rejects any key `ClientConfig` does not
accept, since a user copying one would believe they had applied a setting that does nothing.

---

## Secrets

> [!CAUTION]
> `auth_token`, `passcode` and `basic_auth` are credentials. Never commit this file to a
> repository, and never put it inside a project workspace.

Prefer keeping the token out of the file altogether. `lfr-tunnel login` writes it to
`~/.lfr-tunnel/token` with `0600` permissions, and the client reads it from there whenever
`auth_token` is empty. For the restricted-secrets-file approach used in LDM, see [Step 3 of the
Getting Started Guide](getting_started.md#step-3-authenticate-and-store-your-token).

**Saving from the Inspector or the tray GUI will not put it back.** Both save the whole config,
and until #1772 that copied whichever token they had resolved -- from `~/.lfr-tunnel/token`, from
`token_file:`, from `~/.config/lfr/secrets`, or from `LFT_CLIENT_TOKEN` -- into `auth_token:`,
silently, the first time you changed any unrelated setting. A token now reaches this file only if
it is the token this file already held, or one you typed into the Settings form yourself.

### Keeping the token out of this file

`~/.lfr-tunnel/token` is picked up automatically, but only from that one path. `token_file:`
names any path you like:

```yaml
# ~/.lfr-tunnel/config.yaml -- contains no credential
server_url: "https://tunnel.example.com"
subdomain: "your-name-se"
token_file: "~/.config/lfr-tunnel/pat"
```

This is the setting to reach for when the config file is going to be **read by someone else** —
pasted into a support thread, committed to a dotfiles repository, copied to a second machine, or
quoted back to you from the startup configuration block. The token stays in a file you never
have to show anyone.

Three behaviours are worth knowing before you rely on it:

* **It wins over `auth_token:`.** If both are set, the file is used and the inline value is
  ignored. You do not have to get the two-step migration right in one edit.
* **A bad path stops the client**, with an error naming the path. It does not fall back to "no
  token", because that arrives later as an authentication failure and sends you to the portal to
  re-issue a PAT that was never the problem.
* **The file's permissions are checked but not enforced.** A group- or world-readable token file
  produces the same start-up warning as `~/.lfr-tunnel/token`, and the client carries on. It is a
  warning rather than a refusal on purpose: a file created with the usual `022` umask is `0644`,
  and the easiest way around a refusal would be putting the token back inline in this file —
  whose own permissions nothing checks at all. Set them yourself: `chmod 600` on whatever
  `token_file:` names.

The startup configuration block reports **which** of these supplied the token, by name and path,
and never the token itself:

```
[Client] Configuration:
  ...
  config file    default location
  token from     token_file (/Users/you/.config/lfr-tunnel/pat)
```

### This file's own permissions

On macOS and Linux the client warns on start-up if a token or secrets file is group- or
world-accessible. It does not check this file's permissions, so set them yourself:

```bash
chmod 600 ~/.lfr-tunnel/config.yaml
```

---

## Checking a subdomain before you use it

`lfr-tunnel check-subdomain <name>` asks the gateway whether `<name>` is free, on every domain the
gateway issues tunnels on, using the token and gateway this file and the steps under
[Precedence](#precedence) resolve. No token is typed on the command line.

```text
$ lfr-tunnel check-subdomain acme-poc
acme-poc.lfr-demo.se      unavailable -- subdomain is already taken
acme-poc.lfr-demo.online  available
Suggestions on lfr-demo.se: acme-poc-dev, acme-poc-app, acme-poc-tunnel
```

A name is unavailable when a tunnel on any region holds it, when another user has reserved it
(or held it within the quarantine window after their reservation expired), or when it breaks the
naming rules: 3 to 63 letters, digits and hyphens, not starting or ending with a hyphen, and not
a reserved word. Your own reservation
does not count against you. Suggestions are names the gateway has checked the same way.

For an available name the gateway also says what connecting with it would mean for **you**, by the
same rules registration applies (#2615):

| Shown | Meaning |
| --- | --- |
| `available -- reserved by you` | It is your reservation. |
| `available -- connecting reserves it for you` | Your role may reserve on connect; it will be reserved for you. |
| `available, but reserve it in the portal first` | Your role must reserve names in the portal before using them; connecting now is refused. |
| `available, but your reservation quota is full` | Connecting would reserve it, and you have no reservations left. |

An older gateway does not say, and the name is shown as plain `available`.

`check-subdomain` must be the first argument. Its own flags go after it, before or after the
name:

* `-token <token>` uses that token instead of the resolved one. Prefer the token file.
* `-config <path>` reads a different config file.

The exit status is meant for scripts:

| Exit | Meaning |
| --- | --- |
| `0` | Every domain answered, and you can connect with the name on at least one. |
| `1` | Every domain answered, and the name is available on none. |
| `2` | Anything else: no gateway or token configured, the token not accepted, the gateway unreachable, or any one domain that could not be checked. |
| `3` | Every domain answered, and the name is available, but on none can you connect with it yet: reserve it in the portal first, or free up your reservation quota. |

Before #2615, `0` meant only "available", including names you would then be refused. From an older
gateway, which says nothing about you, an available name still exits `0`.

A domain that could not be checked is printed as `unknown`, never as `available`, and makes the
exit status `2` even when another domain is available.

When the token is not accepted, the client prints where it read it from, and what will replace
it, exactly as it does when a tunnel's registration is refused. A regional edge cannot answer
this question, so pointing the client at one (`LFT_SERVER_URL`) prints the control plane's
address instead.

Availability is a snapshot: the tunnel's registration decides. Between the check and the
registration another user can take the name, or your reservations can change.

An older gateway ignores the domain it is asked about and checks only the one it would assign
you. The client prints that answer without a domain and says so. Such a gateway also misses
tunnels on other regions and other users' reservations, so treat `available` from it as
provisional.

---

## Checking your setup: `doctor`

`lfr-tunnel doctor` checks the things that otherwise surface as a failure in front of a customer.
It changes nothing and opens no tunnel. Each check reports `PASS`, `FAIL` or `UNKNOWN`, and
`UNKNOWN` means the check could not run, never that it passed:

| Check | PASS | FAIL | UNKNOWN |
| --- | --- | --- | --- |
| **Token** -- where it was read from, and whether the gateway accepts it | accepted | no token anywhere, or refused | gateway unreachable, a regional edge, or an older gateway |
| **Install path** -- whether this binary is where the installers put it (`~/liferay/lfr-tunnel`, or the gateway's `install_dir`). Any `LFR_TUNNEL_*_INSTALL_DIR` or `LFT_INSTALL_DIR` that is set is listed | in that directory | somewhere else | the gateway's `install_dir` could not be read |
| **preserve_host** for the Liferay port | on | off | no Liferay port found |
| **Liferay accepts the tunnel hostname** -- the differential probe described in [`preserve_host` and Liferay](#preserve_host-and-liferay), with the fix if it fails | accepted | refused | no Liferay port or hostname, Liferay unreachable, or a 500 for the local `Host` too |

The install-path check looks at the path only. The client cannot see whether an EDR exclusion is
applied; see [InfoSec](infosec.md), section 3.

Its flags come **after** the word `doctor`:

```bash
lfr-tunnel doctor -ports 8080 -hostname dev-tomcat.lfr-demo.se
```

| Flag | Meaning |
| --- | --- |
| `-ports` | The Liferay port to check. Without it, the port is found the way a tunnel start finds it (workspace or discovery). |
| `-target-host` | The host that port is reached on. |
| `-subdomain` | Your subdomain. With the gateway's domain it gives the hostname to check, which is a guess and says so. |
| `-hostname` | The full public hostname to check. Use it when the guess is wrong, or for a custom domain. |
| `-preserve-host`, `-preserve-host=false` | As for a tunnel start. |

The exit status is `0` when every check passed, `1` when any failed, and `2` when none failed but
any is `UNKNOWN`.

---

## See also

* [Getting Started Guide](getting_started.md) — installing, registering, claiming a token, and
  the flags you are most likely to use.
* [Liferay Employee Quick-Start Guide](liferay-se-guide.md) — the hosted gateway for Liferay employees: SSO sign-in, LDM, and EDR path exclusions.
* [Control Plane Setup](server/setup_guide.md) — the *server* configuration file, which is a
  different file with different keys.

<!-- markdownlint-disable MD049 -->
---
*Last Updated: 2026-12-24* | *Last Reviewed: 2026-12-24*
