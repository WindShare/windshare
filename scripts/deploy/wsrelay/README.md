# Native community relay

On a Linux host with Docker Compose and Python 3, point a DNS name at the host and run from this checkout:

```sh
sh scripts/deploy/wsrelay/install.sh relay.example.com
```

Open the one-time initialization URL from the relay log, set the console password, then add the relay address in WindShare to pair an owner device. Public traffic defaults to `relay_budget / 60` per UTC day (20 GiB/day without a monthly budget) and unlimited bandwidth. The relay [sizes public connections at startup](../../../relay-rust/crates/relay-native/README.md#configuration). Clear the connection field in the console to restore automatic sizing. Keep the identity file, SQLite database and WAL together in the relay state volume.

Community contribution is on by default. Public Gossip announcements include the release tag or the first eight characters of a development build’s commit when available and space permits. The full commit and working-tree status stay out of Gossip.

Open TCP 443 for HTTPS and WebSockets, UDP 3478 for STUN, and preferably TCP 80 for HTTP-01. A public IP address also works as the installer argument. The pinned Caddy obtains Let's Encrypt's 160-hour `shortlived` IP certificates, uses ACME Renewal Info for automatic renewal and can validate on port 443 using TLS-ALPN-01 when port 80 is blocked. Keep the Caddy data volume across upgrades.

The [Compose bundle](../../../deploy/wsrelay/compose.yaml) uses Linux host networking. Caddy overwrites the source-IP header and proxies to the loopback listener. Edit `deploy/wsrelay/instance/node.json` for services, billing ceilings and untrusted bootstrap URLs. Add independent seeds there as they become available. Rerunning the installer preserves the configuration and volumes. To apply an edit to `deploy/wsrelay/caddy/Caddyfile` without dropping listeners:

```sh
cd deploy/wsrelay
docker compose --env-file instance/.env exec caddy caddy reload --config /etc/caddy/Caddyfile
```

The installer checks the new image against the mounted relay state before replacing containers. For standalone deployments, adapt the [example configuration](../../../deploy/wsrelay/node.example.json) and run the new `wsrelay --check-upgrade /path/to/node.json` as the service user before restarting. If terminating TLS with Nginx instead of Caddy, raise Nginx `worker_connections` (e.g. `4096`) and `worker_rlimit_nofile` above the default `768` so proxied connections do not hit Nginx ahead of `wsrelay`'s pools. `install.sh` stamps Docker builds from the local Git checkout (clean `vX.Y.Z` tags at `HEAD`, or the latest commit touching `relay-rust` / `Dockerfile` plus dirty state so unrelated commits keep Docker cache intact). On Windows, `scripts/deploy/wsrelay/build.ps1` exports a static Linux/amd64 binary and provenance manifest, auto-stamping clean `vX.Y.Z` tags (or `-Release vX.Y.Z`) and verifying `wsrelay --version`. See [native relay operation](../../../relay-rust/crates/relay-native/README.md) and [STUN](../../../docs/stun.md).
