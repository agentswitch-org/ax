# Worker-Hosted `ax serve` + Reverse Proxy (Option 2)

This deployment pattern runs `ax serve` directly on a Linux worker machine (such as `worker-a`) under `systemd`, with full native multiplexer access on that host (`tmux`, splits, local panes, zero SSH hop for local Sessions) and 1-hop SSH peer control for sibling workers (such as `worker-b`).

Prefer [`../k8s/`](../k8s/README.md) (Option 1 stateless container gateway) if your workers are ephemeral VMs that you wipe frequently and you want `ax.example.com` to stay up independently of any single worker.

## 1. Configure `ax` on the worker host

Generate a PBKDF2 password hash on the worker:

```sh
ax serve hash-password
```

Copy [`config.toml`](config.toml) to `~/.config/ax/config.toml` (mode `0600`) and replace `password_hash`, `public_url`, and your `[[host]]` entries.

## 2. Install and start the systemd service

```sh
sudo cp ax-serve.service /etc/systemd/system/ax-serve.service
sudo systemctl daemon-reload
sudo systemctl enable --now ax-serve
sudo systemctl status ax-serve
```

## 3. Expose via HTTPS reverse proxy

### Option A: Kubernetes Ingress -> worker VM

Edit the worker IP in [`k8s-proxy.yaml`](k8s-proxy.yaml) and apply:

```sh
kubectl -n ax apply -f k8s-proxy.yaml
```

### Option B: Caddy (on the worker or reverse-proxy VM)

```caddyfile
ax.example.com {
    reverse_proxy 127.0.0.1:7742 {
        flush_interval -1
    }
}
```

### Option C: NGINX (with WebSocket & SSE support)

```nginx
server {
    listen 443 ssl http2;
    server_name ax.example.com;

    location / {
        proxy_pass http://127.0.0.1:7742;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_buffering off;
        proxy_read_timeout 3600s;
        proxy_send_timeout 3600s;
    }
}
```

## Security note for trusted-header SSO

Only enable `[server.sso]` header authentication when:
1. Your reverse proxy enforces authentication on every request and overwrites the configured identity header (`X-Auth-Request-Email`).
2. `trusted_proxies` in `config.toml` contains only the reverse proxy's IP/CIDR (never a wide LAN/VPC range reachable directly by clients).
3. Port `7742` is firewalled so only the reverse proxy can connect to it.
