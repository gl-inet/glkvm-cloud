# Example deployment

Two files, plus one optional TURN config:

| File | Purpose |
| --- | --- |
| `docker-compose.yml` | One `rttys` service, plus coturn behind a compose profile |
| `.env.example` | Copy to `.env`; every value the container reads at start-up |
| `turnserver.conf` | Copy and edit only if you want the TURN relay |

The image is self-contained (`rttys` binary, entrypoint, config template), so a
deployment only needs these files and a writable `database` directory.

## Quick start

```bash
mkdir -p glkvm && cd glkvm
cp /path/to/examples/docker-compose.yml .
cp /path/to/examples/.env.example .env
# edit .env: RTTYS_PASS is required (the app exits without it);
# add RTTYS_TOKEN only if you turn legacy token access on for old firmware

mkdir -p database
sudo chown -R 65532:65532 database   # the container runs unprivileged

docker compose up -d
docker compose logs -f rttys        # start-up configuration with secrets masked
```

Open `https://<server>/` and accept the self-signed certificate, or put a real
certificate in place as described in the main README.

## What runs where

- `rttys` listens on `443` (web UI), `10443` (HTTP proxy for devices), `5912`
  (token device port) and `5915` (mTLS device port). Host and container ports are
  the same number, so `.env` values must be free on the host.
- `database/` is the only host path written by the container. It holds the
  SQLite database and the generated web certificate (`database/pki`).
- The container runs as `65532:65532`. `443` still binds because Docker lets
  unprivileged users bind low ports in a container's own network namespace (not
  with `network_mode: host`). A `database` directory owned by another user is
  the usual cause of a container that starts but never serves the UI.

This bundle passes only the settings listed in `.env.example` through to the
container. LDAP and OIDC are not among them — for directory sign-in, take the
environment block from `docker-compose/docker-compose.yml` and the matching keys
from `docker-compose/.env.example`.

## Upgrading

```bash
docker compose pull && docker compose up -d
```

Changing only the image tag is enough here, because the compose file is part of
the image and the config is re-rendered from `.env` at every start. Back up
`database/` first, then check `https://<server>/` and a device session.

## TURN relay (optional)

Symmetric NAT on the device side breaks WebRTC unless a relay is available.

```bash
cp /path/to/examples/turnserver.conf .
# set user:password in turnserver.conf and the same values as TURN_USER/TURN_PASS in .env
docker compose --profile turn up -d
```

Open `3478/tcp` and `3478/udp` (plus the relay range 49160-49200) on the
firewall.
