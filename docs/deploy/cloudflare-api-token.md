# Creating CLOUDFLARE_API_TOKEN

**Managed TURN is enabled by default for `full` and `relay-only` deployments.** Enable Realtime TURN on the account and include **Account / Cloudflare Calls / Edit** in the deployment token. Without Calls access, the relay and frontend still deploy while managed TURN is skipped. Cloudflare includes 1,000 GB of monthly egress per account shared with Realtime SFU, then charges US$0.05/GB ([Cloudflare pricing](https://developers.cloudflare.com/realtime/sfu/platform/pricing/)). Pausing managed TURN in the console stops new credentials (existing ones expire within 30 minutes). Set the `CLOUDFLARE_TURN_ENABLED` Actions variable to `false` and redeploy to remove the binding and deployment-owned key.

This API token authorizes GitHub Actions to deploy a WindShare relay to your Cloudflare account. Everything takes place in your browser—no local tools or commands are required.

Before you start, make sure you have a Cloudflare account and your own WindShare GitHub repository (typically a fork). If you plan to use a custom domain, it must already be added to the same Cloudflare account with status **Active**.

## 1. Open the token creation page

1. Sign in and open the [Cloudflare User API Tokens page](https://dash.cloudflare.com/profile/api-tokens) (or click your profile icon in the top-right corner and go to **My Profile → API Tokens**).
2. Click **Create Token**.
3. Under **Custom token**, click **Get started**.
4. Enter `WindShare GitHub Actions` as the **Token name** so you can recognize it later.

This name is only a label in Cloudflare; the GitHub Actions secret name set later must be `CLOUDFLARE_API_TOKEN`. See [Cloudflare's token creation guide](https://developers.cloudflare.com/fundamentals/api/get-started/create-token/) for reference.

## 2. Select permissions

Under **Permissions**, select the three dropdowns from left to right on each row:

| When needed | Scope | Permission | Access |
|---|---|---|---|
| Always | Account | Workers | Admin |
| Default (managed TURN) | Account | Cloudflare Calls | Edit |
| Custom domain | Zone | Workers Routes | Edit |
| Custom domain | Zone | Zone | Read |

- Using a Cloudflare `*.workers.dev` address: add the first two Account permissions (omit **Cloudflare Calls / Edit** only when disabling managed TURN with `CLOUDFLARE_TURN_ENABLED=false` or deploying `frontend` mode).
- Using a custom domain (for example, `relay.example.com`): click **Add more** and add the two Zone permissions as well.

The first deployment creates the Worker, which requires **Account / Workers / Admin** (`Workers Scripts / Edit` is not equivalent for initial creation). This grants Worker admin access across the selected account. Custom domains also require route write access on the target zone—see [Cloudflare Workers authorization](https://developers.cloudflare.com/workers/authorization/workers/). **Zone / Zone / Read** lets the deployment script verify zone ownership before deploying.

## 3. Select account and zone scope

Under **Account Resources**:

1. Keep **Include** on the left.
2. Change **All accounts** to the Cloudflare account where you want to deploy the relay.

If you are using a custom domain, **Zone Resources** also appears:

1. Select **Include → Specific zone**.
2. Pick your domain from the dropdown, such as `example.com`.

Choose the Cloudflare zone name itself—for `relay.example.com`, select **`example.com`**, not the full relay hostname. If **Zone Resources** is not shown, verify that you added the two Zone permissions in the previous step.

Remaining options:

- **Client IP Address Filtering**: leave empty. GitHub Actions runs on cloud runners, so restricting by your own IP address will block deployments.
- **TTL**: leave the default for initial setup. If you set an expiration date, rotate the token in GitHub before it expires to keep deployments and upgrades working.

## 4. Create and copy the token

1. Click **Continue to summary**.
2. Review the account and permissions. With managed TURN enabled and a custom domain, the summary should look similar to:

   ```text
   Your Cloudflare Account - Workers:Admin, Cloudflare Calls:Edit
     └─ example.com - Workers Routes:Edit, Zone:Read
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
| Deployment reports insufficient permissions or HTTP 401 / 403 | Verify the token was copied completely, has not expired, and has the permissions and account scope listed above (plus zone scope for custom domains). |
| Closed the page before saving the token | Create a new token in Cloudflare, then edit `CLOUDFLARE_API_TOKEN` in GitHub Secrets and save the new value. |

The Cloudflare API token is only used for deployment and is separate from WindShare relay client credentials. Updating this GitHub secret does not change relay credentials or require re-enrolling clients, and routine redeployments or upgrades do not require creating a new token.
