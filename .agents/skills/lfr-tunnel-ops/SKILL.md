---
name: lfr-tunnel-ops
description: Operations, deployment, build, and diagnostic helper skill for the Liferay Tunnel project. Activate this skill when asked to build client binaries, sign binaries, deploy to the VPS, enable/disable maintenance mode, run tests, or check/diagnose the gateway.
---

# Liferay Tunnel Operations & Deployment Guide

This skill guides you through the common operational tasks for the Liferay Tunnel (`lfr-tunnel`) project, including compilation, binary signing, deployment to the VPS, maintenance mode controls, and diagnostics.

## 0. One-Time Setup: Deployment Target

Every `lfr-tunnel-ops` command below that talks to the central VPS (`deploy`, `deploy-clients`, `maintenance`, `diagnose`, `reconcile-nginx`) resolves *which* VPS, as which user, with which SSH key -- none of them hardcode a specific server. Resolution order per field, highest precedence first: a command's own `-i`/`-u`/`-s` flags, then `VPS_USER`/`VPS_IP`/`LFT_IDENTITY_FILE` environment variables, then `lfr-tunnel-ops.yaml` (gitignored, at the repo root).

Copy `lfr-tunnel-ops.yaml.example` to `lfr-tunnel-ops.yaml` and fill in your actual central VPS's user/host/SSH key once, and every command below just works without repeating `-i` on each invocation. If nothing is configured through any of the three sources, the command exits with a clear error naming exactly which field is missing, rather than silently deploying to the wrong place.

### Finding the targets — look these up, don't ask

`lfr-tunnel-ops.yaml` typically defines only `central`. **Its lack of edge entries does not mean the edge details are unknown** — they are all on the machine already. Read them rather than asking the operator:

| What | Where to read it |
| --- | --- |
| Which edge nodes exist, and their Elastic IPs | `scripts/liferay/dns/lfr-demo-production.yaml` — the authoritative record, kept in sync with live DNS after #941. **Read it; do not copy the list into other docs, which is how it drifted in the first place.** |
| Public hostnames | `<region>.lfr-demo.se`, one per edge named in that file; central is `tunnel.lfr-demo.se` |
| SSH keys | `ls ~/.ssh/lfr-tunnel-*.pem` — one per box, named by AWS region rather than by edge name, so match on region |
| SSH user | `ubuntu` on central and every edge |
| Which edges the gateway believes in | `edge_nodes` in `/etc/lfr-tunneld/server-config.yaml` on central |
| Live admin settings | `/etc/lfr-tunneld/lfr-tunnel.db` on central, table `admin_settings` — note `domain_allocation_rule` and `default_domain` live here and override the YAML |

So an edge deploy needs no new information. **Every edge is already a named target in
`lfr-tunnel-ops.yaml`** (`central`, `us`, `apac`, `sa`, `in`), so the current form is:

```bash
AWS_PROFILE=lfr-tunnel ./bin/lfr-tunnel-ops deploy -target <name>
```

`-target` is not optional here: with more than one target declared, `deploy` exits with
`defines multiple targets (...) -- specify which one with -target or LFT_OPS_TARGET` rather than
guessing. The flag form (`-u ubuntu -s <region>.lfr-demo.se -i ~/.ssh/<matching-key>.pem`) still
works and is what you need for a node not yet in the file; set `aws_region` on any edge with a
power schedule so `deploy` starts it, deploys, and stops it back.

**There is exactly one way to deploy an edge, and it does one node at a time.** There is no
fleet-wide flag and no wrapper script — `scripts/liferay/deploy-edge-nodes.sh` was deleted in
#2048 because a second entry point that could not run read as the supported route right up to
the moment someone tried it. Deploy the fleet by invoking the command once per edge:

```bash
for e in us apac sa in; do AWS_PROFILE=lfr-tunnel ./bin/lfr-tunnel-ops deploy -target "$e"; done
```

Do not add a script for this. A fleet loop that aborts on the first failure leaves the fleet on
mixed versions, which is the state that makes "which box is on what" a question mid-incident;
doing it properly needs `DeployCommand` to return errors rather than call `os.Exit` (see the
power-restore ordering behind #1183/#1453 and its static guard), and that is a deliberate piece
of work, not a wrapper.

Remember that deploying an edge restarts it, which drops its control channel to central and will trigger a client failover. Deploy before a failover test, not during one.

### Which nodes a change has to reach

The skill said how to deploy an edge and never said WHEN you must. That gap cost a release:
#2109 fixed the passcode challenge page in `pkg/server/proxy.go`, central was deployed, the fix
was announced as live -- and the owner's tunnel was served by `apac`, still running the old
binary, so the passcode gate stayed broken. `in` turned out to be four versions behind.

Decide by asking **which process executes the changed code**, not by habit:

| Changed | Reaches users via | Deploy |
| --- | --- | --- |
| `pkg/server/proxy.go`, `passcode.html`, anything serving tunnelled traffic or its error pages | the gateway holding the **lease** -- usually an EDGE | **every node** |
| the portals (`dashboard.html`, `static/dashboard.js`, `ui/`), `pkg/server/api*.go`, the DB | the control plane only | `central` |
| `cmd/lfr-tunnel`, `pkg/client` | the signed client binaries | `central` + `deploy-clients` |

**The data plane is not central.** `peters.lfr-demo.se` resolves to whichever edge holds the
lease, and that node renders the passcode page, the 502 page and every proxied response. A
central-only deploy changes none of them.

When in doubt, deploy the fleet: an edge restart costs one failover, and a gateway left on an old
binary costs a defect that looks fixed and is not.


**Managing more than one environment** (e.g. staging/production) from the same checkout: use `lfr-tunnel-ops.yaml`'s multi-target shape (a `targets:` map of named entries, see the commented-out block in `lfr-tunnel-ops.yaml.example`) instead of the flat `central:`/`nginx:` shape. Select which one a command uses with `-target <name>` or the `LFT_OPS_TARGET` env var (same flag-wins-over-env precedence as everything else). If the file defines exactly one target, it's used automatically; if it defines more than one and neither is set, every command errors out listing the available names.

---

## 1. Running Tests and Checks

Always run unit and E2E integration tests before proposing deployment.
- **Unit Tests (EDR Safe)**:
  ```bash
  make test
  ```
  *Note: On local dev machines, tests must run inside `/private/tmp` due to local EDR restrictions. The Makefile handles this automatically by exporting `GOTMPDIR` (default `/private/tmp` via `LFT_TEST_DIR`). See the `edr-constraints` skill for why — never run bare `go test`.*
- **Standard Docker E2E Tests**:
  ```bash
  make e2e
  ```
- **SSO/Keycloak E2E Integration Tests**:
  ```bash
  make e2e-sso
  ```

---

## 2. Compilation and Binary Building

- **Build Local Client & Server Binaries**:
  ```bash
  make build
  ```
  *(Outputs `bin/lfr-tunnel` and `bin/lfr-tunneld`)*
- **Build Multi-Platform Client Binaries**:
  ```bash
  make ops-bin
  ./bin/lfr-tunnel-ops build
  ```
  *(Outputs to `dist/`: Darwin arm64/amd64, Linux arm64/amd64, and Windows amd64)*
  *Note: build the `lfr-tunnel-ops` binary first and run the compiled binary — never `go run ./cmd/lfr-tunnel-ops ...`. That pattern is the same unsigned-binary-executed-from-temp-dir shape the local EDR flags; see the `edr-constraints` skill.*

---

## 3. Creating a Release & Bumping Version

To automate the release lifecycle (bumping the version in `pkg/config/version.go` and `whats-new.json`, creating a release branch, pushing it, and raising an auto-merging Pull Request), use the automated release script.

- **Run Release Automation**:
  ```bash
  ./scripts/create-release-tag.sh <NEW_VERSION_TAG>
  ```
  - `NEW_VERSION_TAG` must follow semantic versioning (e.g., `v1.17.0`).
  - *Note: the script requires you to be on the `master` branch (it pulls latest before branching); it does not itself check for a clean working tree — commit or stash unrelated changes first regardless.*
  - *Note: the script creates and pushes a `release/<version>` branch and PR only (a slash, matching `git checkout -b release/$NEW_VERSION` in the script itself and the `startswith("release/")` guard it uses to refuse a second open release PR). It does not create or push a git tag — tagging is a manual step the script prints as its final instruction.*
  - **CRITICAL COMPLIANCE NOTE**: Never use `--admin` to bypass branch protection rules to merge the resulting PR, or any other PR. The AI assistant must let CI/CD checks pass naturally and follow the repository rules to the letter.

### Before the tag: run the hook suite against master

`git push origin <tag>` cannot be undone (see below), so the last check before it has to happen
*before* it, not in the PR that preceded it:

```bash
git switch master && git pull --ff-only && make test-hooks    # ~50s
```

**v1.51.0 was cut from a master whose hook suite was failing** (#2329, #2331). The sequence:

```
08:11   a PR merges, touching only pkg/client/ and cmd/      Hook Tests: skipping
08:34   the release PR merges, version.go + whats-new.json   Hook Tests: skipping
09:41   the next PR touches a filtered path — the red surfaces
```

Both skips were correct under the path filter of the day. Every required check that *ran* was
green, twice, including on the release itself. #2330 has since removed that filter so the suite
runs on every PR and that exact sequence cannot repeat — but a release is cut from **master**, not
from a PR, and nothing else looks at master at the moment of tagging.

Prose rather than a script, deliberately: `create-release-tag.sh` raises the version-bump PR and
explicitly does *not* tag, so there is no single command to wrap. The check belongs where a human
or an agent types `git tag`.

### Before the announcement: name the test for every capability you name

A release announcement is a claim that something works. The release gates do not check that —
they check that master is **green**, and *a capability with no tests is green by default.* The
cleaner the board looks, the more confident the post gets.

So for every capability named in an announcement, name two things:

1. **The doc that describes it**, and confirm it is current:
   `python3 scripts/check_docs_review.py --changed-files <doc>`
2. **The evidence that it works** — exactly one of:
   - a test that **asserts on the capability's user-visible output**, or
   - a manual or production exercise, **named, with the date it was last run**, or
   - nothing — in which case **leave the capability out of the post.**

"It is in the changelog" is evidence that it shipped, not that it works.

**"A test whose filename matches" is not evidence, and this is the step that gets faked.**
Twenty-odd `*_test.go` files match `failover`; none of them exercises a client actually moving
region and coming back — that gap was closed by a *production capture*, not a test. Naming
`reelection_test.go` for cross-region failover would satisfy a careless reading of this rule with
a true statement while the announced capability has no test at all. For anything above unit scope
the second option is usually the honest answer, which is why it is listed as an equal rather than
a fallback.

**v1.51.1's announcement led with the MCP server.** Within the hour, reconciling `docs/mcp.md`
against the code turned up #2336: `start_tunnel` **could never** report success. It
matched the state file against the PID of the process it spawned, but `-background` spawns a
further process and *that* one writes the state file, so the success branch — the one carrying
the public URLs — was unreachable. It shipped that way in v1.15.0 and survived ~36 releases.

Two signals were already there and both were misread:

- `docs/mcp.md` still called the feature *"the proposed design and specification"*. That was
  treated as tidying-up to do afterwards, rather than as **nobody has looked at this since it was
  written**.
- `grep -rn start_tunnel pkg/mcp/*_test.go` returned nothing. Nobody asked.

#2336 is fixed (#2339) and `start_tunnel` now has tests. The lesson is kept in the past tense
because the sequence is what this section is for, not the defect.

The bug was old and not a regression. **Announcing it was the new mistake**, and the cost is
paid by whoever follows the post into a tool that cannot work.

`make check-mcp-coverage` now enforces the second signal for MCP specifically — every advertised
tool must be mentioned by a test, as a ratchet that can only shrink (#2337). The rule above is
the general form, and it is prose because the set of capabilities an announcement names is not
derivable from the tree.

### Pushing the tag is one-shot — verify the run started

`git push origin <tag>` is the only thing that triggers `.github/workflows/release.yml`. Its
trigger is `on: push: tags: ['v*']` and it has **no `workflow_dispatch`**, so there is no manual
way to start it.

**A tag cannot be re-pushed to try again.** The `Protect Version Tags` ruleset forbids `deletion`
and `update` on `refs/tags/v*`, for everyone — the repository owner included. So if the push does
not produce a run, that version has no GitHub release and never will. The next version is the
only remedy.

This is not hypothetical: on 2026-08-26 the `v1.48.6` tag pushed cleanly and GitHub never created
a run, during an Actions backlog that was also producing `startup_failure` on unrelated
workflows. The tag is correct and points at the right commit; the release simply does not exist.

**So immediately after pushing a tag, confirm the run exists** rather than assuming it:

```bash
gh run list --workflow=release.yml --limit 1
gh release view <tag>
```

If no run appeared within a minute or so, say so at once. There is nothing to retry, and the
sooner it is known the sooner the next release can carry the fix.

What a missing run does and does not affect, so the blast radius is not overstated:

- **Missing**: the GitHub Release and its assets, and the push to the orphan `checksums` branch
  that the portal reads over `raw.githubusercontent.com` (see `docs/architecture.md`). Both stay
  at the previous version, *consistently* — nothing is mismatched, that tier simply skips a
  version.
- **Unaffected**: everything in §4 and §5. The gateway deployment, the locally signed client
  binaries and the downloads page are a separate path with separate bytes — `scripts/minisign_helper.go`
  spells out that CI's binaries and the locally OS-codesigned ones are deliberately not the same.
  A missing GitHub release does not hold up a deployment.

If making the run recoverable is wanted, that is a change to `release.yml`: a `workflow_dispatch`
with a tag input, dispatched from `master`. Note it cannot be dispatched *at* an existing tag —
`workflow_dispatch` is only offered where the workflow file at that ref declares it, so any tag
predating the change stays unrecoverable.

### Every release: does `min_client_version` move?

Ask this at every release, and record the answer in the release PR's description, even when it is
"no". It is an operator decision, not user news, so it does not belong in `whats-new.json`. Until
#2750 nothing asked, and the floor sat at v1.52.17 from 2026-12-10 while six client releases
shipped. Nobody decided that it should; nobody was asked.

**Raise it to the new version** only when old clients cause real harm:

- a security fix in the client;
- a protocol or compatibility change;
- a server fix that only works with the new client.

**Otherwise, move it on by time.** Raise it to the newest release that is at least about 3–4
weeks old. If the floor is already there or higher, leave it alone.

```bash
git for-each-ref --sort=-creatordate --format='%(creatordate:short) %(refname:short)' 'refs/tags/v*' | head -15
curl -s https://tunnel.lfr-demo.se/api/version | python3 -m json.tool | grep -E '"(min|latest)_version"'
```

Worked example, v1.52.23 on 2026-12-24: the newest release at least three weeks old was
v1.52.14 (2026-12-03), and the floor was already v1.52.17, so it stayed.

**Why not raise it at every release:**

- Releases come in bursts: four in one week in December, two on some days.
- Every raise starts a new grace window (`min_client_version_grace_days`, default 14) and sends a
  new email to every user who then registers below the floor. Raising at every release would warn
  people who upgraded last week, and refuse them 14 days later.
- A rolling "last N releases" rule was turned down on 2026-11-20 for the same reason: counting
  versions measures how often we release, not how stale a client is.

#### Where the floor is enforced

**Central enforces it.** Edges hold no database, so a registration arriving at an edge is checked
on central, against central's `min_client_version` and the per-user window in central's database
(`pkg/server/server.go`, the edge registration path, #1988). An edge's own value only appears as
`min_version` in its `/api/version`. A client reads that from the gateway it is configured with,
usually central, for its start-up warning and its upgrade offer.

So **central's edit is the one that changes who gets refused**, and its timing is the one that
matters. Still keep every edge identical: a client configured against an edge would otherwise be
told a different floor from the one central enforces.

#### Applying a raise

On each node:

1. back up `/etc/lfr-tunneld/server-config.yaml`;
2. set `min_client_version`;
3. validate with `-check-config` (§6c), and restore the backup if it fails;
4. restart.

Write the steps to a script file with a file tool, then run `ssh … 'bash -s' < script`. A heredoc
or an inline command that names the daemon is refused by Claude Code's Bash guard (see
`edr-constraints`), even though the daemon runs on the remote box.

When to restart, by rule:

- **Time rule:** the floor version is weeks old and already on the downloads page. Make the edit
  **before** each node's `deploy -target`, and the deploy's drained restart picks it up, with no
  extra restart and no extra failover.
- **Harm rule:** the new clients are deployed last (gateways first, then clients). Raise
  **central's** floor only **after** `deploy-clients` has published them, then restart central.
  Raised earlier, it starts every affected user's 14-day window, warning them and offering an
  upgrade, while there is nothing to download. Before raising, check that central's
  `latest_version` is at least the new floor. The edges can take the edit before their own
  deploys, or at any later restart.

For a scheduled-off edge, edit it in its own hours, when it is up; do not start one just for this.
Its value is only advertised, so a few hours' lag costs nothing. The edit takes effect at its next
restart: its next deploy, or a restart you run then.

Check `min_version` from `/api/version` on each node you changed while it is up. A stopped edge
cannot answer afterwards.

Clients from v1.52.10 on warn from the first day of the grace period and offer the upgrade
(#2523). Older clients warn less, so for them the email carries most of the notice.

---

## 4. Signing Client Binaries

Before deploying client binaries or making releases, they must be signed.
- **Run Signing Script**:
  ```bash
  make ops-bin
  op run -- ./bin/lfr-tunnel-ops sign
  ```
  *Run `sign -dry-run` first if there is any doubt about the environment: it applies the same
  refusal policy and exits with the same codes, without signing or raising a prompt.*
  *(**CRITICAL**: You MUST use `op run --` so that 1Password prompts the user to extract the keys needed for Windows and Linux signing. And build first — never `go run ./cmd/lfr-tunnel-ops ...`.)*

  **An agent should run this itself — do not hand it back to the operator.** The 1Password
  prompt is a biometric dialog raised by the desktop app, not a terminal read on stdin, so it
  reaches the operator perfectly well from a tool call and they approve it there. Asking them
  to run the command by hand instead just adds a round trip. Verified 2026-08-26 signing
  v1.48.6: macOS codesign, Windows osslsigncode, both Linux GPG signatures and the minisign
  step all completed from an agent-invoked `op run --`.

  Two preconditions worth checking before you run it, rather than after:
  - `op whoami` failing with *"account is not signed in"* does **not** mean you are blocked.
    `op run` establishes the session through the same biometric prompt. Do not ask for
    `op signin` first.
  - The `LFT_*` / `MINISIGN_*` variables below must already be exported in the environment,
    holding `op://` references — `op run` substitutes references it finds, it does not invent
    them. `env | grep -E '^(LFT_|MINISIGN)'` confirms it. If they are absent, `sign` does not
    fail: it **skips** each platform in turn and still writes `checksums.txt`, which would
    publish unsigned binaries that look signed. That is the one outcome to avoid here.

  **Run it in the FOREGROUND, and never treat a prompt error as a blocker** (learned signing
  v1.48.27, 2026-09-11). The biometric dialog has to be raised from an attached process, and the
  operator needs a realistic window to reach it. Two failure strings and what each one means:

  | What `op run` printed | What it actually means | What to do |
  | --- | --- | --- |
  | `error initializing client: response: promptError` | the command was **backgrounded**, so the prompt could not be raised | re-run it in the foreground |
  | `error initializing client: authorization timeout` | the prompt **did** reach the operator and simply was not approved in time | re-run it and say the prompt is coming; allow several minutes |

  Neither is a reason to hand the task back. **When the operator has asked for a release or a
  deploy, that includes this step** -- run it, tell them the prompt is about to appear, and give
  it a long timeout rather than stopping to ask permission you already have. Saying "blocked on
  your biometric" after a timeout wastes a round trip on something the operator expected to
  approve all along.

  A failed `sign` is safe to retry: it establishes the 1Password session before touching
  anything, so `dist/` is byte-identical afterwards. Verify that rather than assuming it --
  record the signature files' hashes first, and confirm they are unchanged after a failure and
  changed after a success.

### Verifying a signature -- and the one result that looks like failure and is not

**Since #1906 `sign` fails closed**: a step that is neither configured nor explicitly skipped is
refused before anything is signed, and the exit code says which kind of problem it was --
restoring the contract `scripts/sign-client-binaries.sh` had before #612 replaced it:

| exit | meaning |
| --- | --- |
| 0 | everything asked for was signed |
| 1 | general setup error (stale `dist/`, bad flag) |
| 2 | a required tool is not on PATH |
| 3 | a step was neither configured nor explicitly skipped |
| 4 | a signing command was attempted and failed |
| 5 | checksums or the minisign signature could not be produced |

To sign a subset deliberately, say so: `LFT_MACOS_IDENTITY=skip`, `LFT_SIGN_KEY=skip`,
`LFT_SKIP_GPG=true`, `LFT_SKIP_MINISIGN=true`. Anything else missing is now an error, not a
silent skip.

**Check the configuration before spending the biometric prompt:**

```bash
./bin/lfr-tunnel-ops sign -dry-run     # reports the plan, signs nothing, exits with the code above
```

On a failed run `checksums.txt` is deliberately left untouched, so a half-signed `dist/` cannot
be published with a matching checksum file -- `deploy-clients` will refuse it.

Verify each artefact anyway. The exit code now means something, but a signature over the wrong
bytes still exits 0, and this is the last point before publishing:

```bash
codesign --verify --verbose=1 dist/lfr-tunnel-darwin-{arm64,amd64}   # "valid on disk"
gpg --verify dist/lfr-tunnel-linux-amd64.asc dist/lfr-tunnel-linux-amd64
osslsigncode verify dist/lfr-tunnel-windows-amd64.exe
```

**`osslsigncode verify` reports `Signature verification: failed` / `Failed` on a correctly signed
binary, and that is expected.** The project's Windows certificate is self-signed
(`CN=Lfr-Tunnel Windows Code Signing`), so chain validation against `/etc/ssl/cert.pem` can never
succeed -- the sole error is `Verify error: self-signed certificate`. What proves the signature is
good is the pair of digests it prints:

```
Current message digest    : 2E6F61FD...
Calculated message digest : 2E6F61FD...   <-- equal means the signature covers these exact bytes
```

So read the digests and the signer CN, not the final verdict. Reading the verdict alone would
send someone re-signing a binary that was never broken. `Timestamp is not available` is likewise
normal -- no TSA is used.

Two more worth knowing: macOS reports `TeamIdentifier=not set`, which is correct for this
identity, and the Linux GPG signature must come back as
`Good signature from "Liferay Tunnel Developer <developer@lfr-demo.se>"` on key
`E8E407B5D8F557B3F0749EE676219C6F0B96C87B` -- the shared project key, not anyone's personal one.
Finally, confirm `checksums.txt` describes the bytes actually in `dist/`, since it is rewritten
last and is what the portal serves.
  - **Environment Variables** (used to bypass interactive prompts):
    - `LFT_MACOS_IDENTITY`: macOS codesigning identity (e.g. from `security find-identity`).
    - `LFT_SIGN_P12` / `LFT_SIGN_KEY` / `LFT_SIGN_CRT`: Credentials for Windows code signing (can refer to 1Password reference `op://...` or local path).
    - `LFT_SIGN_PASS`: Password for Windows signing.
    - `LFT_GPG_KEY`: GPG Key ID for Linux signing.
    - `LFT_GPG_PASS`: GPG passphrase (falls back to `LFT_SIGN_PASS` if unset; set to `none`/`skip` for no passphrase).
    - `LFT_GPG_SECRET`: GPG private key material or path, for importing the signing key.
    - `LFT_SKIP_GPG`: Set to `true` to skip GPG Linux signatures.

---

## 5. Deploying to the VPS

### Before any gateway deploy: check the AWS session, and refresh it yourself if it is dead

Every `deploy -target …` in this repo goes through the power hook, which needs live AWS
credentials **before** it reaches AWS at all. The SSO session expires, and an expired one is the
single most likely reason a deploy stops -- so check it first rather than discovering it on the
first target:

```bash
AWS_PROFILE=lfr-tunnel aws sts get-caller-identity    # expect account 499290259678
```

If it fails with `Token has expired and refresh failed`, **run the login yourself** -- do not hand
it back and do not report being blocked:

```bash
aws sso login --profile lfr-tunnel
```

It prints a verification URL and opens a browser; the operator completes the SSO approval there,
exactly as they approve the 1Password prompt in §4. Tell them the browser is opening, give it a
long timeout, and carry on with the deploy when `get-caller-identity` answers. **This is the only
thing a release or deploy needs to prompt for.** Everything else in §§1-5 runs unattended:
if the session is already live, say nothing and continue as normal.

`AWS_PROFILE=lfr-tunnel` is still required on every such command -- the default profile is empty.
Note `deploy-clients` is the exception that will *not* warn you: it is pure `scp`/`ssh` to central
and succeeds with no AWS credentials at all, so a clients-first deploy can look completely healthy
right up to the first gateway.


Deployments require SSH access to the VPS -- see §0 for how the target (user/host/key) is resolved. Build `bin/lfr-tunnel-ops` first (see §2) — never `go run ./cmd/lfr-tunnel-ops ...`.

### Scheduled edges: why a node is down, and what a deploy does about it

**All four edges power off overnight. Central never does.** So an edge answering nothing is the
normal state for a third of the day, and reading it as an outage is the mistake to avoid --
v1.48.26's notes call this out as "probe, do not infer", in reverse.

Read from AWS on 2026-09-11, not copied from anywhere:

| Edge | Region | Up | Down | Timezone |
| --- | --- | --- | --- | --- |
| `in` | ap-south-1 | 08:00 | 00:00 | Asia/Kolkata |
| `sa` | sa-east-1 | 08:00 | 00:00 | America/Sao_Paulo |
| `us` | us-east-2 | 08:00 | 00:00 | America/New_York |
| `apac` | ap-northeast-1 | 08:00 | 00:00 | Asia/Tokyo |
| `central` | eu-west-1 | -- | -- | **no schedule, never off** |

Each edge runs 08:00-00:00 in **its own local time**, so which ones are down depends on the hour
you look. At 08:04 UTC on 2026-09-11: `in` was 13:34 local and up, `apac` 17:04 and up, `sa` 05:04
and stopped, `us` 04:04 and stopped -- which is exactly what probing found. Note the earlier
framing of this as "edge-us/edge-apac's deliberately-wrong midnight-8am schedule, kept as a live
test case for #885" no longer distinguishes anything: **all four carry the same window.**

These are EventBridge Scheduler schedules, one pair per edge, in the group
`lfr-tunnel-edge-nodes` in each edge's own region -- not cron on the box, and not in this repo.
To read them (note `--group-name` is required; without it `get-schedule` reports
`ResourceNotFoundException` and it looks like the schedule is missing):

```bash
aws scheduler list-schedules --region <region> --query 'Schedules[].[Name,GroupName,State]' --output text
aws scheduler get-schedule --region <region> --group-name lfr-tunnel-edge-nodes --name edge-<x>-start
```

**Confirming a silent node is scheduled-off rather than broken**, in order of directness:

```bash
aws ec2 describe-instances --region <region> --instance-ids <id> \
  --query 'Reservations[0].Instances[0].State.Name' --output text     # "stopped" settles it
curl -s https://tunnel.lfr-demo.se/api/version | python3 -m json.tool | grep -A6 regions_unavailable
```

Central lists a stopped edge under `regions_unavailable`, so central's own view corroborates it.

#### What `deploy -target <scheduled-edge>` does, and the one part worth knowing

Nothing extra is required -- every target in `lfr-tunnel-ops.yaml` already carries `power_hook`
and `aws_region`, so a single `deploy -target sa` handles the whole cycle:

1. reads the instance's power state through the hook (**this is the step that needs live AWS
   credentials** -- see the section above);
2. if stopped, starts it and waits for SSH;
3. uploads the binary and assets, enables maintenance mode, then **drains**: announces a 45s
   window and waits up to 90s for tunnels to move to another gateway;
4. restarts `lfr-tunneld` and clears the announcement;
5. verifies `https://<edge>.lfr-demo.se` serves the new version before declaring success;
6. **restores the instance to its previous state** -- so a box that was stopped is stopped again,
   and one that was already running is left running. It restores on failure too, not just success.

Measured on v1.48.27 (2026-09-11): `sa` went `stopped` -> started -> `[drain] Drained; no tunnels
left attached` -> `Verified: https://sa.lfr-demo.se is serving v1.48.27` -> `is stopping`, and
`describe-instances` confirmed `stopped` afterwards. Budget several minutes per scheduled edge
against seconds for a live one -- almost all of it is instance start and SSH wait.

**So verify a scheduled edge from the deploy's own output, not by probing it afterwards.** By the
time the command returns the box is off again and `/api/version` will not answer. That is a
success, not a regression -- the `Verified:` line inside the run is the evidence, and it is the
only chance to see it.

### Deploying Client Binaries
Copies the multi-platform binaries from `dist/` and `checksums.txt` to the VPS static downloads directory (`/var/www/lfr-tunnel/static/downloads`).
```bash
./bin/lfr-tunnel-ops deploy-clients -target central
```

### Deploying Gateway Changes
Cross-compiles the Linux `lfr-tunneld` binary and deploys it along with static assets to the VPS, restarting the systemd service. One node per invocation -- see §0 for the fleet loop and why there is no script for it.
```bash
AWS_PROFILE=lfr-tunnel ./bin/lfr-tunnel-ops deploy -target central
```
The cross-compile goes through `RunGoCommand`, which appends `GOTMPDIR` -- so this is the
EDR-safe path, not something to avoid. Never a bare `go build` to produce the Linux binary
yourself.

*Note: the edges do not serve the portal. Every portal path on an edge 301-redirects to the
apex, which central serves -- verified against production on 2026-09-01: `/portal/`,
`/portalv2/` (V2's base until #2528 moved it to `/portal`) and `/static/dashboard.js` all return 301 to `https://lfr-demo.se/...` on
in/apac, while central returns 200. So a portal-only release (`dashboard.*`, `ui/`,
`static/`, and nothing in `*.go` but `version.go`) does not functionally require an edge
deploy at all.*

*We deploy them anyway, deliberately: a uniform `server_version` across the fleet is worth
more than the saved restarts, and "which box is on what" is not a question anyone should
have to ask mid-incident. Just know what it costs -- each edge deploy restarts the service,
drops the control channel and triggers a client failover, and for a scheduled-off edge it
also starts and stops the instance. To see whether a release touches anything an edge can
actually run:*

```bash
git diff --name-only <last-tag>..<new-tag> -- '*.go'
```

*Empty, or only `pkg/config/version.go`, means the edges are getting the change purely for
version alignment.*
*Note: `deploy` never touches nginx config -- see "Reconciling Nginx Config" below for that.*

*Note (#1050): pass `-aws-region <region>` (or set `AWS_REGION`/`central.aws_region`) if the
target might be a stopped EC2 instance -- e.g. edge-us/edge-apac's deliberately-wrong
midnight-8am shutdown schedule kept as a live test case for #885. When set, `deploy` starts
the instance first if it's stopped, waits for SSH, deploys, then stops it back afterward
(whether the deploy succeeds or fails). Requires the `aws` CLI to be authenticated already --
`deploy` doesn't handle AWS credentials itself. Leave unset for central (never scheduled off)
or any target you know is already running.*

### Reconciling Server Config (session policy)

`deploy` uploads the binary and static assets and **never touches
`/etc/lfr-tunneld/server-config.yaml`**. Provisioning uploads a config the operator built by
hand, so a setting reached a box only on initial provision or by someone SSHing in -- the same
gap `reconcile-nginx` exists to close for nginx (#997), and why `portal_session_duration` went
24h -> 8h by hand on 2026-09-02 with nothing able to notice if it later drifted (#1681).

```bash
./bin/lfr-tunnel-ops reconcile-server-config -target central -dry-run   # report drift, write nothing
./bin/lfr-tunnel-ops reconcile-server-config -target central            # apply
```

The desired values live in `lfr-tunnel-ops.yaml` under `session:`, **inside the target entry**
for a multi-target file. At the top level of a multi-target file they are silently ignored and
the command reports "no session: block declared" -- which reads like nothing needed doing.

Only `portal_session_duration` and `portal_session_max_lifetime` are read or written. Every other
key in that file, including the SMTP credentials and token hashes, is left untouched and
unexamined -- the same secrecy rule `check-config` follows.

It backs the file up, restarts the gateway, and **restores the backup if the gateway does not
come back healthy**. There is no offline validator for this file, so the gateway is the test:
"active" alone is not enough, because a crash-looping unit reports active, so it also waits for
`/api/version` to answer.

A policy where the cap is shorter than the idle timeout is refused before anything is written --
it would make the idle setting unreachable, which is almost always a typo.

### Reconciling Nginx Config
`deploy` only ever uploads the `lfr-tunneld` binary and static assets -- a fix to the nginx config template (e.g. the #979 ACME-fallback location block) only ever reached a box on its *initial* provision, never on a normal `deploy` (#997). Use `reconcile-nginx` to regenerate a node's nginx config and push it to an already-provisioned box -- central **or** an edge, selected with `-role` (#1442). Safe to re-run repeatedly: it backs up the existing config, swaps in the new one, runs `nginx -t`, and only reloads if that passes -- otherwise it restores the backup and reloads that instead, so a bad reconcile can't leave the box without a working config. `scripts/common/setup-central-vps.sh` **and** `scripts/common/setup-edge-vps.sh` generate their nginx config the same way, via `lfr-tunnel-ops render-nginx-config` -- provisioning and reconciling share exactly one template for both roles and cannot drift apart again (#1026, #1442). The edge script used to carry its own copy, which is how the live edges ended up still emitting the pre-#1360 appending `X-Forwarded-For` (#1441) and running an apex vhost with no source in this repo at all (#1443).
```bash
./bin/lfr-tunnel-ops reconcile-nginx
```
`-domains`/`-port` can be passed as flags to override `lfr-tunnel-ops.yaml`'s `nginx:` section for a one-off run; otherwise they're required there. `-port` must match the live `server-config.yaml`'s `http_bind_addr` port.

**Central's config now carries a `real_ip` block too** (#1767), derived from `-dns-spec` and
naming every edge plus loopback. Nothing about the command changes -- but merging that change
ships nothing on its own, because nginx config is not re-rendered by a restart or by `deploy`.
Run `reconcile-nginx` once per box for it to take effect, and `check-config -target central` to
confirm it did.

**`-domains` takes APEX domains, not hostnames, and the list must be complete.** Each entry
generates two server blocks -- `<entry>` and `*.<entry>` -- and reads its certificate from
`/etc/letsencrypt/live/<entry>/`. Liferay's central is therefore
`-domains lfr-demo.se,lfr-demo.online`, **not** `tunnel.lfr-demo.se`: the wildcard certificates
are issued for the apex names, and `tunnel.` is served by the `*.lfr-demo.se` block.

Two ways to get this wrong. **Both are now caught before anything is written** (#1442) --
previously only the first was, and only by accident:

- **A hostname instead of an apex** is rejected outright: a first label that names a service
  (`tunnel`, `portal`, `www`, `api`, `status`, `mail`) fails validation with the apex it should
  have been. It never reaches the box.
- **An incomplete list** is caught by a pre-flight comparison against what the box is serving
  today. reconcile reads the files it is about to replace, and refuses if the new config would
  stop serving any `server_name` the old one served, naming each one. nginx cannot warn about
  this -- a config that no longer mentions a name is perfectly valid, so it applies cleanly and
  silently -- which is why the check has to live here. Override with `-allow-vhost-removal` only
  when dropping them is deliberate.

  This is not hypothetical twice over. On 2026-08-26 a run with `-domains tunnel.lfr-demo.se`
  was attempted on central and only a missing certificate stopped it taking `lfr-demo.online`
  offline. And the first honest render of an **edge** config was refused by this guard because
  the live edges still carry vhosts for their pre-rename `aws-edge-*` hostnames, which no
  `-domains` list anybody would think to write includes.

Reading the live config first is still the right habit, and now shows you what the guard will
compare against:

```bash
ssh <target> 'sudo grep -E "server_name|ssl_certificate " /etc/nginx/sites-available/lfr-tunnel'
```

### Reconciling an edge

An edge is the same command with `-role edge`, which changes both the shape and the file it
writes -- an edge's config lives at `sites-available/lfr-tunneld` enabled as
`sites-enabled/default`, so central's paths would add a second config rather than replace the
live one. That mismatch is why this could not target an edge at all before #1442.

```bash
./bin/lfr-tunnel-ops reconcile-nginx -target sa -role edge \
  -domains sa.lfr-demo.se \
  -apex-domains lfr-demo.se,lfr-demo.online \
  -redirect-domain lfr-demo.se -port 8090
```

Three things differ from central, and they are the whole reason an edge needs its own role:

- **`-domains` vs `-apex-domains`.** `-domains` is what this node OWNS, and gets the full three
  blocks. `-apex-domains` is served **wildcard-only** because the control plane owns the apex:
  the edge answers `*.lfr-demo.se` so a visitor URL can be served edge-direct, without claiming
  `lfr-demo.se` itself. Putting a shared domain in `-domains` would have every edge claim the
  control plane's own hostname -- and nginx treats a duplicate `server_name` as a *warning*, so
  it would pass `nginx -t` and silently steal traffic.
- **Every edge certificate comes from central.** On an edge, `-domains` AND `-apex-domains` both
  read `/etc/lfr-tunneld/certs/<d>/`, where `lfr-install-certs.sh` puts the bundle pushed from
  central (#1302). That is the edge default for `-cert-root` since #2438; central still reads
  certbot's `/etc/letsencrypt/live/<d>/`. Central holds the only DNS-write credential (edges have
  no IAM role), so **a certbot lineage on an edge is issued once and never renews**. That is how
  all four edges' own certificates expired on 2026-11-02, still set to a Cloudflare plugin for
  zones that no longer existed, while the pushed wildcards beside them stayed current.

  So an edge's own hostname certificate is issued **on central** and pushed with the rest:

  ```bash
  # on central, once per edge; central's certbot timer renews it from then on
  sudo certbot certonly --dns-route53 --cert-name <e>.lfr-demo.se -d <e>.lfr-demo.se -d '*.<e>.lfr-demo.se'
  sudo /etc/letsencrypt/renewal-hooks/deploy/50-lfr-distribute-certs   # push now; it starts sleeping edges
  ```

  Run `setup-certsync-edge.sh` on a new edge too, or nginx will fail to start on a missing
  certificate.
- **`-trusted-proxy` is the control plane's EXACT address** -- a bare IP, a `/32` or a `/128`.
  A wider prefix is refused unless it lies entirely inside non-routable space (RFC1918, CGNAT,
  link-local, loopback, IPv6 ULA), because `set_real_ip_from` lets anything inside the range
  forge a visitor address (#1792). Without it, a request the
  control plane FORWARDS to this edge is attributed to central rather than to the visitor: the
  per-tunnel IP whitelist, the rate limiter's auto-ban and every audit entry name the control
  plane (#1450). It renders nginx's real_ip directives, which recover the visitor's address from
  the forwarded header *before* the proxy_set_header lines run, so the gateway needs no change.
  Not spoofable — real_ip only rewrites when the immediate peer is the trusted address, so a
  visitor arriving edge-direct is untouched. Omit it and the config is exactly as it was.
  `check-config` (§6a) warns when an edge does not trust the control plane, or trusts an address
  that no longer resolves to it, and reports an **error** when any live entry is over-wide.

  **Central takes no `-trusted-proxy` and never did -- but it does now get a `real_ip` block**
  (#1767). It has no control plane above it to name, so the flag is still refused; what it needs
  is the *edge* addresses, and those come from `-dns-spec` with no flag to pass. Edges cross-proxy
  to central routinely -- an edge falls back to the control plane for any served domain it holds
  no pushed route for -- and without the block central attributes those visitors to the forwarding
  edge, then destroys the visitor's address for every hop after it. The template used to say
  "nothing forwards to central"; that was false.
- **`-redirect-domain` is required.** An edge's own apex has no portal to serve, so browser
  traffic arriving there is redirected to the control plane. Only `/api/` and `/tunnel` are
  served locally on that hostname.

The rendered config replaces the hand-written `lfr-apex-wildcards.conf` found on the live edges,
so reconcile stands that file down in the same operation (renamed, and restored by the rollback
path if the new config does not hold). Leaving it would duplicate the apex server blocks, which
nginx accepts with only a warning.

`render-nginx-config` writes to stdout and touches nothing, so this is free.

**A release that changes the nginx template needs this step, and `deploy` will not tell you.**
`deploy` only ships the binary and static assets. After deploying a release, check whether the
template moved -- `git diff <previous-tag>..<tag> -- pkg/ops/nginx.go` -- and reconcile every box
if it did. v1.48.6 changed `X-Forwarded-For` from `$proxy_add_x_forwarded_for` to `$remote_addr`
and that change reached no gateway until reconcile was run separately.

---

## 6. Maintenance and Recovery Operations

Manage Nginx maintenance mode or perform safe database backups/restores on the VPS.

- **Enable Maintenance Mode** (serves static Liferay-themed maintenance page):
  ```bash
  ./bin/lfr-tunnel-ops maintenance enable
  ```
- **Disable Maintenance Mode**:
  ```bash
  ./bin/lfr-tunnel-ops maintenance disable
  ```
- **Safe Restore Backup** (run directly on the VPS as root — this is not part of `lfr-tunnel-ops` and takes no SSH identity flag; it automatically enables maintenance mode, restores the DB, and disables maintenance):
  ```bash
  sudo ./scripts/common/restore-with-maintenance.sh [backup_file]
  ```

### Who gets warned before a central restart

Anything that wraps work in a maintenance window — `deploy`, `restore-with-maintenance.sh` — goes
through `scripts/common/drain-and-wait.sh`, which warns **both** affected populations. They are
different sets of people and neither implies the other:

| population | how they hear | what it costs them |
| --- | --- | --- |
| attached tunnels | the drain announcement, on the tunnel-status heartbeat they already send (#1238) | nothing, if they move in time — a client dropped without warning was down 24m36s (#1246) |
| portal users | the portal banner, raised only when somebody is actually logged in (#1454) | failed in-flight requests and the maintenance page; **nobody is signed out**, sessions are persisted (#1304) |

A browser never sends the tunnel heartbeat, so a restart judged on attached tunnels alone is
blind to the portal — on 2026-08-27 central had zero tunnels attached and one active portal
session at the moment of a restart.

Check both before deciding a restart is free, straight from the box:

```bash
curl -s http://127.0.0.1:<http_bind_addr port>/api/local/drain
# {"draining":false,"local_leases":0,"portal_sessions":1}
```

Neither figure refuses a restart. They exist so the cost is a decision rather than a surprise.

---

## 6b. Rendering central's edge_nodes registry

An edge's `url` should never be typed. `scripts/liferay/dns/lfr-demo-production.yaml` is the
authoritative record of which edges exist and where (#941), so it is derived from there:

```bash
./bin/lfr-tunnel-ops render-edge-nodes            # reads gitignored edge_nodes.txt
```

Prints the `edge_nodes:` block for central's `server-config.yaml`. Tokens from
`edge_nodes.txt` (format in `edge_nodes.txt.example`) are hashed with SHA-256 locally and the
plaintext is never printed, logged or uploaded — which is what that example file has always
promised, and what nothing implemented until #1452.

Three things worth knowing:

- **A url in the file is checked, not trusted.** The third field is optional; when present it
  must match what the spec derives, and a mismatch is an error. Hand-typed addresses are how
  three of four nodes came to name retired `aws-edge-*` hosts that resolve, via the zone
  wildcard, to central itself — so central advertised its own address as three regions for
  weeks (#1449).
- **A token may be given as `sha256:<64 hex>`** instead of plaintext. Central stores only
  hashes, so the plaintext for a hand-registered node may exist nowhere — without this the
  *current* deployment could never be rendered from the repo, only future ones.
- **The output contains token hashes.** It is for placing on the control plane. Do not commit
  it, and do not paste it into an issue or a PR.

Node ids normalise the way the gateway already does when advertising regions: a leading `aws-`
or `edge-` is stripped to find the DNS label, so `edge-us` and the `us` A record are the same
place.

After placing it, verify with `check-config` below — same spec, so the two agree by
construction.

---

## 6c. Validating a config BEFORE restarting

Editing `server-config.yaml` and restarting used to be a bet that the file parsed. If it did not,
`LoadServerConfig` failed at startup and **the control plane did not come back** — the failure
landed at the worst possible moment, during the restart it was supposed to survive.

```bash
sudo /usr/local/bin/lfr-tunneld -check-config -config /etc/lfr-tunneld/server-config.yaml
```

Loads the config, prints what the gateway *would* run with, and exits — without starting the
gateway or touching the database. Exit 0 means it would start; exit 1 prints `INVALID:` and the
parse error. Run it after every edit to that file and before every restart.

It also warns about shapes that parse cleanly and are still wrong: an edge with no `url` (nothing
can be routed to it), an edge with no `token_hash` (it can never authenticate), and `edge_nodes`
on a node whose `db_path` is empty (a control-plane config sitting on an edge).

**It reports presence, never values.** That file holds edge token hashes, SMTP credentials and
webhook URLs, and an operator pastes this output into tickets — so a token shows as `set`, never
as itself. Same rule as `lfr-tunnel-ops check-config` (§6a), which is the complementary check:
this one validates the file, that one compares a *live* node against the committed DNS spec and
checks ownership and mode.

*Availability: `-check-config` ships with the gateway binary, so it is only present on a node
that has been deployed since #1455. On an older node the flag is unknown and the binary starts
normally — check `lfr-tunneld -check-config -config /dev/null` reports a flag error rather than
silently booting.*

---

## 6a. Checking a Live Config Against This Repo

Registering an edge is a **manual** step -- `docs/server/edge_setup_guide.md` says outright there
is no automated tool, and step 2 is "SSH to the control plane and add an entry to its
`server-config.yaml`'s `edge_nodes` list by hand". Nothing validated those entries, which is how
three of four `url` values came to name retired `aws-edge-*` hosts that resolve, through the zone
wildcard, to **central itself** -- so central advertised its own address as three separate
regions for weeks (#1449).

```bash
./bin/lfr-tunnel-ops check-config -target central
```

Read-only: it reads the live config over SSH and never writes it. Exits non-zero on any
error-severity finding, so it can gate a deploy.

What it checks, all against data already committed here:

- **`edge_nodes[].url` against `scripts/liferay/dns/lfr-demo-production.yaml`**, the authoritative
  edge record (#941). Two distinct failures: a host the spec does not declare at all, and a host
  the spec declares as the *control plane*. Note a plain "does it resolve?" check would have
  passed #1449 happily -- those names resolved fine, just to the wrong machine.
- **Ownership and mode**, with the expected owner read from `resources/server/lfr-tunneld.service`
  rather than hardcoded. `root:root` with mode 600 *looks* right and locks the service user out
  entirely, crash-looping on the **next** restart -- so the mistake surfaces long after it was
  made. The guide flags this as easy to get wrong; this is what catches it.
- **Unknown top-level keys**, since yaml.v3 ignores them silently -- a typo'd setting is inert
  while appearing to be applied. Reported as a warning, not an error, because a key may simply be
  newer or older than the binary mid-upgrade.
- **The live nginx `set_real_ip_from` set**, on **either role** (#1450, #1750, #1757, #1767). It
  reads the config that is actually serving, because a restart does not re-render that file and
  nothing else surfaces a stale trusted set. An edge is expected to trust the control plane,
  loopback and its peer edges; central is expected to trust every edge in the DNS spec, plus
  loopback, and has no control-plane entry to check. Every entry is also checked for WIDTH
  (#1792): an entry naming more than one host in routable space is an error, since the render-side
  refusal cannot see a box that was already provisioned with one. Central used to be skipped entirely, which
  meant the one box with no `real_ip` block was also the one box drift could not report on.

**It never prints a secret.** That file holds token hashes, SMTP credentials and webhook URLs, so
findings are reported by KEY and any value whose key matches
`token|secret|password|key|hash|credential|smtp|api|webhook|slack|teams|email` is redacted to a
length. A test asserts none of a fixture's fake secrets appear in the output. Keep that property
if you extend this: the schema is public (`pkg/config` is MIT), the values are not.

Worth knowing: `-remote-config` can point at a backup, which is how the check was verified --
run against central's own pre-#1449 backup it flags all three drifted URLs and the `root:root`
ownership that a `sudo cp` backup inherits.

---

## 6d. Changing where clients are installed (`install_dir`)

Clients follow the `client_platforms.<platform>.install_dir` their gateway publishes on
`/api/version` (#2552). That makes an EDR path change a config change, and it also means a wrong
value moves clients **outside** the exclusion. Each gateway has its own config, and a client asks
the gateway it is configured for, which may be an edge.

### The check

```bash
./bin/lfr-tunnel-ops check-install-dir
```

Read-only. It asks central and every edge in the DNS spec for `/api/version` and compares what
each serves per platform. A platform a gateway does not list counts as the default, because that
is what its clients and installers use. It fails if:

- two gateways disagree, or
- a value is not covered by a rule under the per-platform **Alerts** headings in
  [`docs/infosec.md` §3](../../../docs/infosec.md#3-standard-execution-paths--edr-exclusions).
  Matching is case-sensitive, and `*` matches one folder.

| Exit | Meaning |
| --- | --- |
| 0 | every gateway answered, they agree, every path is covered |
| 1 | a disagreement or an uncovered path: **stop** |
| 2 | nothing wrong was seen, but a gateway could not be asked: **not verified** |

**Unknown is not agreement.** The edges power off overnight (§5), so a run outside their hours
exits 2 and names them. Start them, or run it in their hours, before calling the change verified.
`-gateways url,url` asks a given list instead of the DNS spec's.

### The runbook

Do these in order. **Do not reorder them.** Every reordering leaves some clients on a path that
is not excluded, or deletes the rule for a path that clients still run from.

1. **InfoSec adds the rule for the new path** (the binary, as an Alerts exclusion; the
   `~/.ldm/bin` link is retired and has no rule, #2579), and confirms it is applied. Until then, nothing else changes.
2. **Update §3** of `docs/infosec.md` with the new rule, keeping the old one, and merge. The check
   reads §3 from your checkout, so it can only pass once the new rule is there.
3. **Set the same `install_dir` on every gateway**: central and each edge, in its
   `/etc/lfr-tunneld/server-config.yaml`. Validate each file with `lfr-tunneld -check-config` (§6c),
   then restart it.
4. **Run `check-install-dir` until it exits 0.** Exit 2 is not a pass.
5. **Clients move.** New installs use the new path straight away. **Existing installs move only
   when they upgrade to a different version.** `--upgrade` stops at "already running the latest
   version" before it reads `install_dir`. So publish a client release after step 4, then raise
   `min_client_version` to it. **Some clients still do not move:**
   - a platform whose `recommended` is `brew`, `scoop` or `cmd` (the upgrade only prints that
     command);
   - an upgrade made while the gateway's `/api/version` was failing (it falls back to GitHub and
     upgrades in place);
   - a machine with an install-dir override variable set (it keeps its own path);
   - a client that never upgrades. Past the floor's grace period it is refused, not moved.
6. **InfoSec removes the old rule last.** Nothing reports where a client runs from, so "no client
   is left on the old path" cannot be measured. Wait until the `min_client_version` grace period
   has passed, and accept that a client in the list above loses its exclusion and has to
   reinstall. Then remove the old rule from §3.

A move does several things (#2553):
- removes the retired LDM link an earlier install made (#2579);
- re-registers the autostart entries the user has;
- relaunches stopped processes from the new binary;
- updates `LDM_LFR_TUNNEL_BIN` and the Windows user PATH;
- removes the old binary last.

If any of those fails, the client **keeps the old binary** and says so. Whatever still names it
works from the old, excluded path, which is one more reason the old rule is removed last (step 6).
Nothing retries a kept binary: the user has to fix the warning and delete it by hand.

**On Windows the old binary is always left behind.** It is the running upgrader, and Windows won't
delete it, so the user is told to.

---

## 7. VPS Diagnostics

Run remote diagnostic checks on the VPS (system uptime/load, systemd service status, Nginx config test, UFW firewall rules, Let's Encrypt certificate status, and recent `lfr-tunneld` error logs):
```bash
./bin/lfr-tunnel-ops diagnose
```


---

## 8. Exercising failover and failback against a live node

Failover and failback are proven by the edge E2E on every PR, and a **planned** move was captured
from production for the first time on 2026-09-19 (a client log showing `gateway_shutdown_warning`
-> `planned_move_started` -> `failover`, `lease_lost: False`).

**Completed failbacks happen in production routinely.** This section used to say the opposite --
"production only ever produces declines" -- and it was out of date by the time anyone checked
(#2369). Central's audit log held 43 `tunnel.start` registrations with region source `failback`
between 2026-09-20 and 2026-10-12: from the night v1.48.40 shipped the `failback` vocabulary
(#2087), across clients v1.48.40-v1.48.51, landing on `edge-us` (34), `edge-apac` (7) and
`control` (2). A cross-region cycle had already completed on 2026-09-21, but its v1.48.38 client
predated the vocabulary and reported `region source probe`, which is how the claim survived.

**Read 43 as an upper bound, not a count of cycles.** The tag is set by two paths, and it is
sticky:

- the failback prober (`cmd/lfr-tunnel/main.go:865`) logs the client event `failback`; the
  node-set watcher returning a `-prefer-region` client to its region (`main.go:920`) tags the
  registration `failback` too but logs `node_set_move` -- so the audit token is broader than the
  `failback` event in the table below;
- the source is a package global sent on every registration (`pkg/client/client.go:614`) and
  never cleared, so a later watcher move to some *other* region repeats `failback`.

A repeat can only follow a `failback` with no other source in between. Keyed by user and
subdomain, 41 of the 43 followed a different source -- fresh failbacks, from 5 users -- and 2 could
be repeats; 3 were launched with `-prefer-region` and may be the `node_set_move` path.

To answer the question rather than trust this paragraph, ask central -- read-only:

```bash
ssh -i ~/.ssh/lfr-tunnel-central-eu-west-1.pem ubuntu@tunnel.lfr-demo.se \
  "sudo sqlite3 -readonly /etc/lfr-tunneld/lfr-tunnel.db \"SELECT COUNT(*), MIN(created_at), MAX(created_at) FROM admin_audit_log WHERE action='tunnel.start' AND details LIKE '%region source failback]%'\""
```

Use the audit log, **not** `client_region_source`, for anything before 2026-10-13. Until v1.52.3
that table missed every registration relayed through an edge (#2368, fixed by #2371), and until
#2372 it kept only the last source per user per day -- so it held one failback against the audit
log's 43, and those historical rows stay lossy. From the release carrying #2372 it records every
route per user per day on both paths, but it still counts people per day rather than events, so
the audit log remains the place to count cycles.

So the deliberate run below is for watching one cycle closely -- the timers, the events, the tray --
not for proving failback works at all. This is how to drive it.

### The flag that makes it possible: `-prefer-region`, not `-pin`

The three routing modes are not interchangeable, and only one of them can be tested this way:

| flag | behaviour |
| --- | --- |
| *(nothing)* | latency probe picks the closest reachable region; fails over and back |
| `-bootstrap <url>` | fetch the roster from there WITHOUT pinning; still probes, fails over (#1694) |
| `-pin <url>` | **PINS** -- no region selection, **no failover**. Useless for this test (#1691) |
| `-prefer-region <name>` | **targets that region**, falls back to a probe if it is unavailable at startup (#1690), and returns to it when it reappears -- with **no latency threshold**, because a named region is a stated choice rather than a latency question (#1937) |

These were renamed in #2061 -- they used to be `-gateway`, `-server` and `-region`, names that
described where the value came from rather than what it did to routing. The old spellings still
work and print a deprecation warning, so a copy-pasted older command will run; write the new ones.

`-prefer-region` is the one to use. `chooseReelectionTarget` captures the *requested* region before
resolution specifically so it can tell "the user asked for apac" from "a probe chose apac" -- which
is what lets it move back.

### Choose a node nobody is on, and one the probe would not pick anyway

From the UK, `apac` or `in`: far enough that a latency probe will never elect them, so the move
away and back is unambiguous. Check what is awake first -- **all four edges are off 00:00-08:00 in
their own timezone**, and an edge answering nothing is the normal state for a third of the day:

```bash
for e in us apac sa in; do
  printf "%-5s %s\n" "$e" "$(curl -s -o /dev/null -w '%{http_code}' --max-time 8 https://$e.lfr-demo.se/api/version)"
done
```

### Turn the timers down, or the test takes an hour

Three cooldowns govern the cycle. All three are `cooldownFromEnv` **test overrides**, deliberately
not documented as user configuration -- do not put them in a config file or suggest them to users:

| variable | default | what it delays |
| --- | --- | --- |
| `LFT_REGION_FAILOVER_COOLDOWN` | **90s** | failback after a failover |
| `LFT_REELECTION_MIN_INTERVAL` | **10 min** | floor between topology-driven moves |
| `LFT_PLANNED_SHUTDOWN_COOLDOWN` | **1 hour** | failback after a *planned* move |

The last one is not theoretical: the 2026-09-19 production capture declined failback at `03:55:35` and
did not retry until `04:55:25` -- an hour to the second.

### The run

```bash
export LFT_REGION_FAILOVER_COOLDOWN=15s
export LFT_REELECTION_MIN_INTERVAL=30s
export LFT_PLANNED_SHUTDOWN_COOLDOWN=60s
lfr-tunnel -prefer-region apac
```

**The third export is the one this section used to omit, and omitting it makes a working
failback look broken.** How you stop the node decides which cooldown applies:

| how the node stops | path taken | cooldown before failback |
| --- | --- | --- |
| `systemctl stop`, or an AWS stop that lets it shut down cleanly | the gateway announces the shutdown -- a **planned** move | `LFT_PLANNED_SHUTDOWN_COOLDOWN`, **1 hour** by default |
| the instance is killed, or the network drops | the client notices the gateway is gone -- an **unplanned** failover | `LFT_REGION_FAILOVER_COOLDOWN`, 90s by default |

Stopping a node politely is the natural thing to do, so the hour is the case you will hit
first. The 2026-09-19 production capture is exactly that: failback declined at `03:55:35`
and was not retried until `04:55:25` -- an hour to the second, with nothing wrong.

Watch two things at once. The console shows the human story; the session log is the evidence:

```bash
tail -f ~/.lfr-tunnel/logs/error-$(hostname -s).log
```

Then, in another shell -- **find the instance rather than hardcoding an id, they change**:

```bash
export AWS_PROFILE=lfr-tunnel     # the default profile is empty; a missing session reports as
                                  # "no instances found", not as an auth error
ID=$(aws ec2 describe-instances --region ap-northeast-1       --filters "Name=instance-state-name,Values=stopped,running"       --query "Reservations[].Instances[?contains(Tags[?Key=='Name']|[0].Value,'apac')].InstanceId"       --output text | head -1)

aws ec2 stop-instances  --region ap-northeast-1 --instance-ids "$ID"   # expect FAILOVER
# wait for the client to move, then:
aws ec2 start-instances --region ap-northeast-1 --instance-ids "$ID"   # expect FAILBACK
```

### What proves it, and what does not

Polling the public URL proves nothing -- an edge cross-proxies to the lease holder, so it answers
200 while the client is still elsewhere. The **events** are the evidence:

| event | means |
| --- | --- |
| `failover` with `from`/`to` and `lease_lost: False` | an orderly move, not a recovery from a dropped lease |
| `failback_declined` `reason: cooldown` | the timer, working -- not a failure |
| `failback_declined` `reason: unreachable` | the node is genuinely still down |
| `failback` | the prober moved the client back -- seen in production since v1.48.40 (see the query above) |
| `node_set_move` | the roster changed and the client moved; with `-prefer-region`, this is how a return to the requested region can show up instead of `failback` |
| `node_set_changed` | the roster fingerprint moved (#1937) |

### Testing the tray in the same run

`lfr-tunnel -gui` puts the same session in the menu bar, so one run can cover both. Note what that
does and does not prove: the tray reads the same engine, so it will show the region change, but
**the settings-server fix (#2055) is only in a released build once #2057 ships**. A locally built
binary is not a substitute -- the S1 exclusion is path-based (`*/liferay/lfr-tunnel/lfr-tunnel*`),
and putting an unsigned build there to test it defeats the point of the exclusion. Test the tray
fix after the release that carries it, not before.


<!-- markdownlint-disable MD049 -->
---
*Last Updated: 2026-12-24* | *Last Reviewed: 2026-12-24*
