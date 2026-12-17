# ZFS Manager Add-on for Vigil

Visual ZFS pool, dataset, and snapshot management for homelab servers running Proxmox, Debian, Ubuntu, or any bare-metal Linux host with ZFS. Replaces the ZFS management panel you lost when you migrated away from TrueNAS.

[![Release](https://img.shields.io/badge/Release-v2.0.0-8b5cf6)](https://github.com/pineappledr/vigil-addons/releases)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![Platform](https://img.shields.io/badge/Platform-linux%2Famd64%20%7C%20linux%2Farm64-lightgrey)](https://github.com/pineappledr/vigil-addons)

---

## Table of Contents

1. [Architecture](#architecture)
2. [Dashboard](#dashboard)
3. [Deployment](#deployment)
4. [Configuration Reference](#configuration-reference)
5. [API Reference](#api-reference)
6. [Security Model](#security-model)

---

## Architecture

The add-on uses a **Hub/Agent model** consistent with all Vigil add-ons:

```
Vigil Server (:9080)
    │  POST /api/addons/connect   (registration + manifest)
    │  WS   /api/addons/ws        (telemetry upstream)
    │
ZFS Manager (:9500)              ← runs anywhere, no ZFS required
    │  REST (register, telemetry ingest, UI data)
    │
ZFS Agent (:9600)   ← one per ZFS host (Proxmox, Debian, Ubuntu, etc.)
    │
    └─ zpool / zfs CLI (host binaries, bind-mounted)
```

| Component | Responsibility |
|-----------|----------------|
| **Manager** | Agent registry, telemetry aggregation, upstream Vigil connection, UI data endpoints |
| **Agent** | Executes `zpool`/`zfs` commands, streams telemetry (pools, datasets, snapshots) |

The Manager has no ZFS dependency and can run in Docker alongside the Vigil server. Agents run on each ZFS host and mount host ZFS binaries via Docker volumes (or run as a native binary on bare metal).

### Agent Authentication (PSK)

Because agents will eventually execute destructive operations, every agent request to the manager requires a **Pre-Shared Key** in the `Authorization: Bearer <psk>` header.

- The Manager generates a cryptographically random 32-byte hex PSK on first boot and saves it to `/data/hub.psk`.
- The **deploy-wizard** in the Vigil UI auto-fills the PSK into the generated Docker Compose — you never copy it manually.
- Rotate with `POST /api/rotate-psk` (type `ROTATE` to confirm). All agents must be redeployed with the new PSK.

---

## Dashboard

| Page | Description |
|------|-------------|
| **Pools** | Pool health (ONLINE/DEGRADED/FAULTED), size, used/free, fragmentation %, dedup ratio, last scrub date, vdev topology. **Create Pool** wizard with section-based form (Identity, Data Vdev, Optional Vdevs, Defaults, Force/Advanced), live capacity preview, cross-field disk-picker (prevents selecting the same disk in two roles). **Import / Export / Destroy**, **Add Vdev** (pool expansion), **Edit Properties**. |
| **Datasets** | All ZFS filesystems — used, available, referenced, mountpoint, compression, record size, atime, sync. Create/edit/delete with preset templates (General, Media, VM, Database). Property editor grouped by category with plain-language tooltips. |
| **Snapshots** | All snapshots across all datasets — creation date, used space, referenced size. Sortable. Take / delete / rollback with type-the-name confirm. Retention dashboard per dataset. |
| **Devices** | Per-pool vdev topology with READ/WRITE/CKSUM counters. **Replace Disk** wizard (size-check warnings), **Offline / Online / Clear Errors**, **Identify** (ledctl blink — hidden when `ledctl` isn't installed). |
| **Scheduled Tasks** | Snapshot and scrub schedules with preset ("Every hour", "Daily at midnight") or custom cron. Retention policies ("Keep last 7 daily"). History of past runs with exit codes. |
| **Replication** | Local and remote `zfs send \| receive` tasks with incremental bookmarks. Remote flow includes connection test, SSH key management, bandwidth limit, optional remote retention. Create, schedule, run manually, view history. |
| **ARC / I/O** | ARC hit ratio, size, target, eviction rate; L2ARC when present. `zpool iostat` per-pool and per-vdev IOPS, bandwidth, latency. Historical charts. |
| **Logs** | Live log viewer with real-time streaming from each agent. Select an agent to view its log output. |
| **Agents** | Registered agents, online/offline status, last-seen timestamp, deploy-wizard to add new agents |

All data pages have an **agent selector** — pick which host to view. Tables aggregating rows from multiple hosts (e.g. drive inventory) route each row's actions to that row's `agent_id` automatically.

---

## Prerequisites

### Manager Requirements

The Manager is a lightweight coordinator — it has **no ZFS dependency** and can run on any host (including one without ZFS). Only needs:

- Docker (if using the container image), or any Linux amd64/arm64 host for the binary
- Network access to the Vigil Server and to Agent hosts

### Agent Host Requirements

Each host running a ZFS Agent **must** have ZFS installed and operational. The Agent does not bundle ZFS — it calls the host's `zpool` and `zfs` binaries directly.

#### Required

| Dependency | Provides | Used For |
|------------|----------|----------|
| **ZFS** (`zfsutils-linux` or equivalent) | `zpool`, `zfs` | All pool, dataset, snapshot, scrub, and replication operations |
| `/dev/zfs` device node | Kernel ZFS interface | Required for any `zpool`/`zfs` command to function |
| **Root/sudo access** | Privileged execution | ZFS operations require root. Docker containers must run with `privileged: true` |

Install ZFS on **Debian/Ubuntu/Proxmox**:

```bash
sudo apt install -y zfsutils-linux
```

Install ZFS on **Arch Linux** (via [archzfs](https://github.com/archzfs/archzfs)):

```bash
sudo pacman -S zfs-linux
```

Install ZFS on **Fedora/RHEL**:

```bash
sudo dnf install -y https://zfsonlinux.org/fedora/zfs-release-latest.noarch.rpm
sudo dnf install -y zfs
```

> **TrueNAS SCALE / Proxmox:** ZFS is pre-installed — no additional packages needed.

#### Optional

| Dependency | Provides | Used For |
|------------|----------|----------|
| **ledctl** (`ledmon` package) | `ledctl` | Drive bay LED identification (locate/fault blink). Gracefully skipped if not installed — the "Identify" button will not appear in the UI. |

```bash
# Debian/Ubuntu
sudo apt install -y ledmon

# Arch
sudo pacman -S ledmon
```

#### Docker Volume Mounts

When running the Agent in Docker, the host's ZFS binaries and libraries must be bind-mounted into the container:

| Mount | Purpose |
|-------|---------|
| `/dev:/dev` | **Required for `zpool create`** — exposes partition nodes the kernel creates on new disks |
| `/run/udev:/run/udev:ro` | Lets `zpool`/`blkid` resolve newly-created partitions without racing |
| `/sbin/zpool:/sbin/zpool:ro` | ZFS pool management binary |
| `/sbin/zfs:/sbin/zfs:ro` | ZFS dataset/snapshot binary |
| `/lib:/lib:ro` | Shared libraries required by `zpool`/`zfs` |
| `/lib64:/lib64:ro` | 64-bit shared libraries |
| `/usr/lib:/usr/lib:ro` | Additional shared libraries |

> Mounting full `/dev` replaces the older single `/dev/zfs:/dev/zfs` mount — the latter exposes only the kernel ZFS device node, which is sufficient for read operations on existing pools but **not** for pool creation (`zpool create` needs to see new partition nodes like `/dev/sdb1` immediately after writing the partition table).

> **Why `privileged: true`?** ZFS operations interact directly with kernel modules and block devices. Without privileged mode, `zpool` and `zfs` commands will fail with permission errors.

> **Alpine vs Debian image:** The default image (`latest`) is Alpine-based. If your host uses glibc-compiled ZFS (Proxmox, Ubuntu, Debian), use `latest-debian` to avoid dynamic linker errors when calling the mounted host binaries.

### Network Ports

| Port | Service | Direction |
|------|---------|-----------|
| 9080 | Vigil Server | Manager → Server |
| 9500 | ZFS Manager | Agent → Manager, Server → Manager |
| 9600 | ZFS Agent | Manager → Agent |

---

## Deployment

> **Quick start:** a ready-to-use [`docker-compose.yml`](docker-compose.yml) with both services is shipped alongside this README. Copy it, fill in `VIGIL_URL` / `VIGIL_TOKEN` / `VIGIL_SERVER_PUBKEY` and the agent's `VIGIL_ZFS_AGENT_HUB_PSK` + `VIGIL_ZFS_AGENT_ADVERTISE_ADDR`, then `docker compose up -d`. The walkthrough below explains what each step does.

### 1. Register in Vigil

Go to the Vigil dashboard → **Add-ons** → **New Add-on**. Copy the token.

### 2. Deploy the Manager

```yaml
services:
  vigil-zfs-manager:
    image: ghcr.io/pineappledr/vigil-addons-zfs-manager:latest
    container_name: vigil-zfs-manager
    restart: unless-stopped
    ports:
      - "9500:9500"
    environment:
      VIGIL_URL: http://vigil:9080
      VIGIL_TOKEN: your-addon-token-here
      VIGIL_SERVER_PUBKEY: your-server-public-key
      VIGIL_ZFS_MANAGER_DATA_REGISTRY_PATH: "/data/agents.json"
      TZ: ${TZ:-UTC}
    volumes:
      - zfs-manager-data:/data

volumes:
  zfs-manager-data:
```

On first start, the manager logs the PSK path:

```
{"level":"INFO","msg":"PSK ready","psk_path":"/data/hub.psk"}
```

### 3. Deploy Agents (via deploy-wizard)

In the Vigil dashboard, go to your ZFS Manager add-on → **Agents** tab → **Add ZFS Agent**. The wizard auto-fills the Manager URL and PSK. Fill in:

- **Agent ID** — a short name for the host (e.g. `nas-01`, `proxmox`)
- **Advertise Address** — URL the Manager can reach the agent at (e.g. `http://192.168.1.100:9600`)

#### Docker (Standard Linux / Alpine)

```yaml
services:
  vigil-zfs-agent:
    image: ghcr.io/pineappledr/vigil-addons-zfs-agent:latest
    container_name: vigil-zfs-agent
    restart: unless-stopped
    privileged: true
    ports:
      - "9600:9600"
    environment:
      VIGIL_ZFS_AGENT_HUB_URL: http://vigil-zfs-manager:9500
      VIGIL_ZFS_AGENT_HUB_PSK: <psk-from-wizard>
      VIGIL_ZFS_AGENT_ID: nas-01
      VIGIL_ZFS_AGENT_ADVERTISE_ADDR: http://192.168.1.100:9600
      VIGIL_ZFS_AGENT_LISTEN_PORT: "9600"
      TZ: America/New_York
    volumes:
      - zfs-agent-data:/data
      - /dev:/dev           # full /dev so zpool can read partition nodes it creates (/dev/sdb1 …)
      - /run/udev:/run/udev:ro   # lets zpool/blkid resolve newly-created partitions via udev
      - /sbin/zpool:/sbin/zpool:ro
      - /sbin/zfs:/sbin/zfs:ro
      - /lib:/lib:ro
      - /lib64:/lib64:ro
      - /usr/lib:/usr/lib:ro

volumes:
  zfs-agent-data:
```

> **Why `/dev:/dev` and `/run/udev`?** `zpool create` rewrites the partition table on each disk. The kernel creates new partition nodes (e.g. `/dev/sdb1`) that only appear inside the container if `/dev` is bind-mounted. Without `/run/udev`, `blkid` can't resolve them fast enough and you get `Error preparing/labeling disk: ENODEV (19)`.

#### Docker (Proxmox / Ubuntu / Debian — glibc hosts)

Use the Debian image to avoid linker errors when host ZFS libraries are compiled against glibc:

```yaml
    image: ghcr.io/pineappledr/vigil-addons-zfs-agent:latest-debian
```

Everything else is identical.

#### Bare Metal (systemd)

```bash
# Download the agent binary
curl -sL https://github.com/pineappledr/vigil-addons/releases/latest/download/zfs-agent-linux-amd64 \
  -o /usr/local/bin/zfs-agent
chmod +x /usr/local/bin/zfs-agent
```

```ini
# /etc/systemd/system/vigil-zfs-agent.service
[Unit]
Description=Vigil ZFS Agent
After=network.target zfs.target

[Service]
Type=simple
Environment=VIGIL_ZFS_AGENT_HUB_URL=http://manager-host:9500
Environment=VIGIL_ZFS_AGENT_HUB_PSK=your-psk-here
Environment=VIGIL_ZFS_AGENT_ID=nas-01
Environment=VIGIL_ZFS_AGENT_ADVERTISE_ADDR=http://192.168.1.100:9600
ExecStart=/usr/local/bin/zfs-agent
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
```

```bash
systemctl daemon-reload && systemctl enable --now vigil-zfs-agent
```

---

## Configuration Reference

### Manager

All values can be set via environment variables (prefix: `VIGIL_ZFS_MANAGER_`) or a `config.manager.yaml` file. Environment variables take precedence.

| Environment Variable | YAML Key | Default | Description |
|---|---|---|---|
| `VIGIL_ZFS_MANAGER_LISTEN_PORT` | `listen.port` | `9500` | HTTP port the manager listens on |
| `VIGIL_URL` | `vigil.server_url` | `http://vigil.local:9080` | Vigil server URL |
| `VIGIL_TOKEN` | `vigil.token` | — | Add-on registration token from Vigil UI |
| `VIGIL_ZFS_MANAGER_DATA_REGISTRY_PATH` | `data.registry_path` | `/data/agents.json` | Agent registry file path |
| `VIGIL_ZFS_MANAGER_LOGGING_LEVEL` | `logging.level` | `info` | Log level (`debug`, `info`, `warn`, `error`) |

### Agent

All values can be set via environment variables (prefix: `VIGIL_ZFS_AGENT_`) or a `config.agent.yaml` file. The agent starts with defaults if no config file is present.

| Environment Variable | YAML Key | Default | Description |
|---|---|---|---|
| `VIGIL_ZFS_AGENT_LISTEN_PORT` | `listen.port` | `9600` | HTTP port the agent listens on |
| `VIGIL_ZFS_AGENT_HUB_URL` | `hub.url` | `http://zfs-manager:9500` | Manager URL |
| `VIGIL_ZFS_AGENT_HUB_PSK` | `hub.psk` | — | Pre-shared key (from manager `/data/hub.psk`) |
| `VIGIL_ZFS_AGENT_ID` | `identity.agent_id` | hostname | Unique name shown in the UI |
| `VIGIL_ZFS_AGENT_ADVERTISE_ADDR` | `identity.advertise_addr` | — | URL the manager uses to reach this agent |
| `VIGIL_ZFS_AGENT_ZFS_ZPOOL_PATH` | `zfs.zpool_path` | auto-detect | Path to `zpool` binary |
| `VIGIL_ZFS_AGENT_ZFS_ZFS_PATH` | `zfs.zfs_path` | auto-detect | Path to `zfs` binary |
| `VIGIL_ZFS_AGENT_LOGGING_LEVEL` | `logging.level` | `info` | Log level |

See [config.manager.example.yaml](config.manager.example.yaml) and [config.agent.example.yaml](config.agent.example.yaml) for annotated examples.

---

## API Reference

### Manager Endpoints

All proxied write calls forward the body to the agent over PSK-authenticated HTTP.

"Vigil token" = `Authorization: Bearer <VIGIL_TOKEN>`, which the Vigil server sends on its add-on proxy and form actions. Every Manager endpoint except `/health` and the agent PSK routes requires it; a Manager without a token answers 401 on them.

| Method | Path | Auth | Description |
|--------|------|------|-------------|
| `GET` | `/health` | None | Health check |
| `GET` | `/api/deploy-info` | Vigil token | Returns `hub_url` + `hub_psk` for deploy-wizard |
| `POST` | `/api/agents/register` | PSK | Agent self-registration |
| `GET` | `/api/agents` | Vigil token | List all registered agents with status |
| `POST` | `/api/agents/{id}/alias` | Vigil token | Set a friendly alias (deprecated — alias is auto-derived) |
| `DELETE` | `/api/agents/{id}` | Vigil token | Remove an agent |
| `POST` | `/api/telemetry/ingest` | PSK | Receive telemetry from an agent |
| `GET` | `/api/telemetry/{agentID}` | Vigil token | Get cached telemetry for an agent |
| `GET` | `/api/pools` | Vigil token | Pool data for selected agent (`?agent_id=`) |
| `GET` | `/api/datasets` | Vigil token | Dataset data for selected agent (`?agent_id=`) |
| `GET` | `/api/snapshots` | Vigil token | Snapshot data for selected agent (`?agent_id=`) |
| `GET` | `/api/presets` | Vigil token | Dataset preset catalog (General / Media / VM / Database) |
| `GET` | `/api/arc` | Vigil token | ARC/L2ARC snapshot |
| `GET` | `/api/arc/metrics` | Vigil token | ARC historical metrics |
| `GET` | `/api/arc/recommendations` | Vigil token | Plain-language ARC tuning hints |
| `GET` | `/api/iostat` | Vigil token | `zpool iostat` snapshot |
| `GET` | `/api/iostat/rows` | Vigil token | Per-pool / per-vdev iostat rows |
| `GET` | `/api/disks` | Vigil token | Disk inventory (`?unused=true` for the "Add to Pool" discovery card) |
| `GET` | `/api/pool/importable` | Vigil token | Scan for importable pools (`zpool import`) |
| `GET` | `/api/pool/properties` | Vigil token | Pool property catalog |
| `GET` | `/api/dataset/properties` | Vigil token | Dataset property catalog |
| `GET` | `/api/properties/catalog` | Vigil token | Grouped property metadata with tooltips |
| `POST` | `/api/properties/preview-diff` | Vigil token | Compute the `zfs set` diff for a proposed property change |
| `POST` | `/api/preview` | Vigil token | Read-only preview for write endpoints (`?preview=1` forwarded to agent) |
| `POST` | `/api/pool/create` | Vigil token | Create a pool (`zpool create`) |
| `POST` | `/api/pool/import` | Vigil token | Import a pool (`zpool import`) |
| `POST` | `/api/pool/export` | Vigil token | Export a pool (`zpool export`) |
| `POST` | `/api/pool/add-vdev` | Vigil token | Expand pool with a new vdev (`zpool add`) |
| `POST` | `/api/pool/replace` | Vigil token | Replace a device (`zpool replace`) |
| `POST` | `/api/pool/clear` | Vigil token | Clear error counters (`zpool clear`) |
| `PUT` | `/api/pool/properties` | Vigil token | Update pool properties (`zpool set`) |
| `POST` | `/api/devices/offline` | Vigil token | Offline a device (`zpool offline`) |
| `POST` | `/api/devices/online` | Vigil token | Online a device (`zpool online`) |
| `POST` | `/api/devices/identify` | Vigil token | Blink drive-bay LED (`ledctl`) — 501 if unavailable |
| `POST` | `/api/datasets` | Vigil token | Create dataset (`zfs create`) |
| `PUT` | `/api/datasets` | Vigil token | Edit dataset properties (`zfs set`) |
| `DELETE` | `/api/datasets` | Vigil token | Destroy dataset (`zfs destroy`) |
| `POST` | `/api/snapshots` | Vigil token | Take snapshot (`zfs snapshot`) |
| `DELETE` | `/api/snapshots` | Vigil token | Destroy snapshot (`zfs destroy`) |
| `POST` | `/api/snapshots/rollback` | Vigil token | Rollback to snapshot (`zfs rollback`) |
| `POST` | `/api/scrub/start` | Vigil token | Start scrub (`zpool scrub`) |
| `POST` | `/api/scrub/pause` | Vigil token | Pause scrub (`zpool scrub -p`) |
| `POST` | `/api/scrub/cancel` | Vigil token | Cancel scrub (`zpool scrub -s`) |
| `GET` | `/api/tasks` | Vigil token | List scheduled snapshot/scrub tasks |
| `POST` | `/api/tasks` | Vigil token | Create a scheduled task |
| `PUT` | `/api/tasks/{id}` | Vigil token | Update a scheduled task |
| `DELETE` | `/api/tasks/{id}` | Vigil token | Delete a scheduled task |
| `GET` | `/api/tasks/{id}/history` | Vigil token | Task run history |
| `GET` | `/api/jobs` | Vigil token | Active background jobs |
| `GET` | `/api/retention` | Vigil token | Snapshot retention dashboard |
| `POST` | `/api/retention/cleanup` | Vigil token | Run bulk snapshot cleanup |
| `GET` | `/api/replication/tasks` | Vigil token | List replication tasks |
| `POST` | `/api/replication/tasks` | Vigil token | Create a replication task |
| `PUT` | `/api/replication/tasks/{id}` | Vigil token | Update a replication task |
| `DELETE` | `/api/replication/tasks/{id}` | Vigil token | Delete a replication task |
| `POST` | `/api/replication/tasks/{id}/run` | Vigil token | Manually trigger a replication run |
| `GET` | `/api/replication/tasks/{id}/history` | Vigil token | Replication task run history |
| `POST` | `/api/replication/test-connection` | Vigil token | Test SSH + `zfs receive` to a remote host |
| `GET` | `/api/replication/keys/{name}/public` | Vigil token | Fetch the SSH public key for a replication key pair |
| `POST` | `/api/replication/keys/{name}/rotate` | Vigil token | Rotate a replication SSH key pair |
| `POST` | `/api/rotate-psk` | Vigil token | Rotate the PSK (body: `{"confirm":"ROTATE"}`) |

### Agent Endpoints

The agent exposes the same write surface behind `Authorization: Bearer <psk>`. Every write endpoint also accepts `?preview=1` which returns `{command, warnings}` without executing — used by the UI's Command Preview.

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/health` | Health check |
| `GET` | `/api/telemetry` | Full telemetry snapshot |
| `GET` | `/api/pools`, `/api/datasets`, `/api/snapshots`, `/api/disks` | Inventory |
| `GET` | `/api/arc`, `/api/iostat` | Performance metrics |
| `POST` | `/api/pool/{create,import,export,add-vdev,replace,clear}` | Pool mutations |
| `PUT` | `/api/pool/properties` | Pool property updates |
| `POST` | `/api/devices/{offline,online,identify}` | Device controls |
| `POST`, `PUT`, `DELETE` | `/api/datasets` | Dataset CRUD |
| `POST`, `DELETE` | `/api/snapshots`, `POST /api/snapshots/rollback` | Snapshot CRUD + rollback |
| `POST` | `/api/scrub/{start,pause,cancel}` | Scrub control |
| `GET`, `POST`, `PUT`, `DELETE` | `/api/tasks` | Scheduled task CRUD |
| `GET`, `POST`, `PUT`, `DELETE` | `/api/replication/tasks` | Replication task CRUD |
| `POST` | `/api/replication/{test-connection,keys/{name}/rotate}` | Replication helpers |

---

## Security Model

| Layer | Mechanism |
|-------|-----------|
| **Vigil ↔ Manager** | Bearer token (`VIGIL_TOKEN`) over WebSocket |
| **Manager ↔ Agent** | Pre-shared key (PSK) via `Authorization: Bearer` header; a missing or wrong key gets 401. An agent without a PSK logs an error at startup and answers 401 on every `/api/*` route. The hub URL has a default, so an agent only runs open in explicit standalone mode: `hub: {url: ""}` in its YAML and no PSK. |
| **Vigil → Manager** | Every API route except `/health` and the agent PSK routes requires `Authorization: Bearer <VIGIL_TOKEN>`, which the Vigil server sends on its proxy and form actions. The Manager does not verify Ed25519 signatures (`VIGIL_SERVER_PUBKEY` is not used). |
| **PSK exposure** | PSK is redacted in all log output |
| **PSK compromise** | Rotate via `POST /api/rotate-psk`, redeploy agents with new PSK via deploy-wizard |
| **Agent image compatibility** | Use the `-debian` image on Proxmox/Ubuntu/Debian (glibc hosts) |

> **Important:** a Manager started without `VIGIL_TOKEN` answers 401 on **every** API route except `/health` and the agent PSK routes, reads included, so the whole UI stops working. It logs `no VIGIL token configured` at startup. Always deploy it with the token.

### Every UI action returns 401

401 from every UI action after regenerating or rotating the add-on token in Vigil: update `VIGIL_TOKEN` in the deployment (for example the CI variable that writes it) and redeploy the Manager.
