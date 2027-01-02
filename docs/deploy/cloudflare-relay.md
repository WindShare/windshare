# Cloudflare deployment

**Managed TURN is enabled by default for `full` and `relay-only` deployments.** Enable Realtime TURN on your Cloudflare account and grant the deployment token Realtime Edit. Without Realtime access, deployment skips TURN.

**Public links can incur charges.** Recipients can reuse temporary TURN credentials outside the share until expiry, up to 30 minutes after sharing or issuance stops. [Cloudflare](https://developers.cloudflare.com/realtime/sfu/platform/pricing/) includes 1,000 GB of monthly egress per account shared with Realtime SFU, then charges US$0.05/GB.

In **Node settings → Managed TURN**, pause issuance or adjust the deployment limits (120 requests per UTC hour and 600 per UTC day by default). Each device credential also allows 20 requests per 60 seconds. Upstream failures count. **These limits cannot cap bytes or charges.** During cooldown, eligible alternatives can take over. While capacity is still needed, downloads can recheck raised limits within a minute. Denied requests consume no quota. Direct and application-relay transfers remain available.

To remove the binding and deployment-owned key, set `CLOUDFLARE_TURN_ENABLED=false` and redeploy.

Fork the repository and run **Deploy private relay** in GitHub Actions.
The default `full` mode hosts the receiver frontend, private relay and pickup service together.
Authorized devices can issue one-time or reusable codes. Recipients enter them on the homepage or at `/p` without signing in.
A separate console origin handles owner sign-in, device approval and credentials.
`relay-only` keeps the console and omits the frontend and pickup routes.

`frontend` mode serves static assets and installer redirects without relay storage,
an owner console, or TURN. It needs no owner password or Realtime permission. The official
split deployment uses [network operations](../../deploy/network/operations.md) to publish
one build to Cloudflare and mainland hosts. The steps below cover private relays.

## First deployment

1. Create a Cloudflare **workers.dev** subdomain, or choose two unused hostnames in
   an active Cloudflare zone. Create a Cloudflare API token with **Account / Workers / Admin**
   and **Account / Cloudflare Realtime / Edit** (omit Realtime Edit only when disabling managed
   TURN with `CLOUDFLARE_TURN_ENABLED=false` or deploying `frontend` mode).
   Custom domains also need **Zone / Workers Routes / Edit** and **Zone / Zone / Read**.
   See the [token setup guide](cloudflare-api-token.md).
2. In the fork's **Settings → Secrets and variables → Actions**, set:

   | Kind | Name | Value |
   |---|---|---|
   | Secret | `CLOUDFLARE_API_TOKEN` | Deployment token |
   | Secret | `CLOUDFLARE_ACCOUNT_ID` | Cloudflare account ID |
   | Secret | `WINDSHARE_OWNER_PASSWORD` | Console password, at least 16 characters |
   | Secret | `CLOUDFLARE_WORKER_NAME` | Stable lowercase name, at most 55 characters |
   | Variable, optional | `CLOUDFLARE_AUTO_DEPLOY` | [Update on fork sync](#updates-and-access-management) from `release` or `source`. Leave unset for manual deployments. |
   | Variable, optional | `CLOUDFLARE_DEPLOYMENT_MODE` | `full` (default), `relay-only`, or `frontend` |
   | Variable, optional | `CLOUDFLARE_TURN_ENABLED` | `true` (default) or `false`; manages Cloudflare TURN for `full` and `relay-only` |
   | Secret, optional pair | `CLOUDFLARE_RELAY_DOMAIN` | Relay hostname, e.g. `share.example.com` |
   | Secret, optional pair | `CLOUDFLARE_ZONE_ID` | That hostname's zone ID |
   | Secret, optional | `CLOUDFLARE_CONSOLE_DOMAIN` | Console hostname in the same zone; defaults to `console.<relay-hostname>` |

   Find **Account ID** in Cloudflare's top-right user menu (**Copy Account ID**) or dashboard URL
   (`dash.cloudflare.com/<account-id>/...`). For custom domains, find both **Zone ID** and
   **Account ID** on the domain's **Overview** page under **API**.

3. Enable Actions, open **Deploy private relay**, and click **Run workflow**.
   It deploys the latest published release without building in Actions (leave `version`
   empty for latest, or enter `vX.Y.Z` for this run only). To build and deploy from
   your fork's `main` branch instead, run **Deploy private relay (main source)**.
   Find the addresses in the Cloudflare dashboard under the Worker's
   **Domains** tab (Custom Domains and Routes). For workers.dev, the workflow creates
   `<name>-console`, bound to the relay Worker. Custom domains route both hostnames to
   one Worker with managed DNS/TLS.
4. [Install WindShare](../installation.md) from the matching release (or build from `main`
   when using **Deploy private relay (main source)**), then use your relay address:

   ```sh
   wind relay onboard https://<relay-address>
   wind share <path>
   ```

   Confirm the console address before sending your device name. Without a terminal prompt,
   pass `--trust-console https://<console-hostname>` after verifying the origin.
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

To upgrade with **Sync fork → Update branch**, open **Settings → Secrets and variables →
Actions → Variables** in your fork and set `CLOUDFLARE_AUTO_DEPLOY` to `release`.
Each push to the default branch `main` then checks the latest published release, even for
documentation changes. Releases that support the check skip unchanged Workers and can
repair the console or managed TURN separately. If the fork is current or a release appears after
the sync, run **Deploy private relay** manually with `version` empty.

Manual runs always redeploy. Selecting a `version` leaves automatic updates unchanged, so the
next eligible push may replace it. To stay on a release, unset `CLOUDFLARE_AUTO_DEPLOY` and
run **Deploy private relay** with `version` set to `vX.Y.Z`. Forks publishing their own releases
with `release.yml` can set `CLOUDFLARE_RELEASE_REPO` to `owner/repo`.

For custom builds, run **Deploy private relay (main source)** manually or set
`CLOUDFLARE_AUTO_DEPLOY` to `source` to build and deploy on relay or frontend source changes.
Replace the retired `CLOUDFLARE_AUTO_DEPLOY_MAIN=true` with `CLOUDFLARE_AUTO_DEPLOY=source`.

Release and source deployments share one queue. Manual rollbacks also wait for earlier runs.
Automatic source builds and releases with rollout checks skip deployment while the Worker or
its companion console splits traffic across versions. Finish the rollout before the next eligible
push, or deploy manually to replace it.

Deployments predating share record v8 and Access registration epochs cannot be
updated in place. The deployer checks the storage format before upload. Use a
new Worker name and unused routes for fresh `SHARES` and `ACCESS` namespaces.
To reuse names, retire the old deployment first, including the `-console` Worker
on workers.dev. Enroll devices again. Existing shares and keys do not carry over.

Keep the account, Worker name and both hostnames stable. Updates add `PAIRING` once and preserve
existing SQLite namespaces, device credentials and unexpired STOP receipts. Retry failed uploads
with the same settings. The deployer rejects foreign storage bindings.

Changing `WINDSHARE_OWNER_PASSWORD` and redeploying signs administrators out while keeping
client credentials valid. Revoke individual credentials in the console to block new shares.
Optionally stop that credential's existing shares on this relay; this also blocks RESUME.
Established direct transfers remain independent. Losing a client key requires enrolling again.

Switch `CLOUDFLARE_DEPLOYMENT_MODE` and rerun to move between `full` and `relay-only`.
Both modes retain access and share storage. The deployed service keeps running when
automatic updates are disabled. This deployment targets personal, light use within
Cloudflare's service quotas.
