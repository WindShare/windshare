# Cloudflare deployment

**Managed TURN is enabled by default for `full` and `relay-only` deployments.** Enable Realtime TURN on the account and include **Account / Cloudflare Calls / Edit** in the deployment token. Without Calls access, the relay and frontend still deploy while managed TURN is skipped. Cloudflare includes 1,000 GB of monthly egress per account shared with Realtime SFU, then charges US$0.05/GB ([Cloudflare pricing](https://developers.cloudflare.com/realtime/sfu/platform/pricing/)). Pausing managed TURN in the console stops new credentials (existing ones expire within 30 minutes). Set the `CLOUDFLARE_TURN_ENABLED` Actions variable to `false` and redeploy to remove the binding and deployment-owned key.

Fork the repository and run **Deploy private relay** in GitHub Actions.
The default `full` mode hosts the receiver frontend and private relay together.
A separate console origin handles owner sign-in, device approval and credentials.
`relay-only` omits the receiver frontend but keeps the console.

`frontend` mode serves static assets and installer redirects without relay storage,
an owner console, or TURN. It needs no owner password or Calls permission. The official
split deployment uses [network operations](../../deploy/network/operations.md) to publish
one build to Cloudflare and mainland hosts. The steps below cover private relays.

## First deployment

1. Create a Cloudflare **workers.dev** subdomain, or choose two unused hostnames in
   an active Cloudflare zone. Create an account token with **Account / Workers / Admin**
   and **Account / Cloudflare Calls / Edit** (omit Calls Edit only when disabling managed
   TURN with `CLOUDFLARE_TURN_ENABLED=false` or deploying `frontend` mode).
   Custom domains also need **Zone / Workers Routes / Edit** and **Zone / Zone / Read**.
   See the [token setup guide (中文)](cloudflare-api-token.zh-CN.md).
2. In the fork's **Settings → Secrets and variables → Actions**, set:

   | Kind | Name | Value |
   |---|---|---|
   | Secret | `CLOUDFLARE_API_TOKEN` | Deployment token |
   | Secret | `CLOUDFLARE_ACCOUNT_ID` | Cloudflare account ID |
   | Secret | `WINDSHARE_OWNER_PASSWORD` | Console password, at least 16 characters |
   | Secret | `CLOUDFLARE_WORKER_NAME` | Stable lowercase name, at most 55 characters |
   | Variable, optional | `CLOUDFLARE_AUTO_DEPLOY_MAIN` | Set to `true` to automatically build and deploy `main` source changes on push/sync (leave unset for manual release deploys) |
   | Variable, optional | `CLOUDFLARE_DEPLOYMENT_MODE` | `full` (default), `relay-only`, or `frontend` |
   | Variable, optional | `CLOUDFLARE_TURN_ENABLED` | `true` (default) or `false`; manages Cloudflare TURN for `full` and `relay-only` |
   | Secret, optional pair | `CLOUDFLARE_RELAY_DOMAIN` | Relay hostname, e.g. `share.example.com` |
   | Secret, optional pair | `CLOUDFLARE_ZONE_ID` | That hostname's zone ID |
   | Secret, optional | `CLOUDFLARE_CONSOLE_DOMAIN` | Console hostname in the same zone; defaults to `console.<relay-hostname>` |

3. Enable Actions, open **Deploy private relay**, and click **Run workflow**.
   By default `source` is `release` (downloads the latest prebuilt Cloudflare Worker artifact bundle
   from GitHub Releases, verifies both its SHA-256 digest and GitHub build provenance attestation,
   and deploys it with this fork's own deployment scripts and pinned Wrangler—no Rust or Web build
   in Actions; leave `version` empty for latest or enter `vX.Y.Z` to pin/roll back).
   Choose `source=main` to build and deploy the default branch instead.
   Manual deployment works with automatic updates disabled. Find the addresses in the
   Cloudflare dashboard under the Worker's **Domains & Routes**. For workers.dev,
   the workflow creates `<name>-console`, bound to the relay Worker.
   Custom domains route both hostnames to one Worker with managed DNS/TLS.
4. [Install WindShare](../installation.md) from the matching release (or rebuild from `main` when
   deploying `source=main`), then use your relay address:

   ```sh
   wind relay onboard https://<relay-address>
   wind share <path>
   ```

   Sign in to the console with the owner password, verify the device name and code,
   and approve. Automatic mode enables the relay if a slot is free. In selected mode,
   use `wind relay enable <relay-address>`. Pairing keeps the current receiving website.
   The `full` setup receipt offers `wind relay frontend <frontend-address>`. Headless
   clients can display the approval URL and code with `--no-browser`.

The console issues named service keys for automation. Install one with `wind relay add <url> --access-key <key>`.
See [sharing defaults](../cli.md#sharing-defaults). Actions masks deployment addresses,
omits them from summaries, and uploads no address artifact. Local deployments retain
their onboarding output. Receiver links never contain access keys; receivers need no account.

## Updates and access management

Run **Deploy private relay** manually at any time to deploy or upgrade to the latest published
release, pin/roll back with `version`, or build `main` with `source=main`. Release bundles contain
passive Worker artifacts only—Cloudflare credentials and Wrangler installation always stay inside
your fork's own committed scripts. Sync your fork before upgrading if a newer pre-v1.0 release
updates the bundle format or deployment settings (unsupported bundle formats fail explicitly).
To automatically build and deploy relay or frontend source changes whenever `main` is pushed or
synced, set `CLOUDFLARE_AUTO_DEPLOY_MAIN=true`. While it is `true`, manual runs with default
`source=release` and an empty `version` fail fast to prevent accidental downgrades—select
`source=main` to redeploy after secret/variable changes, enter an explicit `version` (`vX.Y.Z`) to
pin or roll back, or unset `CLOUDFLARE_AUTO_DEPLOY_MAIN` to deploy latest releases. Forks publishing
their own attested releases with `release.yml` can override the release source with
`CLOUDFLARE_RELEASE_REPO`. Keep the account, Worker name and both hostnames
stable. Updates preserve the `SHARES` and `ACCESS` SQLite namespaces and permanent STOP state.
Failed uploads can be retried with the same settings. Unmanaged names or changed storage bindings
fail explicitly instead of replacing another deployment.

Changing `WINDSHARE_OWNER_PASSWORD` and redeploying signs administrators out while keeping
client credentials valid. Revoke individual credentials in the console to block new shares.
Optionally stop that credential's existing shares on this relay; this also blocks RESUME.
Established direct transfers remain independent. Losing a client key requires enrolling again.

Switch `CLOUDFLARE_DEPLOYMENT_MODE` and rerun to move between `full` and `relay-only`.
Both modes retain access and share storage. The deployed service keeps running when
automatic updates are disabled. This deployment targets personal, light use within
Cloudflare's service quotas.
