# Quick start

Share your local Liferay on a public HTTPS address in about five minutes. This page is for
Liferay employees using the hosted gateway (`tunnel.lfr-demo.se`). Every step links to the
full guide if you need more.

## 1. Install

macOS / Linux:

```bash
curl -fsSL https://tunnel.lfr-demo.se/install.sh | sh
```

Windows (PowerShell):

```powershell
irm https://tunnel.lfr-demo.se/install.ps1 | iex
```

Then open a **new** terminal so the client is on your `PATH`.
([More about installing](liferay-se-guide.md#step-1-install-the-client))

## 2. Sign in

```bash
lfr-tunnel login
```

Your browser opens. Sign in with Liferay SSO and click **Generate Token**. The token is saved
for you, so you only do this once. ([More about signing in](liferay-se-guide.md#step-2-sign-in-with-liferay-sso))

## 3. Start a tunnel

Pick a subdomain (your name is a good start) and point it at Liferay's port:

```bash
lfr-tunnel -subdomain your-name -ports 8080
```

The client prints your public address, for example `https://your-name.lfr-demo.se`. Open it
and share it. Press `Ctrl+C` to stop.

> [!IMPORTANT]
> **If the address shows an error page or sends you to `localhost`**, Liferay hasn't been told
> to accept the tunnel's hostname. Add this line to `portal-ext.properties` and restart Liferay:
>
> ```properties
> virtual.hosts.valid.hosts=localhost,127.0.0.1,*.lfr-demo.se,*.lfr-demo.online
> ```
>
> You only do this once per Liferay. LDM does it for you.
> ([Why](liferay-se-guide.md#2b-why-liferay-generates-localhost-urls-and-how-to-stop-it))

## Recipes

Copy the one that matches how you run Liferay.

**An LDM project**: LDM configures Liferay and starts the tunnel for you.

```bash
ldm share start my-project --subdomain your-name
```

**A Liferay Workspace with client extensions**: run it from the workspace root, with no
`-ports`. The client finds Liferay and every client extension, and gives each its own address
(`your-name-my-extension.lfr-demo.se`).

```bash
lfr-tunnel -subdomain your-name
```

**A Tomcat bundle or a Liferay container with port 8080 published**:

```bash
lfr-tunnel -subdomain your-name -ports 8080
```

**Liferay on a local hostname or behind a proxy** (for example `my-project.local` on port 80):

```bash
lfr-tunnel -subdomain your-name -ports 80 -target-host my-project.local
```

**Can't install the client?** Run it in Docker instead. You need a token from the portal at
`https://tunnel.lfr-demo.se`.

```bash
docker run -d --name lfr-tunnel \
  -e LFT_CLIENT_TOKEN="your-token" \
  -e LFT_TARGET_HOST="host.docker.internal" \
  peterjrichards/lfr-tunnel:latest \
  -bootstrap https://tunnel.lfr-demo.se -subdomain your-name -ports 8080
```

On Linux, add `--add-host=host.docker.internal:host-gateway` after `docker run -d`.
([Docker Compose and other setups](liferay-se-guide.md#3-exposing-a-liferay-docker-container-or-custom-image))

## Everyday commands

| To | Run |
|---|---|
| Check a subdomain is free | `lfr-tunnel check-subdomain your-name` |
| Run in the background | `lfr-tunnel -background -subdomain your-name -ports 8080` |
| See whether it's connected | `lfr-tunnel -status` |
| Stop a background tunnel | `lfr-tunnel -stop` |
| Check your setup before a demo | `lfr-tunnel doctor -subdomain your-name -ports 8080` |
| Update the client | `lfr-tunnel -upgrade` (older than v1.52.9? re-run the install command instead) |

## Next steps

- [Liferay Employee Guide](liferay-se-guide.md): LDM options, Tomcat and Docker in depth, and
  what to do when links point at `localhost`.
- [Client configuration file](client_configuration.md): set your subdomain and ports once and
  stop typing flags.
- [Exposing any local HTTP service](exposing-any-http-service.md): share a Node app or anything
  else that isn't Liferay.
- [Using your own domain](custom_domains.md): serve a tunnel at a domain you own.
- Stuck? See [Getting help](liferay-se-guide.md#getting-help).

<!-- markdownlint-disable MD049 -->
---
*Last Updated: 2026-12-15* | *Last Reviewed: 2026-12-15*
