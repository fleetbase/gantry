# Gantry

Installs Fleetbase on a server, keeps it backed up and upgrades it safely. One program, no account
needed, and everything here works with no hosted app.

```bash
curl -fsSL https://install.fleetbase.io | sudo sh -s -- install --domain fleet.example.com
```

Read [install.sh](install.sh) first if you'd rather. It installs one program and checks its checksum.

## What it does

| Command | |
| --- | --- |
| `gantry preflight` | Checks this server, changing nothing |
| `gantry install --domain NAME` | Installs Fleetbase with HTTPS. `--retry` carries on from a failed step |
| `gantry status` | Version, services, disk, memory, certificate and last backup |
| `gantry upgrade [--to V] [--check]` | Upgrades, backing up first and going back by itself if anything fails |
| `gantry rollback --confirm ADDRESS` | Goes back to the version before the last upgrade |
| `gantry backup [run\|list]` | Backs up every database, uploaded files and settings |
| `gantry restore ID --confirm ADDRESS` | Restores a backup on this server |
| `gantry install --from-backup DIR` | Restores on a new server, with your old `secrets/` folder in place |
| `gantry support [--preview]` | Writes a support bundle with secrets removed. `--preview` shows you what's in it |
| `gantry automation on\|off` | Allows or refuses changes from the hosted app: settings, upgrades, rollbacks, restores and sending a bundle. Only this server can change this |
| `gantry setup-link` | Prints the link for creating the first account |
| `gantry agent enroll\|run\|disconnect\|rotate` | Connects to the hosted app, or stops |

Add `--json` for the same events the agent sends.

## What's on your server

```
/usr/local/bin/gantry
/opt/fleetbase/
  config.yml            your settings, with no secrets
  secrets/              0700: keys and passwords. Back this folder up yourself, somewhere safe
  stack/v0.9.5/        compose.yml, Caddyfile and the maintenance page, plain files you can read
  current -> stack/v0.9.5
  data/                 database, cache, uploaded files and certificates
  backups/  state/  logs/  run/
```

It's an ordinary Docker Compose stack. If you stop using Gantry, Fleetbase keeps running:

```bash
cd /opt/fleetbase/current && docker compose --env-file stack.env ps
```

To leave, run `gantry agent disconnect`, remove the `gantry-*` systemd units, and delete
`/usr/local/bin/gantry`.

Deleting the install in the hosted app does the same from there, with the `fleetbase.uninstall` action
(engine 1.2.0 and later). It refuses while an upgrade, restore or install is running, and like every
change it's refused while `gantry automation off` is set. It:

1. stops Fleetbase with `docker compose down`, adding `--volumes` only when you chose to remove your data;
2. with `removeData`, deletes everything in `/opt/fleetbase`: database, uploaded files, backups, settings
   and `secrets/`. Without it, all of that stays where it is;
3. disables and removes the `gantry-*` systemd units and the agent's key, then reports back and stops.

`/usr/local/bin/gantry` stays, since it's what runs the uninstall. Delete it yourself if you like.

## Safety

- **Upgrades:** a release's manifest is signed, and it pins image digests and the stack's hash. The
  engine refuses anything unsigned. It backs up first, keeps a maintenance page up until the new version
  has passed its tests, and goes back to the old version and data if anything fails. If going back
  fails too, the page stays up and it stops for a person, with your dump still there.
- **A restart mid-upgrade:** `gantry-resume` reads the journal at boot and carries on.
- **The hosted app:** the agent only makes outbound HTTPS calls and can only do what's in
  [the closed action list](protocol/actions.json). There's no way to send it a command to run.
- **Secrets:** they stay in `secrets/`. The setup screens seal them to your server's key in your
  browser, so the hosted app relays them without being able to read them. They aren't in events, reports,
  support bundles or backups. A test seeds known values and looks for them.

Without the app key in `secrets/`, encrypted data in a backup can't be read. Keep a copy of that folder.

## What the hosted app sees

Only [the health report](protocol/report.schema.json): version, whether each part is working, disk and
memory use, certificate expiry and the time of the last backup. Usage statistics are off unless you turn
them on.

## Developing

```bash
go test ./...
go run ./cmd/gantry agent simulate --list
```

`gantry agent simulate` is a fake server that speaks the real protocol and plays back fixtures, for
building the hosted app without a real one. `--dev-stack` on `install` and `upgrade` uses a local stack
folder and skips signatures. It's only reachable from the command line, never from the agent.

## License

AGPL-3.0
