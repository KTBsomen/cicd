# CICD

[![GitHub Release](https://img.shields.io/github/v/release/KTBsomen/cicd?color=ffb7c5&style=flat-square)](https://github.com/KTBsomen/cicd/releases)
[![License](https://img.shields.io/github/license/KTBsomen/cicd?color=67e8f9&style=flat-square)](https://github.com/KTBsomen/cicd/blob/main/LICENSE)
[![Documentation](https://img.shields.io/badge/docs-live-ffb7c5?style=flat-square)](https://cicd.rf.gd)

A lightweight self-hosted deployment orchestrator for VPS and bare-metal servers.

Push to GitHub. CICD automatically pulls, builds, and deploys your applications using your own shell scripts.

No Kubernetes. No YAML pipelines. No Docker required.

---

## Why CICD instead of custom SSH scripts?

Most developers deploying to a VPS currently manage deployments using manual SSH steps or custom cron scripts:

```bash
ssh user@server "cd /var/www/app && git pull && npm install && pm2 restart app"
```

While this works initially, custom SSH deployment scripts quickly break down as your server grows:
* They offer no visual state or active log streaming.
* SSH keys with excessive privileges are often exposed.
* A single failed step (like a broken dependency compilation) can crash your live server with no option for automated rollbacks.

CICD automates this exact workflow safely. It does not replace your existing deployment scripts, it wraps them in a lightweight runtime that triggers automatically on git push, handles unprivileged execution switches, and logs everything to a real-time console.

---

## Core Advantages

* **Direct Host OS Execution**: Your applications run natively on the host server. Node.js, PM2, Python virtualenv, Go, and PHP run directly on bare metal with zero container network bridging overhead, virtual disk latency, or virtualization RAM tax.
* **Isolated Linux Users**: Security is managed through native operating system privileges. Each project is assigned its own unprivileged system user. All deployment scripts execute under this user, ensuring code never gains root access to your core infrastructure.
* **Minimal Runtime Requirements**: Written in Go, CICD compiles down to a single static binary. It runs as a systemd service, consumes less than 15 MB of RAM under load, and only requires standard system packages (curl, git, and systemd) to operate.

---

## Architectural Flow

```
[ Developer Workspace ] 
        │
        ▼ (git push)
[ GitHub / GitLab Repository ] ── (Signature-Validated Webhook) ──┐
                                                                  ▼
                                                   [ CICD Webhook Listener ]
                                                   (Default Port: 9641)
                                                                  │
                                                                  ▼
                                                   [ Unprivileged Task Runner ]
                                                   (Linux privilege switch)
                                                                  │
                                           ┌──────────────────────┴──────────────────────┐
                                           ▼                                             ▼
                                 [ .cicd/install.sh ]                           [ .cicd/run.sh ]
                              (Runs only on dependency changes)              (Runs on every commit)
                                           │                                             │
                                           ▼                                             ▼
                               [ Native Host Runtimes ]                        [ Production App Service ]
                               (Node, Python, Go, PHP, etc.)                 (PM2, Systemd, tmux, etc.)
```

---

## Interface Mockups

### Web Dashboard Overview

![CICD Command Center Dashboard](docs/assets/hero.png)

*The real-time Server-Sent Events metrics dashboard showing active server resources, live task pipelines, and project control dials.*

### Setup Console

![CICD Dashboard Setup](docs/assets/setup.png)

*The initial terminal bootstrap showing configuration ports, webhook keys, and administrative login URLs.*

### Real-Time Dashboard Mockup (SSE Streamed Telemetry)

The orchestrator includes a unified visual interface streaming real-time statistics directly from your server:

```
┌────────────────────────────────────────────────────────────────────────┐
│  CICD Fleet Commander                                 [ Uptime: 9d 4h ]│
├────────────────────────────────────────────────────────────────────────┤
│                                                                        │
│  [ CPU Usage ]               [ Memory Usage ]           [ Active Ports ]│
│  ████░░░░░░░░  28.4%         ████████░░░░  61.2%        9641, 3000, 8080│
│                                                                        │
├────────────────────────────────────────────────────────────────────────┤
│  Active Services                                                       │
├────────────────────────────────────────────────────────────────────────┤
│  ● node-app     [Port 3000]   Active    commit: 9f8a3c2   Uptime: 2d   │
│  ● python-api   [Port 8080]   Active    commit: 2b4c1d8   Uptime: 5d   │
│  ● static-spa   [Static SPA]  Active    commit: c7a9e5b   Uptime: 9d   │
│                                                                        │
├────────────────────────────────────────────────────────────────────────┤
│  Live Deployment Console (nodejs-app)                                  │
├────────────────────────────────────────────────────────────────────────┤
│  [14:10:02] Fetching updates from branch: main                         │
│  [14:10:03] Detected change in package.json, executing install.sh...   │
│  [14:10:05] npm install completed successfully.                        │
│  [14:10:06] Executing run.sh: pm2 trigger reload                       │
│  [14:10:07] Health Check Passed: HTTP 200 on port 3000                 │
│  [14:10:07] Status: SUCCESS. Deployment Completed.                     │
└────────────────────────────────────────────────────────────────────────┘
```

---

## Quick Start Setup

### 1. Download and Install
Run the universal installation script on your server:

```bash
curl -fsSL https://github.com/KTBsomen/cicd/releases/latest/download/install.sh | sh
```

### 2. Start the Daemon
Boot the continuous orchestrator service:

```bash
sudo ./cicd
```

Copy the unique authorization setup token printed in the console stdout to log in to the dashboard at `http://your-server-ip:9641/dashboard`.

---

## Project Configuration

To configure a project, register it visually through the dashboard or pass your parameters directly via CLI flags on daemon startup:

```bash
sudo ./cicd \
  --repo-url https://github.com/your-username/your-app \
  --branch main \
  --webhook 9641 \
  --webhook-secret your-hmac-secret \
  --admin-email admin@your-domain.com \
  --notify-url https://hooks.slack.com/services/your-slack-endpoint
```

### Private Repository Access (PAT)
For private git repositories (and private GitHub Releases), generate a fine-grained token under your [GitHub Personal Access Token Settings](https://github.com/settings/personal-access-tokens). Specify read-only permissions for the **Contents** category under Repository permissions, and enter this token as your git password during project registration.

### Secure Webhooks Setup
Register a webhook under your repository settings page:
* **Payload URL**: `http://YOUR-SERVER-PUBLIC-IP:9641/` (ensure the trailing slash is included)
* **Content Type**: `application/json`
* **Secret**: The HMAC secret key configured during project setup.
* **Events**:
  * For **Source Repos**: select **Just the push event**.
  * For **Release Binary Repos**: select **Pushes** and **Releases** (or call `POST /webhook/deploy` with `{ "repo_url": "..." }` signed with `X-Hub-Signature-256`).

---

## Pre-Built Release Binaries (Zero Git Bloat)

Keep compiled binaries out of `.git` history while still keeping `.cicd/`, `templates/`, `static/`, and configs in Git:

1. Enable **Release Binary** mode in the Dashboard (or pass `--deploy-mode release` / `--release-asset` / `--binary-path`).
2. Leave **Release Asset** blank for automatic selection (filename OS/arch matching + ELF header `Range` probe for arbitrary filenames), use `{{os}}-{{arch}}`, click **Fetch Assets** in the Dashboard, or commit `.cicd/asset`.
3. In `.cicd/run.sh`, launch using `"$CICD_BINARY_PATH"`:
```bash
#!/bin/bash
"$CICD_BINARY_PATH" > server.log 2>&1 &
echo $! > "$CICD_PID_FILE"
```
4. Upload binaries via GitHub Web UI, `gh release create v1.0.1 ./dist/*`, or GitHub Actions. If you overwrite an existing `latest` tag in place, trigger a deploy via Dashboard or an HMAC-signed `POST`:
```bash
BODY='{"repo_url":"https://github.com/your-username/your-app"}'
SIG="sha256=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$WEBHOOK_SECRET" -hex | awk '{print $2}')"
curl -X POST "http://YOUR-SERVER-IP:9641/webhook/deploy" \
  -H "Content-Type: application/json" \
  -H "X-Hub-Signature-256: $SIG" \
  -d "$BODY"
```
*(Optional: add `-H "X-CICD-Timestamp: $(date +%s)"` for ±60s replay protection.)*

---

## Monorepo Subdirectory Support

If one repo holds multiple apps (e.g. `flutter/` and `server/`):
* Set **Monorepo Subdir** to `server` (or `--subdir server`) and optionally **Shared Paths** to `shared,proto` (`--shared-paths shared,proto`).
* CICD uses Git cone-mode sparse checkout (`git sparse-checkout set --cone`), syncing root files + `server/` + `shared/` while excluding `flutter/` from disk.
* `push` webhooks that only touch `flutter/` are automatically skipped; pushes touching `server/`, `shared/`, or root workspace files deploy normally.
* Place `.cicd/run.sh` inside `server/.cicd/run.sh` (or fallback at root `.cicd/run.sh`). `run.sh` runs with working directory `codebase/server/`.

---

## Self-Updating CICD

Update the orchestrator binary from GitHub Releases and restart systemd in one command:
```bash
sudo cicd update
```
Or check and update directly from **Infrastructure Control** in the web dashboard.

---

## Script Architecture (.cicd Folder)

Add a `.cicd` folder to your project root (or `<subdir>/.cicd` for monorepos) containing up to three execution hooks:

### install.sh
This script is cached automatically by the runner and only runs when its file content changes (e.g. dependency upgrades). Used to fetch runtime libraries:
```bash
#!/bin/bash
# Install required modules
npm install --production
```

### run.sh
Runs on every deployment to compile assets (or run pre-built `$CICD_BINARY_PATH`) and start your native service:
```bash
#!/bin/bash
# Compile and trigger native execution
npm run build
pm2 restart "$CICD_SERVICE_NAME" || pm2 start dist/main.js --name "$CICD_SERVICE_NAME"
pm2 pid "$CICD_SERVICE_NAME" > "$CICD_PID_FILE"
```

### health.sh
Runs after a 15-second stabilization delay (and every 30 seconds for Tier 4 external daemons). If it exits non-zero, CICD automatically rolls back both the Git commit and matching release binary:
```bash
#!/bin/bash
# Ping the app port
curl -f http://localhost:3000/health || exit 1
```

---

## Common Gotchas
* **Putting `npm run build` in `install.sh`:** `install.sh` is hash-cached and skipped if unmodified—put builds in `run.sh`.
* **Overwriting `latest` tag in GitHub UI:** Editing assets on an already-published release does not fire `release.published`. Use a new tag (`gh release create v1.0.2 ...`) or trigger `POST /webhook/deploy` with `{ "repo_url": "..." }`.
* **Creating a release before CI uploads binaries:** Use Draft → Upload → Publish in CI, or send the signed `POST /webhook/deploy` after upload completes.
* **Multiple same-arch binaries in one release:** If a release has both `api` and `worker` for `linux/amd64`, ELF auto-detection refuses to guess—pick the exact asset in the Dashboard or `.cicd/asset`.

---

## Documentation Index

The complete user documentation is hosted at [https://cicd.rf.gd](https://cicd.rf.gd) (and in [`docs/`](docs/docs.html)):

* [Quick Start Guide](docs/quickstart.html): Network port setup, webhooks, release binaries, monorepos, and daemon checks.
* [The .cicd Folder Guide](docs/cicd-folder.html): Templates, pre-built binary hooks, environment variables, and common mistakes.
* [Architecture Deep Dive](docs/architecture.html): Privilege sandboxing, release caching, sparse checkout, and fleet sync.
* [CLI Reference](docs/cli-reference.html): Daemon signals, `cicd update`, and all configuration flags.
* [Troubleshooting Hub](docs/troubleshooting.html): Resolving webhooks, ELF detection, permissions, WSL, and systemd issues.

---

## License

This project is licensed under the MIT License: see the [LICENSE](LICENSE) file for details.