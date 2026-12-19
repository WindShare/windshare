use crate::{
    Authority, Environment, Fault, RegistrationMode, Settings, SettingsChanges, Store,
    accounts::ALLOWANCE_POLICY_VERSION_KEY, store::save,
};
use anyhow::{Result, anyhow, ensure};
use serde::{Deserialize, Serialize};
use windshare_relay_access::blocks::BlockEntry;

pub mod public_mail;
use public_mail::{MailFailure, MailReadiness};

#[derive(Debug, Serialize)]
pub struct PolicySnapshot {
    pub settings: Settings,
    pub account_count: u64,
    pub registration_mode: RegistrationMode,
    pub email_threshold: u64,
    pub mail: MailReadiness,
    pub last_mail_failure: Option<MailFailure>,
}

const MAX_CONSOLE_REVIEWS: usize = 1000;
const MIN_DAILY_PRIORITY_SECONDS: u64 = 60;
#[derive(Clone, Copy, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum Block {
    Share { id: [u8; 12], blocked: bool },
    Account { id: [u8; 16], blocked: bool },
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct MilestoneReview {
    pub count: u64,
    pub reached_at: u64,
}

impl<R: Store, E: Environment> Authority<R, E> {
    fn policy_snapshot(&mut self, settings: Settings) -> Result<PolicySnapshot> {
        let account_count = self.account_count()?;
        let (mail, last_mail_failure) = self.mail_snapshot()?;
        Ok(PolicySnapshot {
            registration_mode: settings.registration.mode(account_count),
            settings,
            account_count,
            email_threshold: crate::model::EMAIL_REGISTRATION_THRESHOLD,
            mail,
            last_mail_failure,
        })
    }

    /// # Errors
    /// Requires a live administrator session and a valid registration policy.
    pub fn update_settings(
        &mut self,
        session: &str,
        changes: &SettingsChanges,
    ) -> Result<PolicySnapshot> {
        self.require_admin(session)?;
        let current = self.settings()?;
        let settings = changes.apply_to(&current);
        ensure!(
            (16..=30).contains(&settings.pow_bits)
                && settings.daily_bytes > 0
                && (MIN_DAILY_PRIORITY_SECONDS..=windshare_relay_access::entitlement::DAY_SECONDS)
                    .contains(&settings.daily_priority_seconds)
                && settings.source_rate.burst > 0
                && settings.source_rate.refill_seconds > 0
                && settings.global_rate.burst > 0
                && settings.global_rate.refill_seconds > 0,
            Fault::Invalid
        );
        let policy = self.policy_snapshot(settings)?;
        // Also guard switching back to the count policy after the threshold.
        // Unrelated quota edits must remain possible during a mail outage.
        ensure!(
            changes.registration.is_none()
                || policy.registration_mode != RegistrationMode::Email
                || policy.mail.permits_registration(),
            Fault::PublicMailRequired
        );
        let settings = &policy.settings;
        if settings != &current {
            save(&mut self.store, "settings", settings)?;
            if settings.daily_bytes != current.daily_bytes
                || settings.daily_priority_seconds != current.daily_priority_seconds
            {
                let next_version = self
                    .allowance_policy_version()?
                    .checked_add(1)
                    .ok_or_else(|| anyhow!("entitlement version exhausted"))?;
                save(&mut self.store, ALLOWANCE_POLICY_VERSION_KEY, &next_version)?;
            }
            tracing::info!(
                event = "authority_policy_changed",
                ?changes,
                policy = ?settings.registration,
                mode = ?policy.registration_mode,
                account_count = policy.account_count,
                pow_bits = settings.pow_bits
            );
        }
        Ok(policy)
    }
    /// # Errors
    /// Requires a live administrator session and a nonzero target identity.
    pub fn block(&mut self, session: &str, block: Block) -> Result<()> {
        self.require_admin(session)?;
        let (entry, blocked) = match block {
            Block::Share { id, blocked } => {
                ensure!(id != [0; 12], Fault::Invalid);
                (BlockEntry::Share(id), blocked)
            }
            Block::Account { id, blocked } => {
                ensure!(id != [0; 16], Fault::Invalid);
                (BlockEntry::Account(id), blocked)
            }
        };
        if self.set_block(entry, blocked)? {
            match entry {
                BlockEntry::Share(share) => {
                    tracing::warn!(
                        event = "access_block_changed",
                        kind = "share",
                        ?share,
                        blocked
                    );
                }
                BlockEntry::Account(account) => {
                    tracing::warn!(
                        event = "access_block_changed",
                        kind = "account",
                        ?account,
                        blocked
                    );
                }
            }
        }
        Ok(())
    }

    fn reviews(&self) -> Result<Vec<MilestoneReview>> {
        let mut reviews = self
            .store
            .scan("review/", Some(MAX_CONSOLE_REVIEWS))?
            .into_iter()
            .filter_map(|(record, value)| {
                let count = record.strip_prefix("review/")?.parse::<u64>().ok()?;
                Some(
                    serde_json::from_str::<u64>(&value)
                        .map(|reached_at| MilestoneReview { count, reached_at }),
                )
            })
            .collect::<std::result::Result<Vec<_>, _>>()?;
        reviews.sort_unstable_by_key(|review| review.count);
        Ok(reviews)
    }

    /// Marks a registration milestone review as acknowledged and returns the remaining ones.
    ///
    /// # Errors
    /// Requires a live administrator session and a positive milestone count.
    pub fn dismiss_review(&mut self, session: &str, count: u64) -> Result<Vec<MilestoneReview>> {
        self.require_admin(session)?;
        ensure!(count > 0, Fault::Invalid);
        self.store.delete(&format!("review/{count}"))?;
        tracing::info!(event = "authority_milestone_review_dismissed", count);
        self.reviews()
    }

    /// # Errors
    /// Requires a live administrator session and readable persistent records.
    pub fn console(&mut self, session: &str) -> Result<serde_json::Value> {
        self.require_admin(session)?;
        let reviews = self.reviews()?;
        let mut snapshot = serde_json::to_value(self.policy_snapshot(self.settings()?)?)?;
        snapshot["username"] = serde_json::to_value(self.administrator_username()?)?;
        snapshot["reviews"] = serde_json::to_value(reviews)?;
        snapshot["node_page"] = serde_json::to_value(self.node_page(None)?)?;
        snapshot["blocks"] = serde_json::to_value(self.blocks()?)?;
        Ok(snapshot)
    }
}
