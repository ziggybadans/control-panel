# Deployment guide

## Requirements

- Debian (or any systemd Linux) on amd64
- Optional integrations, enabled if present:
  - `smartmontools` (`apt install smartmontools`) — disk SMART health
  - `snapraid` — parity status / sync / scrub (set `storage.snapraid.config`)
  - a Java runtime (`apt install openjdk-21-jre-headless`) — Minecraft servers
  - Plex — set `plex.token` in the config
  - qBittorrent — set `qbittorrent.url` (plus WebUI credentials) in the config

## Install

On your workstation (or the server, with Go + Node installed):

```sh
make release        # -> dist/control-panel-linux-amd64
```

Copy the repo (or just `dist/` + `deploy/`) to the server, then:

```sh
sudo ./deploy/install.sh
control-panel hash                       # generate the password hash
sudo nano /etc/control-panel/config.yaml # paste hash, review settings
sudo systemctl enable --now control-panel
```

Open `http://<server>:9090`. Every option is documented inline in
[config.example.yaml](config.example.yaml).

## Upgrading

```sh
make release
sudo systemctl stop control-panel        # gracefully stops managed MC servers
sudo install -m 0755 dist/control-panel-linux-amd64 /usr/local/bin/control-panel
sudo systemctl start control-panel       # resumes MC servers that were running
```

## Minecraft servers

Point `minecraft.root` at a directory laid out like:

```
/srv/minecraft/
├── survival/          # id: "survival"
│   ├── paper-1.21.4-115.jar
│   ├── server.properties
│   └── world/…
└── atm10/             # id: "atm10"
    ├── run.sh         # modded servers with launch scripts work too
    └── …
```

The panel launches servers itself (they are its child processes), which is
what enables the live console, stdin commands, and crash detection. Panel
restarts stop the servers gracefully and start them again afterwards
(`minecraft.resume`). Jar detection order: explicit `jar:` config →
`server.jar` → a single `*.jar` → `run.sh`.

Backups land in `<root>/.backups/<id>/` as `tar.gz`, excluding logs and
caches. Restores refuse to run while the server is up and keep the replaced
directory under `.backups/<id>/replaced-<timestamp>/`.

## Network exposure

The panel is designed for LAN use. For remote access prefer a VPN
(Tailscale/WireGuard) over port-forwarding. If you must expose it:

- set `tls.cert`/`tls.key` (or reverse-proxy with TLS),
- keep `auth.mode: password` (argon2id, rate-limited),
- consider `services.allow_actions: false` and `power.allow: false`.

## Read-only account for Claude Code

[claude-user.sh](claude-user.sh) creates a `claude` account that Claude Code
sessions use to look around the server without being able to change it:

- SSH with one key, only from the LAN or the tailnet; no password, no sudo,
  no port forwarding, and the key lives in a root-owned file it can't edit
- chrooted into `/srv/claude/jail`: it sees read-only `/usr` and `/etc`, a
  read-only view of `/media/pool` (every file readable, nothing writable), and
  its home. In `/media/pool/users` it sees only your folder (`KEEP_VISIBLE`);
  everyone else's, including folders added later, is hidden.
- its home is a 16G disk image, the only place it can write
- no network access for its own processes (an nftables rule on its uid), no
  systemd user manager (that would run outside the chroot), and a capped share
  of CPU, memory and disk I/O

`claude-jail.service` builds the jail at boot under `/srv/claude`, which only
root can enter; nothing mounted there propagates back out, and `/etc/fstab`
isn't touched. The pool view starts as an empty tmpfs and only the allowed
parts of the pool are bound into it, so if a mount is ever lost Claude sees an
empty folder, not something hidden. The finished view goes into the jail last;
if anything fails, the jail stays empty. New folders at the top of the pool
appear after `sudo systemctl restart claude-jail`. Install asks before changing
anything, checks the result (including that the pool really refuses writes),
and only then switches login on. It also checks that sshd's settings for your
account and root don't change. If sshd has an `AllowUsers`/`AllowGroups` list,
the account's own `Match` block lets it in without editing that list.

On the Mac, make a key just for this account:

```sh
ssh-keygen -t ed25519 -N "" -C claude-code -f ~/.ssh/hadron_claude
```

Then copy the script and key over and run it (it asks for confirmation):

```sh
scp deploy/claude-user.sh ~/.ssh/hadron_claude.pub ziggy@the-hadron:~
ssh -t ziggy@the-hadron 'sudo bash ~/claude-user.sh install ~/hadron_claude.pub'
```

Later: `sudo bash ~/claude-user.sh test` re-runs the checks, and
`sudo bash ~/claude-user.sh uninstall` removes everything except Claude's home
(add `--purge` to delete that too). Logins are allowed from `192.168.8.0/24`
and the tailnet; set `FROM_NETS` at install for a different LAN, or later edit
the `from=` list in `/etc/ssh/authorized_keys/claude`. The jail's mounts can appear on the
panel's Storage page; add `/srv/claude` to `storage.exclude_mounts` to hide
them. The pool view keeps `/media/pool` busy, so stop `claude-jail` before
unmounting the pool by hand (`systemctl stop media-pool.mount` does it for you).

## Where things live

| Path | Purpose |
|---|---|
| `/usr/local/bin/control-panel` | the single binary (UI embedded) |
| `/etc/control-panel/config.yaml` | configuration (0600, contains secrets) |
| `/var/lib/control-panel/` | sessions, audit log, UI prefs, MC overrides |
| `/var/lib/control-panel/organise/` | imported plans and their journals ([docs/organise.md](../docs/organise.md)) |
| `<minecraft.root>/.backups/` | Minecraft backups |
| `/srv/claude/` | the `claude` account's jail and home image (see above) |
