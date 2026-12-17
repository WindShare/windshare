# Creating CLOUDFLARE_API_TOKEN

**Managed TURN is enabled by default for `full` and `relay-only` deployments.** Enable Realtime TURN on the account and include **Account / Cloudflare Realtime / Edit** (formerly *Cloudflare Calls*) in the deployment token. Without Realtime access, the relay and frontend still deploy while managed TURN is skipped. Cloudflare includes 1,000 GB of monthly egress per account shared with Realtime SFU, then charges US$0.05/GB ([Cloudflare pricing](https://developers.cloudflare.com/realtime/sfu/platform/pricing/)). Pausing managed TURN in the console stops new credentials (existing ones expire within 30 minutes). Set the `CLOUDFLARE_TURN_ENABLED` Actions variable to `false` and redeploy to remove the binding and deployment-owned key.

This API token authorizes GitHub Actions to deploy a WindShare relay to your Cloudflare account. Everything takes place in your browser—no local tools or commands are required.

Before you start, make sure you have a Cloudflare account and your own WindShare GitHub repository (typically a fork). If you plan to use a custom domain, it must already be added to the same Cloudflare account with status **Active**.

## 1. Open the token creation page

1. Sign in and open the [Cloudflare User API Tokens page](https://dash.cloudflare.com/profile/api-tokens) (or open the top-right user menu and go to **Settings → API Credentials → API Tokens**). Account-owned tokens (**Manage Account → Settings → Account API Tokens**) work with the same permissions.
2. Click **Create Token**.
3. Enter `WindShare GitHub Actions` as the **Token name** so you can recognize it later.

This name is only a label in Cloudflare; the GitHub Actions secret name set later must be `CLOUDFLARE_API_TOKEN`. See [Cloudflare's token creation guide](https://developers.cloudflare.com/fundamentals/api/get-started/create-token/) for reference.

## 2. Add the Account policy

Under **Policies**:

1. Click **Start from scratch (Custom)** and choose **Start with an Account policy**.
2. Keep **Include**, and change **All accounts** to the Cloudflare account where you want to deploy the relay.
3. Select these permissions (use the search box to find them quickly):

   | When needed | Category | Permission | Access |
   |---|---|---|---|
   | Always | Developer Platform | Workers | Admin |
   | Default (managed TURN) | Media | Cloudflare Realtime | Edit |

- Omit **Cloudflare Realtime / Edit** only when disabling managed TURN with `CLOUDFLARE_TURN_ENABLED=false` or deploying `frontend` mode. (Older Cloudflare views or permission descriptions may refer to it as *Cloudflare Calls* or *Calls Write*.)
- The first deployment creates the Worker, which requires **Workers / Admin** (`Workers Scripts / Edit` is not equivalent for initial creation). This grants Worker admin access across the selected account.

## 3. Add the Zone policy (custom domain only)

Skip this section if you are deploying to `*.workers.dev`.

1. Click **Add new policy** and choose **Add new Zone policy**.
2. Set the resource rule to **Include → Specific zone**, then select your domain from the dropdown (for `relay.example.com`, select **`example.com`**, not the full relay hostname).
3. Select these permissions:

   | Category | Permission | Access |
   |---|---|---|
   | Developer Platform | Workers Routes | Edit |
   | DNS & Zones | Zone | Read |

Custom domains require route write access on the target zone—see [Cloudflare Workers authorization](https://developers.cloudflare.com/workers/authorization/workers/). **Zone / Read** lets the deployment script verify zone ownership before deploying.

Remaining options:

- **Token expiration**: leave **No expiration** for initial setup. If you set an expiration date, rotate the token in GitHub before it expires to keep deployments and upgrades working.
- **Client IP Address Filtering**: leave empty. GitHub Actions runs on cloud runners, so restricting by your own IP address will block deployments.

## 4. Create and copy the token

1. Click **Continue to summary**.
2. Review the policies and permissions. With managed TURN enabled and a custom domain, the summary should look similar to:

   ```text
   Entire Your Cloudflare Account account
     Workers: Admin
     Cloudflare Realtime: Edit

   example.com in Your Cloudflare Account
     Workers Routes: Edit
     Zone: Read
   ```

3. Click **Create Token**.
4. Copy the generated token string from the confirmation page and keep the tab open while completing the next step.

**The token is shown only once.** Copy only the token value itself—not the sample `curl` command below it, and without `Bearer` or quotes. Store it directly in the GitHub Actions secret in the next step; never commit it to source code or paste it into issues.

## 5. Save the token to your GitHub repository

1. Open **your own WindShare repository** in a new tab. If you forked the repository, verify that your username or organization appears in the top-left corner.
2. Open the repository's **Settings** tab.
3. In the left sidebar, go to **Secrets and variables → Actions**.
4. Stay on the **Secrets** tab and click **New repository secret**.
5. Fill in the fields:

   | Field | Value |
   |---|---|
   | **Name** | `CLOUDFLARE_API_TOKEN` |
   | **Secret** | The token string copied from Cloudflare |

6. Click **Add secret**.

Once saved, `CLOUDFLARE_API_TOKEN` appears under **Repository secrets** (its value is hidden by design). Make sure it is stored under **Secrets**, not **Variables**. See [GitHub's documentation on creating repository secrets](https://docs.github.com/en/actions/how-tos/write-workflows/choose-what-workflows-do/use-secrets#creating-secrets-for-a-repository) if needed.

## 6. Continue deployment

Add the remaining repository secrets listed in the [deployment guide](cloudflare-relay.md#first-deployment). Both the receiver frontend and relay are deployed by default; to deploy only the relay, set the `CLOUDFLARE_DEPLOYMENT_MODE` Actions variable to `relay-only`.

For first-time deployment or upgrading to a published release, open **Actions → Deploy private relay → Run workflow** and click **Run workflow** to deploy the latest prebuilt release (no fork sync needed; you can also enter `vX.Y.Z` in `version` to pin or roll back).

To build from your fork's `main` branch or enable automatic deployment on push, see [Updates and access management](cloudflare-relay.md#updates-and-access-management).

## Troubleshooting

| Symptom | Resolution |
|---|---|
| No **Settings** tab or cannot add a secret in GitHub | Confirm you are viewing your own repository with an account that has repository admin access. |
| Deployment reports insufficient permissions or HTTP 401 / 403 | Verify the token was copied completely, has not expired, and has the account policy listed above (plus the zone policy for custom domains). |
| Closed the page before saving the token | Create a new token in Cloudflare, then edit `CLOUDFLARE_API_TOKEN` in GitHub Secrets and save the new value. |

The Cloudflare API token is only used for deployment and is separate from WindShare relay client credentials. Updating this GitHub secret does not change relay credentials or require re-enrolling clients, and routine redeployments or upgrades do not require creating a new token.
