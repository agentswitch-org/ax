# Stateless AgentSwitch Web / Mobile Gateway (Kubernetes & Docker)

This example runs `ax serve` inside a minimal, non-root, read-only container as a **stateless Layer 3 gateway** to remote `[[host]]` machines over 1-hop SSH.

No coding-agent Sessions, transcripts or terminal Clients live inside the container. Each worker host runs its own agents. AgentSwitch owns managed Sessions there, and Clients such as tmux, Herdr and Zellij provide terminals. Restarting the pod or switching networks on your phone never interrupts live work.

## What works from the gateway

- Live Session & Location overview merged across all configured 1-hop `[[host]]` workers
- Full-text transcript search (`/`) fanned out across online peers
- Pretty chat view (formatted markdown, code blocks, composer, `^C` interrupt) and raw live SSH PTY (`xterm.js`)
- Launch new Sessions directly inside a worker's `tmux` (`ax new --detach`), resume stopped Sessions (`ax attach --detach`), toggle YOLO mode (`Y`), rename, tag, archive/unarchive, and stop Sessions
- Mobile PWA installation (`Add to Home Screen` on iOS Safari / Android Chrome)

Ensure each remote worker host runs **`ax` v0.6.2+** with `tmux` installed (set `mux = "tmux"` in the worker's `~/.config/ax/config.toml` if you want resumed Sessions to persist across SSH disconnects).

## 1. Create a dedicated SSH key and pinned `known_hosts`

```sh
ssh-keygen -t ed25519 -N "" -C "ax-gateway" -f ./id_ed25519
# Copy ./id_ed25519.pub to each worker host's ~/.ssh/authorized_keys:
ssh-copy-id -i ./id_ed25519.pub agent@worker-a.example.internal
ssh-copy-id -i ./id_ed25519.pub agent@worker-b.example.internal

# Pin host keys (never use StrictHostKeyChecking=no):
ssh-keyscan -t ed25519 worker-a.example.internal worker-b.example.internal > ./known_hosts
```

## 2. Create Kubernetes Secrets and apply manifests

Generate a PBKDF2 password hash (`ax serve hash-password`), then edit [`config.toml`](config.toml) with your hosts, `public_url`, `trusted_proxies`, and auth mode (local `[[server.user]]` password login by default, or `[server.sso]` once paired with active `oauth2-proxy` ingress annotations and `networkpolicy.yaml`).

```sh
kubectl create namespace ax

kubectl -n ax create secret generic ax-ssh \
  --from-file=id_ed25519=./id_ed25519 \
  --from-file=known_hosts=./known_hosts

kubectl -n ax create secret generic ax-config \
  --from-file=config.toml=./config.toml

kubectl -n ax apply -f deployment.yaml -f service.yaml -f ingress.yaml -f networkpolicy.yaml
```

> Note: `deployment.yaml` mounts the `ax-ssh` Secret with `defaultMode: 0440` (readable by `fsGroup: 1000`) and uses an `init-ssh` container to place `id_ed25519` into a memory-backed `emptyDir` (`/run/ax-ssh`, owned by UID `1000`, mode `0400`) so OpenSSH accepts the key without relaxing `readOnlyRootFilesystem: true`.

For worker-hosted deployments without a container (Option 2: running `ax serve` directly on a Linux worker under `systemd`), see [`../systemd/`](../systemd/README.md).

Remove the local `./id_ed25519` private key once it is stored in the cluster secret.

## 3. Install on your phone

1. Open `https://ax.example.com` in Safari (iOS) or Chrome (Android) over WireGuard, Cloudflare Access, or your VPN.
2. Sign in through your configured SSO or local account.
3. Choose **Share -> Add to Home Screen** (iOS) or **Install app** (Android) for a full-screen mobile viewport.

## Docker Compose / `docker run` alternative

If you prefer plain Docker instead of Kubernetes, use the prebuilt multi-arch image (`linux/amd64`, `linux/arm64`) from GitHub Container Registry or build directly from the repository root `Dockerfile`:

```sh
docker run -d --name ax-gateway --restart unless-stopped \
  -p 7742:7742 \
  -v "$PWD/config.toml:/etc/ax/config.toml:ro" \
  -v "$PWD/id_ed25519:/run/ax-ssh/id_ed25519:ro" \
  -v "$PWD/known_hosts:/run/ax-ssh/known_hosts:ro" \
  ghcr.io/agentswitch-org/ax:latest
```

Make sure `id_ed25519` is owned by UID `1000` with mode `0400` (so OpenSSH accepts the mounted key at `/run/ax-ssh/id_ed25519` matching `config.toml`), or adjust `--user`.
