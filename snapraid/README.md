# SnapRAID Add-on for Vigil

Full lifecycle management of local SnapRAID arrays through the Vigil ecosystem. Replaces external automation scripts (`snapraid-runner`, `snapraid-aio-script`, cron wrappers) with a native Go scheduling engine, safety gates, and a manifest-driven UI.

## Architecture

The add-on uses a **two-tier Hub/Agent model** consistent with all Vigil add-ons:

```
Vigil Server (:9080)
    │  POST /api/addons/connect   (registration + manifest)
    │  WS   /api/addons/ws        (telemetry upstream)
    │
SnapRAID Hub (:9300)
    │  REST + WebSocket
    │
SnapRAID Agent (:9400)   ← one per NAS host
    │
    └─ snapraid binary
```

| Component | Responsibility |
|-----------|---------------|
| **Hub** | Agent registry, command routing, telemetry aggregation, upstream Vigil Server connection |
| **Agent** | SnapRAID CLI execution, native scheduling, safety gates, job history, real-time log streaming |

The Hub is lightweight and stateless aside from a JSON-persisted Agent registry. All heavy state (job history, config cache, telemetry queue) lives on the Agent in a local SQLite database.

### Vigil Server Connection

The Hub connects to the Vigil Server using the same two-phase pattern as all Vigil add-ons:

1. **Registration** — On startup, the Hub sends `POST /api/addons/connect` with its embedded manifest and the one-time registration token (generated in the Vigil UI "New Add-on" dialog). The server responds with an `addon_id`.
2. **Telemetry** — The Hub opens a persistent WebSocket to `/api/addons/ws?addon_id=N` and forwards aggregated Agent telemetry upstream. Heartbeats are sent every 30 seconds. The connection auto-reconnects with exponential backoff on failure.

If no `vigil.token` is configured, the Hub runs in standalone mode without upstream connectivity.

## Prerequisites

### Agent Host Requirements

Each host running a SnapRAID Agent must have:

1. **SnapRAID installed** — The Agent wraps the `snapraid` binary and reads its output; it is tested on 12.4 and 15.2 (13 and 14 are expected to work but untested). Install it via your package manager or from [snapraid.it](https://www.snapraid.it):
   ```bash
   # Debian/Ubuntu (Debian 13 ships 12.4)
   apt install snapraid

   # Latest release: upstream publishes a .deb for amd64 with every release
   curl -LO https://github.com/amadvance/snapraid/releases/download/v15.2/snapraid_15.2-1_amd64.deb
   sha256sum snapraid_15.2-1_amd64.deb   # compare with the digest shown on the release page
   sudo apt install ./snapraid_15.2-1_amd64.deb

   # Arch
   pacman -S snapraid

   # From source (any architecture; the .deb above is amd64 only)
   curl -LO https://github.com/amadvance/snapraid/releases/download/v15.2/snapraid-15.2.tar.gz
   tar xzf snapraid-15.2.tar.gz && cd snapraid-15.2
   ./configure && make && sudo make install
   ```
   The Docker image does not include snapraid: mount the host's binary (`/usr/bin/snapraid:/usr/bin/snapraid:ro`). It does include `smartctl`, which `snapraid smart` needs for the SMART gate; the container must be `privileged` with `/dev` mounted for it to read the disks.

2. **A valid `snapraid.conf`** — The Agent reads this file to discover content and parity file paths. It must be configured and working before deploying the Agent. Test with `snapraid status` first.

3. **Data and parity disks mounted** — All disks referenced in `snapraid.conf` must be mounted and accessible. When running in Docker, these must be bind-mounted into the Agent container.

4. **Docker (optional)** — Only required if using Docker container pause/stop features or deploying via docker-compose. The Agent itself can run as a standalone binary.

### Hub Requirements

The Hub has no special requirements beyond network connectivity. It can run on any host that can reach both the Vigil Server and the Agent(s).

### Network Ports

| Port | Service | Direction |
|------|---------|-----------|
| 9080 | Vigil Server | Hub → Server |
| 9300 | SnapRAID Hub | Agent → Hub, Server → Hub |
| 9400 | SnapRAID Agent | Hub → Agent |

## Deployment

### ⚠️ CRITICAL: Docker Volume Mounts for Content Files

**Never bind-mount a `.content` file directly into the container.** SnapRAID writes to a temporary `.content.tmp` file and then calls `rename()` to atomically swap it over the original. When you mount the file itself (e.g., `-v /var/snapraid.content:/var/snapraid.content`), the Linux kernel holds the inode open — `rename()` fails with `Device or resource busy (EBUSY)` and the sync aborts.

**The fix:** Mount the **parent directory** and configure `snapraid.conf` to point at the file inside it:

```yaml
# docker-compose.yml
volumes:
  - /var/snapraid:/var/snapraid          # ✅ mount the DIRECTORY
```

```conf
# snapraid.conf (on the host)
content /var/snapraid/snapraid.content
```

This gives the OS a proper directory entry to swap inodes during `rename()`.

> **Migrating an existing setup?** Move your content file into a directory, update `snapraid.conf`, and change your compose volume mount:
> ```bash
> mkdir -p /var/snapraid
> mv /var/snapraid.content /var/snapraid/snapraid.content
> # Edit /etc/snapraid.conf: change "content /var/snapraid.content"
> #   to "content /var/snapraid/snapraid.content"
> # Edit docker-compose.yml: change "- /var/snapraid.content:/var/snapraid.content"
> #   to "- /var/snapraid:/var/snapraid"
> docker compose down && docker compose up -d
> ```

### Docker Compose (Recommended)

#### Hub

The Hub **requires a YAML config file** — it will not start without one. Copy the example and fill in the two required fields before bringing the container up:

```bash
cp config.hub.example.yaml config.hub.yaml
```

Edit `config.hub.yaml`:

```yaml
vigil:
  server_url: "http://vigil-server:9080"      # your Vigil server
  token: "your-addon-token-here"              # from Vigil UI → Add-ons → Add Add-on
  server_pubkey: "your-server-public-key"     # shown in the same dialog
```

Then deploy the Hub:

```yaml
services:
  snapraid-hub:
    container_name: snapraid-hub
    image: ghcr.io/pineappledr/vigil-addons-snapraid-hub:latest
    restart: unless-stopped
    ports:
      - "9300:9300"
    command: ["-config", "/etc/snapraid-hub/config.hub.yaml"]
    environment:
      TZ: ${TZ:-UTC}
    volumes:
      - hub-data:/data
      - ./config.hub.yaml:/etc/snapraid-hub/config.hub.yaml:ro

volumes:
  hub-data:
```

> **Tip:** Environment variables (`VIGIL_URL`, `VIGIL_TOKEN`, `VIGIL_SERVER_PUBKEY`, `VIGIL_SNAPRAID_HUB_*`) override any field in the YAML — useful for keeping secrets out of the file — but the file itself must still exist at the mounted path. See [config.hub.example.yaml](config.hub.example.yaml) for every option.
>
> **Leave `VIGIL_SERVER_PUBKEY` / `vigil.server_pubkey` unset** unless your Vigil server signs commands. When it is set, `POST /api/command` requires an Ed25519 signature, and the Vigil server's form actions do not send one, so commands from the UI would be rejected.

#### Agent (via Deploy Wizard)

The easiest way to deploy an Agent is through the **Vigil UI → SnapRAID → Agents → Add SnapRAID Agent** deploy wizard. Fill in the Agent ID, Advertise Address, and SnapRAID config path, then click **Copy docker compose** to get a ready-to-use compose file:

```yaml
# snapraid-agent — docker-compose.yml (Standard Linux)
services:
  snapraid-agent:
    image: ghcr.io/pineappledr/vigil-addons-snapraid-agent:latest
    container_name: snapraid-agent
    restart: unless-stopped
    privileged: true
    ports:
      - "9400:9400"
    environment:
      VIGIL_SNAPRAID_AGENT_HUB_URL: http://snapraid-hub:9300
      VIGIL_SNAPRAID_AGENT_HUB_PSK: <auto-filled from Hub>
      VIGIL_SNAPRAID_AGENT_ID: snapraid-agent-nas01
      VIGIL_SNAPRAID_AGENT_ADVERTISE_ADDR: http://192.168.1.100:9400
      VIGIL_SNAPRAID_AGENT_LISTEN_PORT: 9400
      VIGIL_SNAPRAID_AGENT_SNAPRAID_CONFIG_PATH: /etc/snapraid.conf
      TZ: ${TZ:-UTC}
    volumes:
      - agent-data:/var/lib/vigil-snapraid-agent
      - /dev:/dev:ro
      - /etc/snapraid.conf:/etc/snapraid.conf:ro
      - /usr/bin/snapraid:/usr/bin/snapraid:ro   # the host's snapraid; the image has none
      # Content file directory — mount the DIRECTORY, not the file (see warning above):
      # - /var/snapraid:/var/snapraid
      # Parity disks — read-write (written by sync):
      # - /mnt/parity:/mnt/parity
      # Data disks — read-write (needed for touch/fix):
      # - /mnt/data1:/mnt/data1
      # - /mnt/data2:/mnt/data2
      # Docker socket — uncomment if using container pause/stop:
      # - /var/run/docker.sock:/var/run/docker.sock

volumes:
  agent-data:
```

The Agent **does not require a YAML config file** — all settings are provided via environment variables. The Hub URL and PSK are pre-filled by the deploy wizard from the Hub's `/api/deploy-info` endpoint.

> **Important:** Data, parity, and content file volumes must be mounted **read-write** (no `:ro` flag). SnapRAID needs write access to parity disks for `sync`, content files for `sync`/`scrub`, and data disks for `touch`/`fix`. Content files **must** be mounted as a directory, not as individual files (see the EBUSY warning above).

Uncomment and adjust the disk mount lines for your array layout, then:

```bash
docker compose pull
docker compose up -d
```

> **Important:** Set `VIGIL_SNAPRAID_AGENT_ID` to a meaningful name (e.g., `snapraid-nas01`). Without it, the Agent defaults to the Docker container hostname (a random hex ID), which is not useful in the Hub UI.

#### Agent Identity

| Variable | Purpose |
|----------|---------|
| `VIGIL_SNAPRAID_AGENT_ID` | Displayed as the agent name in the Registered Agents table. Defaults to OS hostname. |
| `VIGIL_SNAPRAID_AGENT_ADVERTISE_ADDR` | The URL the Hub uses to reach this agent for commands (e.g., `http://192.168.1.100:9400`). **Required for Docker deployments** — without it, the default uses the container hostname which isn't routable. |

### Standalone Binaries

Retrieve the binaries from the GitHub Releases page for your architecture:

```bash
# Hub
chmod +x snapraid-hub-linux-amd64
./snapraid-hub-linux-amd64 -config config.hub.yaml

# Agent
chmod +x snapraid-agent-linux-amd64
./snapraid-agent-linux-amd64 -config config.agent.yaml -db /var/lib/vigil-snapraid-agent/agent.db
```

## Configuration

### When do you need YAML config files?

**Hub:** Always requires a YAML file — it needs at minimum the Vigil server URL and registration token, which cannot be auto-discovered.

**Agent:** Optional. The Agent can start with zero config files using only environment variables and built-in defaults. The YAML file is useful when you want to commit your configuration to source control or prefer not to use long environment variable lists.

### config.hub.yaml

Copy the example and edit the two required fields:

```bash
cp config.hub.example.yaml config.hub.yaml
```

```yaml
vigil:
  server_url: "http://192.168.1.10:9080"   # your Vigil server address
  token: "your-registration-token"          # generated in Vigil UI → Add Add-on
```

Mount it into the Hub container:

```yaml
services:
  snapraid-hub:
    image: ghcr.io/pineappledr/vigil-addons-snapraid-hub:latest
    command: ["-config", "/etc/snapraid-hub/config.hub.yaml"]
    volumes:
      - hub-data:/data
      - ./config.hub.yaml:/etc/snapraid-hub/config.hub.yaml:ro
```

The Hub generates its agent PSK automatically on first boot and saves it to `/data/hub.psk` — you do not need to configure this manually.

### config.agent.yaml

Copy the example and edit the hub connection section:

```bash
cp config.agent.example.yaml config.agent.yaml
```

```yaml
hub:
  url: "http://192.168.1.10:9300"   # Hub address
  psk: "your-hub-psk"               # from: docker exec snapraid-hub cat /data/hub.psk

snapraid:
  config_path: "/etc/snapraid.conf"
```

Mount it into the Agent container and remove the corresponding environment variables — the YAML takes over:

```yaml
services:
  snapraid-agent:
    image: ghcr.io/pineappledr/vigil-addons-snapraid-agent:latest
    command: ["-config", "/etc/snapraid-agent/config.agent.yaml"]
    volumes:
      - ./config.agent.yaml:/etc/snapraid-agent/config.agent.yaml:ro
      # ... disk mounts
```

> **Note:** You can mix both approaches. Any value set via environment variable overrides the YAML. Any value changed from the Vigil UI overrides both.

See the example files for full documentation of every available option.

### Environment Variable Overrides

All configuration values can be overridden via environment variables. The Agent can run **without a YAML config file** — if the file is missing, it starts with defaults and applies environment overrides.

| Prefix | Binary |
|--------|--------|
| `VIGIL_SNAPRAID_HUB_` | Hub |
| `VIGIL_SNAPRAID_AGENT_` | Agent |

The Vigil connection uses the **uniform** `VIGIL_URL` and `VIGIL_TOKEN` environment variables (shared across all Vigil add-ons). These override the YAML `vigil.server_url` and `vigil.token` fields respectively.

#### Hub Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `VIGIL_SNAPRAID_HUB_LISTEN_PORT` | `9300` | Port the Hub listens on |
| `VIGIL_URL` | `http://vigil.local:9080` | Vigil server URL |
| `VIGIL_TOKEN` | — | Add-on registration token from Vigil UI |
| `VIGIL_SERVER_PUBKEY` | — | Base64-encoded Ed25519 public key for command signature verification |
| `VIGIL_SNAPRAID_HUB_DATA_REGISTRY_PATH` | `/data/agents.json` | Agent registry file path |
| `VIGIL_SNAPRAID_HUB_LOGGING_LEVEL` | `info` | Log level (debug, info, warn, error) |

#### Agent Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `VIGIL_SNAPRAID_AGENT_ID` | *(hostname)* | Human-readable agent identifier shown in the Hub UI |
| `VIGIL_SNAPRAID_AGENT_ADVERTISE_ADDR` | `http://<hostname>:<port>` | URL where the Hub can reach this agent. Set to host LAN IP for Docker. |
| `VIGIL_SNAPRAID_AGENT_LISTEN_PORT` | `9400` | Port the agent listens on |
| `VIGIL_SNAPRAID_AGENT_HUB_URL` | `http://snapraid-hub:9300` | Hub URL for registration and telemetry |
| `VIGIL_SNAPRAID_AGENT_HUB_PSK` | — | Pre-shared key for authenticating with the Hub (auto-generated by Hub on first boot, shown in deploy wizard) |
| `VIGIL_SNAPRAID_AGENT_SNAPRAID_CONFIG_PATH` | `/etc/snapraid.conf` | Path to snapraid.conf |
| `VIGIL_SNAPRAID_AGENT_SNAPRAID_BINARY_PATH` | — | Path to snapraid binary (auto-detected if on PATH) |
| `VIGIL_SNAPRAID_AGENT_SCHEDULER_MAINTENANCE_CRON` | `0 2 * * *` | Maintenance schedule |
| `VIGIL_SNAPRAID_AGENT_SCHEDULER_SCRUB_CRON` | `0 6 1 * *` | Scrub schedule |
| `VIGIL_SNAPRAID_AGENT_SCHEDULER_SMART_CRON` | `0 */6 * * *` | SMART check schedule |
| `VIGIL_SNAPRAID_AGENT_THRESHOLDS_MAX_DELETED` | `250` | Deletion threshold |
| `VIGIL_SNAPRAID_AGENT_THRESHOLDS_MAX_UPDATED` | `3000` | Update threshold (-1 = disabled) |
| `VIGIL_SNAPRAID_AGENT_SCRUB_PLAN` | `8` | Scrub plan (bad, new, full, or percentage) |
| `VIGIL_SNAPRAID_AGENT_SCRUB_OLDER_THAN_DAYS` | `10` | Min age for scrub blocks |
| `VIGIL_SNAPRAID_AGENT_SCRUB_AUTO_FIX_BAD_BLOCKS` | `true` | Auto-fix bad blocks |
| `VIGIL_SNAPRAID_AGENT_SYNC_PRE_HASH` | `true` | Enable pre-hash |
| `VIGIL_SNAPRAID_AGENT_HOOKS_PRE_SYNC` | — | Pre-sync hook command |
| `VIGIL_SNAPRAID_AGENT_HOOKS_POST_SYNC` | — | Post-sync hook command |
| `VIGIL_SNAPRAID_AGENT_DOCKER_PAUSE_CONTAINERS` | — | Comma-separated containers to pause during sync |
| `VIGIL_SNAPRAID_AGENT_DOCKER_STOP_CONTAINERS` | — | Comma-separated containers to stop during sync |
| `VIGIL_SNAPRAID_AGENT_TIMEOUTS_TOUCH` | `5` | Timeout in minutes for touch command |
| `VIGIL_SNAPRAID_AGENT_TIMEOUTS_STATUS` | `5` | Timeout in minutes for status command |
| `VIGIL_SNAPRAID_AGENT_TIMEOUTS_DIFF` | `5` | Timeout in minutes for diff command |
| `VIGIL_SNAPRAID_AGENT_TIMEOUTS_SMART` | `5` | Timeout in minutes for smart command |
| `VIGIL_SNAPRAID_AGENT_TIMEOUTS_SYNC` | `60` | Timeout in minutes for sync command |
| `VIGIL_SNAPRAID_AGENT_TIMEOUTS_SCRUB` | `480` | Timeout in minutes for scrub command (8 hours) |
| `VIGIL_SNAPRAID_AGENT_TIMEOUTS_FIX` | `60` | Timeout in minutes for fix command |
| `VIGIL_SNAPRAID_AGENT_TIMEOUTS_DEFAULT` | `10` | Fallback timeout in minutes for any other command |

Example:

```bash
VIGIL_SNAPRAID_AGENT_ID=snapraid-agent-nas01
VIGIL_SNAPRAID_AGENT_ADVERTISE_ADDR=http://192.168.1.100:9400
VIGIL_SNAPRAID_AGENT_SCHEDULER_MAINTENANCE_CRON="0 3 * * *"
VIGIL_SNAPRAID_AGENT_THRESHOLDS_MAX_DELETED=100
```

### Precedence (Agent)

1. `POST /api/config` from Hub (highest, persisted in SQLite)
2. Environment variables
3. YAML configuration file
4. Built-in defaults

## Multi-Host Setup

For multiple NAS hosts, deploy **one Hub** and **one Agent per host**:

1. Deploy the Hub on any reachable host (or alongside the Vigil Server).
2. On each NAS host, deploy an Agent with its own `config.agent.yaml` pointing `hub.url` to the Hub's address.
3. Each Agent self-registers with the Hub on startup.
4. The Vigil UI Dashboard includes an Agent selector dropdown to switch between hosts.

All Agents share the same Hub. Each Agent manages its own local SnapRAID array independently.

## Dashboard Pages

The Vigil UI renders five pages from the Hub manifest:

| Page | Components | Purpose |
|------|-----------|---------|
| **Dashboard** | Disk Storage cards, Active Job progress, SMART Overview | At-a-glance array health with visual storage cards, progress bars, and inline alias editing |
| **Operations** | Execute Command form | Manually trigger sync, scrub, fix, status, diff, or touch against a selected Agent |
| **Automation** | Schedule Configuration form | Configure maintenance, scrub, and SMART schedules with presets or custom cron; set safety thresholds |
| **Agents** | Registered Agents table, Deploy Wizard | View connected Agents and deploy new ones via generated docker-compose |
| **Logs** | Live Output viewer, Job History table | Real-time log streaming and historical job records |

### Automation Settings

All schedule and threshold settings are configured per-Agent from the Automation page:

| Setting | Type | Default | Description |
|---------|------|---------|-------------|
| **Maintenance Schedule** | Preset / Custom cron | Daily at 2:00 AM | Runs `touch` → `diff` → safety gates → `sync` → `scrub` |
| **Scrub Schedule** | Preset / Custom cron | Monthly on the 1st at 6:00 AM | Standalone scrub to verify data integrity |
| **SMART Check Schedule** | Preset / Custom cron | Every 6 hours | Polls drive health and reports failures |
| **Deletion Threshold** | Number | 250 | Abort sync if more files deleted than this limit (0 = no limit) |
| **Update Threshold** | Number | 3000 | Abort sync if more files updated than this limit (-1 = disabled) |
| **Enable Pre-Hash** | Toggle | On | Hash files before sync to detect silent corruption (slower but safer) |
| **Default Scrub Plan** | Select | 8% | How much data to verify per scrub run (bad, new, full, or percentage) |
| **Scrub Min Age (days)** | Number | 10 | Only scrub blocks older than this many days since last check |
| **Auto-Fix Bad Blocks** | Toggle | On | Automatically attempt to repair bad blocks detected during scrub |
| **Pre-Sync Hook** | Text | — | Shell command to run before each sync (e.g. stop services, flush caches) |
| **Post-Sync Hook** | Text | — | Shell command to run after each sync (e.g. restart services, send reports) |
| **Pause Containers Before Sync** | Text | — | Comma-separated Docker container names to pause during sync and unpause after |
| **Stop Containers Before Sync** | Text | — | Comma-separated Docker container names to stop during sync and restart after |
| **Disk Aliases** | Text | — | Comma-separated disk-to-name mappings for the Dashboard storage cards (e.g., `d1=Movies, d2=TV Shows`) |

Schedule fields offer common presets (e.g., "Daily at 3:00 AM", "Sundays at 4:00 AM", "Every 6 hours") plus a **Custom** option that reveals a text input for standard 5-field cron expressions.

### Docker Container Management

The Automation page includes built-in Docker container lifecycle management — no external scripts needed. Before a sync operation, the Agent can automatically pause or stop containers that write to your data disks, then restore them after sync completes.

**Pause vs Stop — when to use each:**

| Action | What Happens | Resume | Best For |
|--------|-------------|--------|----------|
| **Pause** | Container process is frozen (SIGSTOP). No CPU, no disk writes. Container stays "running" in Docker. Resumes instantly. | Unpause (~0s) | Media apps, download clients, indexers — anything that can tolerate a brief freeze without losing state |
| **Stop** | Container receives SIGTERM → SIGKILL after timeout. Full shutdown. | Restart (~5-30s) | Databases, apps with write-ahead logs, anything that needs a clean shutdown to avoid corruption |

**Common container recommendations:**

| Container | Action | Why |
|-----------|--------|-----|
| Plex / Jellyfin / Emby | Pause | Freezes mid-stream is fine; transcoder state is disposable |
| Nextcloud | Stop | PHP workers and DB connections need graceful shutdown |
| Immich | Stop | Database-backed; needs clean shutdown |
| Stirling-PDF | Pause | Stateless processing — safe to freeze |
| Paperless-ngx | Stop | Database-backed document indexer; needs clean shutdown |
| PostgreSQL / MariaDB / InfluxDB | Stop | Databases must flush WAL/journals cleanly |
| Vaultwarden | Stop | SQLite-backed; needs clean shutdown to avoid corruption |
| Home Assistant | Pause | State is in-memory; safe to freeze briefly |
| Gitea / Forgejo | Stop | Git repos and database need graceful shutdown |

Enter container names as comma-separated values (e.g., `nextcloud,immich,stirling-pdf`). Names must match the Docker container name exactly.

> **Tip:** If you're unsure whether to pause or stop a container, use **stop** — it's always safe. Pause is an optimization for faster resume times.

### Hooks

Pre-sync and post-sync hooks run shell commands on the Agent host before and after each sync operation. They execute inside the Agent's environment (or container if Dockerized).

| Hook | Runs | Use Cases |
|------|------|-----------|
| **Pre-Sync** | Before sync starts (after safety gates pass) | Flush caches, stop services not managed by Docker, snapshot filesystems, send "sync starting" webhook |
| **Post-Sync** | After sync completes (regardless of outcome) | Restart services, trigger backup jobs, send completion reports, update monitoring |

If a pre-sync hook exits with a non-zero code, the entire maintenance pipeline is **aborted** and a `gate_failed` notification is emitted. Post-sync hook failures are logged but do not affect the pipeline outcome.

#### Using the Example Scripts

Ready-to-use hook scripts are included in the `scripts/` folder:

| Script | Purpose |
|--------|---------|
| [`scripts/pre-sync.sh`](scripts/pre-sync.sh) | Flush caches, send webhooks, stop non-Docker services, run custom validation |
| [`scripts/post-sync.sh`](scripts/post-sync.sh) | Send completion webhooks, backup parity/content files, restart services, ping healthchecks |

Each script is commented with multiple optional sections — uncomment and customize the parts you need.

**Standalone Agent setup:**

```bash
# Copy the scripts to a permanent location
cp scripts/pre-sync.sh /usr/local/bin/pre-sync.sh
cp scripts/post-sync.sh /usr/local/bin/post-sync.sh
chmod +x /usr/local/bin/pre-sync.sh /usr/local/bin/post-sync.sh
```

Then set `/usr/local/bin/pre-sync.sh` and `/usr/local/bin/post-sync.sh` in Vigil UI → SnapRAID → Automation.

**Docker Agent setup:**

Mount the scripts into the Agent container by adding volumes to your `docker-compose.yml`:

```yaml
snapraid-agent:
  volumes:
    # ... existing volumes ...
    - ./scripts/pre-sync.sh:/usr/local/bin/pre-sync.sh:ro
    - ./scripts/post-sync.sh:/usr/local/bin/post-sync.sh:ro
```

Then set the paths in the Automation page as above.

#### Writing Custom Hooks

You can use any executable as a hook — shell scripts, Python scripts, compiled binaries. The only requirements are:

1. The file must be executable (`chmod +x`)
2. It must be accessible from the Agent's environment
3. **Pre-sync hooks**: exit `0` to proceed, non-zero to abort
4. **Post-sync hooks**: exit code is logged but doesn't affect the pipeline

**Example inline hooks** (for simple one-liners, enter directly in the UI):

```bash
# Pre-sync: flush filesystem caches
sync && echo 3 > /proc/sys/vm/drop_caches

# Pre-sync: send webhook notification
curl -sf -X POST https://hooks.example.com/snapraid -d '{"event":"sync_starting"}'

# Post-sync: trigger a backup of parity files
rsync -a /mnt/parity/ /mnt/backup/parity/

# Post-sync: ping a dead man's switch
curl -sf https://hc-ping.com/YOUR-UUID-HERE
```

### Recommended Configurations

**Home NAS (1-8 drives, light usage)**

| Setting | Value | Why |
|---------|-------|-----|
| Maintenance Schedule | Daily at 3:00 AM | Nightly sync keeps parity current with minimal disruption |
| Scrub Schedule | Sundays at 4:00 AM | Weekly integrity check catches bit rot early |
| SMART Check Schedule | Every 12 hours | Sufficient for drives under light load |
| Deletion Threshold | 50 | Catches accidental bulk deletes before parity is updated |
| Update Threshold | -1 | Disabled — home use rarely sees suspicious update spikes |
| Enable Pre-Hash | Off | Not needed for low-throughput arrays |
| Default Scrub Plan | 8% | Full array is verified roughly every 3 months |
| Scrub Min Age (days) | 10 | Avoids re-checking recently verified blocks |
| Auto-Fix Bad Blocks | Off | Review errors manually before repairing |
| Pause Containers | — | Not needed for light-usage setups with few services |
| Stop Containers | — | Not needed unless running a database on the array |

**Media Server (8-24 drives, frequent writes)**

| Setting | Value | Why |
|---------|-------|-----|
| Maintenance Schedule | Daily at 2:00 AM | Earlier window to finish before morning activity |
| Scrub Schedule | Sun & Wed at 4:00 AM | Twice-weekly scrub for larger arrays with more data churn |
| SMART Check Schedule | Every 6 hours | More frequent checks for drives under heavier load |
| Deletion Threshold | 100 | Higher limit for libraries where bulk imports/removals are normal |
| Update Threshold | 500 | Catch runaway processes but allow large media ingests |
| Enable Pre-Hash | On | Detects silent corruption during write-heavy workloads |
| Default Scrub Plan | 8% | Full array verified roughly every 3 months |
| Scrub Min Age (days) | 7 | Check blocks more frequently due to higher data churn |
| Auto-Fix Bad Blocks | Off | Investigate root cause before auto-repairing |
| Pause Containers | plex,stirling-pdf | Freeze stateless apps to prevent file changes during sync |
| Stop Containers | nextcloud,immich | Clean shutdown for database-backed services |

**Production / Archive (24+ drives, critical data)**

| Setting | Value | Why |
|---------|-------|-----|
| Maintenance Schedule | Daily at 2:00 AM | Consistent nightly parity updates |
| Scrub Schedule | Daily at 4:00 AM | Daily scrub for maximum data integrity assurance |
| SMART Check Schedule | Every 4 hours | Aggressive monitoring for early failure detection |
| Deletion Threshold | 25 | Low tolerance — any unexpected bulk delete is suspicious |
| Update Threshold | 200 | Flag unusual update volumes for review |
| Enable Pre-Hash | On | Essential for detecting silent corruption on archive data |
| Default Scrub Plan | Full | Verify entire array every pass |
| Scrub Min Age (days) | 3 | Minimize window for undetected bit rot |
| Auto-Fix Bad Blocks | On | Automated repair minimizes data-at-risk window on large arrays |
| Pre-Sync Hook | `/usr/local/bin/pre-sync.sh` | Run custom validation or flush caches before sync |
| Post-Sync Hook | `/usr/local/bin/post-sync.sh` | Trigger backup jobs or send completion reports |
| Pause Containers | — | Use stop instead for databases and critical services |
| Stop Containers | nextcloud,immich,postgres | Full shutdown for database-backed services writing to the array |

### Pre-Flight Safety Gates

Before any automated sync, four gates must pass:

0. **Config Files Gate** — Validates that all content and parity files referenced in the snapraid configuration exist and are non-empty.
1. **SMART Gate** — Aborts if any disk reports `FAIL`/`PREFAIL` or exceeds the failure probability threshold (`smart_fail_probability`, default 50 %). Disks without SMART data (for example virtual disks in a VM) report `n/a` and never trip it. Disks outside the array (Disk column `-` in `snapraid smart`, such as the boot disk) are ignored by the gate; the hub still alerts on them.
2. **Diff Threshold Gate** — Aborts if deleted or updated files exceed configured limits. The `add_del_ratio` can override a deletion breach.
3. **Concurrency Lock** — Ensures no other SnapRAID operation is running.

### Maintenance Pipeline

The full automated maintenance pipeline runs as:

```
config files gate → touch → diff → SMART gate → diff threshold gate →
  pre-sync hook → pause/stop containers → sync → unpause/start containers →
  post-sync hook → scrub → auto-fix (if bad blocks detected)
```

### Job Cancellation

Any running SnapRAID operation can be aborted from the Dashboard's Active Job progress card or via the API (`POST /api/command` with `action: "abort"`). The abort sends a termination signal to the underlying snapraid process.

## Notifications

The Hub emits notification frames upstream to the Vigil Server for dispatch through your configured channels (Discord, Telegram, email, Slack, etc. via Shoutrrr). You receive a notification for every operation, every automation run, and every failure.

### Notification Events

| Event | Severity | Trigger |
|-------|----------|---------|
| `job_started` | info | Any SnapRAID operation begins (manual or scheduled) |
| `job_complete` | info | Any SnapRAID operation finishes successfully |
| `job_failed` | critical | A command routed to an Agent fails |
| `smart_warning` | warning | SMART status reports `FAIL` or `PREFAIL` on any disk |
| `maintenance_started` | info | Scheduled maintenance pipeline begins |
| `maintenance_complete` | info | Scheduled maintenance pipeline finishes successfully |
| `gate_failed` | warning | A pre-flight safety gate aborts the maintenance pipeline |

### What You Get Notified About

- **Every sync, scrub, touch, diff, smart, fix, and status** operation — whether triggered manually from the Operations page or by the scheduler — emits `job_started` and `job_complete` notifications.
- **Scheduled maintenance** emits `maintenance_started` at the beginning and `maintenance_complete` at the end. If a safety gate blocks the pipeline, you get a `gate_failed` notification with the reason (e.g., "42 files deleted exceeds threshold of 25").
- **SMART failures** are detected during periodic health checks and emit `smart_warning` with the affected disk name and device.
- **Command failures** (e.g., network errors routing to an Agent) emit `job_failed` with the error details.

### PSK Rotation

The Hub PSK used for agent authentication can be rotated from the Vigil UI:

1. Navigate to **SnapRAID → Agents → Add SnapRAID Agent**.
2. Click the **rotate** button (↻) next to the Hub PSK field.
3. Confirm the rotation when prompted.

The Hub generates a new 32-byte cryptographic PSK, persists it to `hub.psk` in the data directory, and updates the in-memory value immediately. **All existing agents will stop authenticating** until they are redeployed with the new PSK — redeploy them via the deploy wizard which auto-fills the new value.

The PSK survives Hub restarts (loaded from disk on startup). On first boot, if no `hub.psk` file exists, the Hub generates one automatically.

### Setup

Notifications are dispatched through the Vigil Server's notification system. Configure your notification channels (Discord webhook, Telegram bot, email, etc.) in the Vigil Server settings. The SnapRAID Hub automatically forwards all events upstream — no additional configuration is needed on the Hub or Agent side.

## Security Model

| Layer | Mechanism |
|-------|-----------|
| **Vigil ↔ Hub** | Bearer token (`VIGIL_TOKEN`) over WebSocket |
| **Vigil → Hub (UI actions and proxy)** | The Hub routes that change state or return the PSK require `Authorization: Bearer <VIGIL_TOKEN>`, which the Vigil server sends. Without a configured token they answer 401. |
| **Hub ↔ Agent** | Pre-shared key (PSK) via `Authorization: Bearer` header. The agent requires it on `POST /api/execute`, `POST /api/abort` and `POST /api/config`; its GET routes (config, jobs, status) are read-only and stay open. An agent without a PSK logs an error at startup and answers 401 on those routes. The hub URL has a default, so an agent only runs open in explicit standalone mode: `hub: {url: ""}` in its YAML and no PSK. |
| **Command integrity** | Optional: if `VIGIL_SERVER_PUBKEY` is set, `POST /api/command` also requires an Ed25519 `signature` field. The Vigil server's form actions do not sign commands, so leave it unset when commands come from the Vigil UI; the `VIGIL_TOKEN` check above is what authenticates them. |

## API Reference

### Agent Endpoints

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/health` | Health check |
| `POST` | `/api/execute` | Trigger a SnapRAID command (sync, scrub, fix, status, diff, touch) |
| `POST` | `/api/abort` | Cancel the currently running SnapRAID operation |
| `POST` | `/api/config` | Push configuration updates (persisted to SQLite) |
| `GET` | `/api/jobs` | Retrieve recent job history |

### Hub Endpoints

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/health` | Health check |
| `GET` | `/api/deploy-info` | Returns Hub URL and PSK for the deploy-wizard prefill (requires `Authorization: Bearer <VIGIL_TOKEN>`) |
| `POST` | `/api/agents/register` | Agent self-registration (requires `Authorization: Bearer <psk>`) |
| `GET` | `/api/agents` | List registered Agents |
| `DELETE` | `/api/agents/{id}` | Remove an Agent from the registry (requires `VIGIL_TOKEN`) |
| `POST` | `/api/command` | Route a command to a target Agent (requires `VIGIL_TOKEN`) |
| `POST` | `/api/telemetry/ingest` | Receive Agent telemetry (requires `Authorization: Bearer <psk>`) |
| `POST` | `/api/config/{agentID}` | Forward config update to Agent (requires `VIGIL_TOKEN`) |
| `POST` | `/api/config` | Forward config update (agent_id in body, used by Vigil proxy; requires `VIGIL_TOKEN`) |
| `DELETE` | `/api/jobs/{id}` | Abort the active job (requires `VIGIL_TOKEN`) |
| `POST` | `/api/rotate-psk` | Rotate the Hub PSK (requires `VIGIL_TOKEN` and `{"confirm":"ROTATE"}`) |

## Troubleshooting

### Every UI action returns 401

401 from every UI action after regenerating or rotating the add-on token in Vigil: update `VIGIL_TOKEN` in the deployment (for example the CI variable that writes it) and redeploy the Hub. The Hub logs `no VIGIL token configured` at startup when the token is missing, and `rejected request: missing or invalid VIGIL token` when it does not match.

### Sync fails with "Device or resource busy" (EBUSY)

The `.content` file is bind-mounted directly into the container. SnapRAID writes to `.content.tmp` then calls `rename()` to swap it over the original, but Docker's bind-mount holds the inode open and `rename()` returns `EBUSY`.

**Fix:** Mount the parent **directory** instead of the file. See the [Docker Volume Mounts](#%EF%B8%8F-critical-docker-volume-mounts-for-content-files) section above.

### Sync fails with "You cannot modify files during a sync" (or "data disk")

Something wrote to the array while sync was reading it, typically a media manager (Sonarr, Radarr) importing or upgrading an episode and writing its `.nfo`/`.xml`/artwork. snapraid prints `You cannot modify files during a sync` when a file changed, or `Missing file '…'` followed by `You cannot modify data disk during a sync` when a file was deleted or renamed. It still saves the sync for every other file and exits 1 with only `file errors`.

- **Retry:** the agent waits 5 minutes and runs sync once more, holding the engine lock (Abort works during the wait).
- **No retry** if there were `io errors` or `data errors`, if the file errors came without one of those warnings (for example a file it cannot open), if snapraid stopped early, or if more than **100** distinct files went missing mid-read. Matches the output of snapraid 12.x to 15.x (15.x calls them `soft errors` and says `You cannot modify files while running`).
- **Diff gate:** before the second run of a scheduled maintenance it runs `snapraid diff` and applies the same thresholds as the first (`max_deleted`, `max_updated`, `add_del_ratio`), so files deleted meanwhile are not synced away ungated. If the gate refuses, the sync step fails with the gate's reason in its output. A manual sync, which has no gate, retries without it.

If the second run also fails, the job is reported as failed as before: move the maintenance schedule away from your import times, or exclude the metadata files in `snapraid.conf`.

### Hub cannot connect to Vigil Server

The Hub retries registration with exponential backoff (2s to 60s). Check:

1. `vigil.server_url` in `config.hub.yaml` points to the correct Vigil Server HTTP address (e.g., `http://192.168.1.10:9080`).
2. `vigil.token` matches a token generated in the Vigil UI "New Add-on" dialog. Tokens expire after 1 hour.
3. The token must be bound to an add-on in the Vigil UI before the Hub can connect. If you see `"Token not yet bound"` errors, complete the registration form in the Vigil UI first.
4. If the Hub starts without a token (`vigil.token: ""`), it runs in standalone mode and logs a warning. In that mode the routes that require `VIGIL_TOKEN` answer 401.

### Agent fails to start: "invalid cron expression"

The Agent validates all cron expressions on startup. Use one of the preset schedules from the Automation page, or if using the Custom option, ensure you use standard 5-field cron format:

```
┌───────────── minute (0-59)
│ ┌───────────── hour (0-23)
│ │ ┌───────────── day of month (1-31)
│ │ │ ┌───────────── month (1-12)
│ │ │ │ ┌───────────── day of week (0-6, Sun=0)
│ │ │ │ │
* * * * *
```

### Agent returns 409 Conflict on execute

Only one SnapRAID operation can run at a time. The engine uses a mutex to enforce this. Wait for the current operation to finish, or use the Abort button on the Operations page.

### Agent shows as container ID in Registered Agents

If the Agent ID and Hostname appear as a random hex string (e.g., `79b24c6ead06`), the Agent is using the Docker container hostname as its identity. Set `VIGIL_SNAPRAID_AGENT_ID` to a meaningful name in your `docker-compose.yml`:

```yaml
environment:
  VIGIL_SNAPRAID_AGENT_ID: snapraid-nas01
  VIGIL_SNAPRAID_AGENT_ADVERTISE_ADDR: http://192.168.1.100:9400
```

Delete the stale entries from the Registered Agents table using the trash icon, then restart the Agent container.

### Hub cannot reach Agent

Verify the Agent's `listen.port` is accessible from the Hub host. In Docker, ensure both containers share a network or use `host.docker.internal`. Check firewall rules for the Agent port (default 9400).

If the Agent's Advertise Address shows a container ID (e.g., `http://79b24c6ead06:9400`), the Hub can't route commands to it. Set `VIGIL_SNAPRAID_AGENT_ADVERTISE_ADDR` to the host's LAN IP.

### Job history growing too large

The Agent automatically prunes job records older than 90 days. This runs once daily on startup and every 24 hours thereafter. No manual intervention is needed.

### Database permission errors

The Agent creates its SQLite database with restricted permissions (0600). Ensure the process user has write access to the database directory (`/var/lib/vigil-snapraid-agent/` by default).

## Development

```bash
# Build both binaries
go build ./cmd/hub
go build ./cmd/agent

# Run tests
go test -race ./...

# Vet
go vet ./...
```

## License

See the repository root for license information.
