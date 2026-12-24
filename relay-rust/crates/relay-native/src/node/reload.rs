use super::{
    AvailabilityChange, Configuration, Runtime, Settings, State, access::PreparedPolicy,
    budget::Limits, descriptor::InstalledIdentity, now, usage::Authority,
};
use crate::storage::budget::BudgetRecords;
use anyhow::{Context, Result, anyhow, ensure};
use std::{
    path::{Path, PathBuf},
    sync::{Arc, MutexGuard, atomic::Ordering},
    time::{Duration, Instant},
};
use windshare_relay_access::{Issuer, trust::Generation};

const SETTINGS_INTERVAL: Duration = Duration::from_secs(1);
const SUMMARY_INTERVAL: Duration = Duration::from_secs(60);

struct PreparedSettings<'a> {
    settings: Settings,
    budgets: BudgetRecords,
    controller: Option<Issuer>,
    access: Option<PreparedPolicy<'a>>,
}

impl Runtime {
    /// # Errors
    /// Rejects the whole update if configuration validation or persistence fails.
    pub fn update(&self, settings: Settings, timestamp: i64) -> Result<()> {
        let generations = settings.validate()?;
        let writer = self.lock_control()?;
        let result = self.apply_settings(settings, &generations, timestamp);
        drop(writer);
        result
    }

    pub(crate) fn has_local_contribution(&self) -> bool {
        self.local_contribution.get().is_some()
    }

    pub(crate) fn contribution_view(&self) -> Result<serde_json::Value> {
        self.local_contribution
            .get()
            .ok_or_else(|| anyhow!("local contribution policy is unavailable"))?
            .view()
    }

    /// Merges, persists, and immediately publishes partial self-hosted contribution
    /// policy changes, serialized against `node.json` reloads without re-reading the file.
    pub(crate) fn update_contribution(
        &self,
        changes: super::contribution::PolicyChanges,
        timestamp: i64,
    ) -> Result<super::contribution::Policy> {
        changes.validate()?;
        let local = self
            .local_contribution
            .get()
            .ok_or_else(|| anyhow!("local contribution policy is unavailable"))?;
        let writer = self.lock_control()?;
        let previous = local.policy()?;
        let policy = changes.apply_to(previous);
        policy.validate()?;
        let mut settings = self
            .state
            .lock()
            .map_err(|_| anyhow!("node state poisoned"))?
            .settings
            .clone();
        ensure!(
            settings.authority.is_none(),
            "local contribution policy is unavailable with an accounting authority"
        );
        policy.apply_to(&mut settings);
        let effective_daily_bytes = settings.contribution.daily_bytes;
        let effective_bytes_per_second = settings.contribution.bytes_per_second;
        let generations = settings.validate()?;
        self.commit_settings(settings, &generations, Some(policy), timestamp)?;
        drop(writer);
        tracing::info!(
            event = "contribution_policy_changed",
            timestamp,
            ?changes,
            previous_enabled = previous.enabled,
            enabled = policy.enabled,
            daily_bytes = policy.daily_bytes,
            effective_daily_bytes,
            connections = policy.connections,
            public_bytes_per_second = policy.bytes_per_second,
            effective_bytes_per_second,
            host_uplink = policy.host_uplink,
        );
        Ok(policy)
    }

    #[cfg(test)]
    pub(crate) fn set_contribution(
        &self,
        policy: super::contribution::Policy,
        timestamp: i64,
    ) -> Result<()> {
        self.update_contribution(policy.into(), timestamp)?;
        Ok(())
    }

    // The caller holds the control writer until publication, so quota reservations
    // and authority responses cannot supersede either half of this transition.
    pub(super) fn apply_settings(
        &self,
        mut settings: Settings,
        generations: &[Generation],
        timestamp: i64,
    ) -> Result<()> {
        if settings.authority.is_none()
            && let Some(local) = self.local_contribution.get()
        {
            local.apply(&mut settings)?;
            settings.validate()?;
        } else if settings.authority.is_some() {
            settings.contribution.daily_bytes = settings.ceiling.daily_bytes;
            settings.access.public_connections = settings.ceiling.connections.unwrap_or(usize::MAX);
        }
        self.commit_settings(settings, generations, None, timestamp)
    }

    fn commit_settings(
        &self,
        settings: Settings,
        generations: &[Generation],
        contribution: Option<super::contribution::Policy>,
        timestamp: i64,
    ) -> Result<()> {
        ensure!(
            self.reporting_authority
                .get()
                .is_none_or(|authority| *authority == settings.authority),
            "changing the accounting authority requires a node restart"
        );
        let controller = settings
            .authority
            .as_ref()
            .map(Authority::issuer)
            .transpose()?;

        let state = self
            .state
            .lock()
            .map_err(|_| anyhow!("node state poisoned"))?;
        let budgets = state
            .budgets
            .rollover(Limits::configured(&settings), timestamp)?;
        ensure!(
            (budgets.is_empty() && contribution.is_none()) || state.control.is_some(),
            "missing persistent relay ledger"
        );
        let store = state.control.clone();
        drop(state);
        let owner = self.identity.get().map(InstalledIdentity::owner);

        let mut policy = settings.access.clone();
        if let Some(owner) = owner {
            policy.owner_principals.push(owner.principal);
            policy.credentials.push(owner);
        }
        let policy = Some(policy).filter(|policy| !self.access.policy_matches(policy));
        let generations = if policy.is_some() { generations } else { &[] };
        let prepare_access = |records| {
            policy
                .map(|policy| self.access.prepare_policy(policy, records))
                .transpose()
        };
        let access = match store {
            Some(store) => store
                .persist_node_settings(budgets, generations, contribution, prepare_access)
                .context("persisting node settings")?,
            None => prepare_access(generations.iter().copied().map(Into::into).collect())?,
        };

        self.publish_settings(
            PreparedSettings {
                settings,
                budgets,
                controller,
                access,
            },
            timestamp,
        );
        Ok(())
    }

    fn publish_settings(&self, prepared: PreparedSettings<'_>, timestamp: i64) {
        let PreparedSettings {
            settings,
            budgets,
            controller,
            access,
        } = prepared;
        let mut state = self.state.lock().expect("node state");
        let changed = state.settings != settings;
        let was_public_exhausted = state.budgets.public_exhausted(&state.settings, timestamp);
        let preempt_public = self.has_local_contribution()
            && settings.services.relay
            && settings.access.contributing
            && settings.authority.is_none();
        let (publication, availability) = self.governor.publish_capacity(
            settings.ceiling.bytes_per_second,
            settings.contribution.bytes_per_second,
            settings.host_uplink,
            preempt_public,
            || {
                state.budgets.advance(budgets);
                state.settings = settings;
                let publication = self.access.publish_policy(controller, access);
                let availability = self.refresh_availability(&mut state, timestamp);
                self.services
                    .store(state.settings.services.to_bits(), Ordering::Release);
                self.has_budgets.store(
                    state.settings.relay_budget.is_some()
                        || state.settings.contribution.daily_bytes.is_some(),
                    Ordering::Release,
                );
                self.schedule_rollover(&state);
                self.bump_descriptor_revision();
                (publication, availability)
            },
        );
        let bootstrap_nodes_changed = self.bootstrap_nodes.send_if_modified(|current| {
            if current.as_ref() == state.settings.bootstrap_nodes.as_slice() {
                false
            } else {
                *current = Arc::from(state.settings.bootstrap_nodes.as_slice());
                true
            }
        });
        let public_just_exhausted =
            !was_public_exhausted && state.budgets.public_exhausted(&state.settings, timestamp);
        if changed {
            tracing::info!(
                event = "node_settings_changed",
                timestamp,
                zone = state.settings.zone,
                capacity_bytes_per_second = state.settings.ceiling.bytes_per_second,
                monthly_relay_bytes = state.settings.relay_budget.map(|budget| budget.bytes),
                public_daily_bytes = state.settings.contribution.daily_bytes,
                public_bytes_per_second = state.settings.contribution.bytes_per_second,
                contributing = state.settings.access.contributing,
                relay_enabled = state.settings.services.relay,
                stun_enabled = state.settings.services.stun,
                bootstrap_nodes = state.settings.bootstrap_nodes.len(),
                bootstrap_nodes_changed,
                access_changed = publication.changed,
            );
        }
        // Track the active unpaced state independently of `changed` so initial
        // default settings still warn once without repeating on every 1s reload.
        // Public pacing alone still governs non-owner traffic even without a node rate,
        // and self-hosted nodes intentionally default to uncapped public egress with
        // dynamic owner preemption rather than a static public rate cap.
        let unpaced_relay = state.settings.services.relay
            && state.settings.ceiling.bytes_per_second.is_none()
            && state.settings.contribution.bytes_per_second.is_none()
            && !self.has_local_contribution();
        let unpaced_warning = (unpaced_relay && !state.unpaced_relay_warned).then(|| {
            (
                self.identity.get().map(|identity| identity.id().to_owned()),
                state.settings.zone.clone(),
            )
        });
        let ceiling = state.settings.ceiling;
        let relay_budget = state.settings.relay_budget;
        state.unpaced_relay_warned = unpaced_relay;
        drop(state);
        availability.log();
        if let Some(local) = self.local_contribution.get() {
            local.record_node(ceiling, relay_budget);
        }
        if let Some((node_id, zone)) = unpaced_warning {
            tracing::warn!(
                event = "relay_pacing_disabled",
                timestamp,
                node_id = node_id.as_deref(),
                %zone,
                "relay enabled without a public bandwidth limit; fair scheduling and priority pacing are bypassed"
            );
        }
        if publication.changed || public_just_exhausted {
            self.access.notify_policy_changed();
        }
    }

    fn refresh_availability(&self, state: &mut State, timestamp: i64) -> AvailabilityChange {
        let exhausted = state.budgets.node_remaining(&state.settings) == 0;
        if !state.settings.services.relay || exhausted || state.storage_failed {
            self.revoke(
                state,
                if exhausted {
                    "budget_exhausted"
                } else {
                    "service_disabled"
                },
            )
        } else if state.unavailable {
            state.unavailable = false;
            self.unavailable.store(false, Ordering::Release);
            self.bump_descriptor_revision();
            AvailabilityChange::Available { timestamp }
        } else {
            AvailabilityChange::Unchanged
        }
    }

    // Rolls over active billing/daily windows without re-verifying issuer
    // certificates or locking the governor when settings have not changed.
    fn rollover_budgets(&self, timestamp: i64) -> Result<()> {
        if timestamp < self.next_rollover.load(Ordering::Acquire) {
            return Ok(());
        }
        let _writer = self.lock_control()?;
        let state = self
            .state
            .lock()
            .map_err(|_| anyhow!("node state poisoned"))?;
        let limits = Limits::configured(&state.settings);
        self.rollover_locked(state, limits, timestamp)
    }

    // Both callers hold the control writer through publication. Socket polls
    // can still spend current credit while a different ledger is persisted.
    pub(super) fn rollover_locked(
        &self,
        state: MutexGuard<'_, State>,
        limits: Limits,
        timestamp: i64,
    ) -> Result<()> {
        let budgets = state.budgets.rollover(limits, timestamp)?;
        if budgets.is_empty() {
            self.schedule_rollover(&state);
            return Ok(());
        }
        let store = state
            .control
            .clone()
            .ok_or_else(|| anyhow!("missing persistent relay ledger"))?;
        drop(state);
        store.persist_budgets(budgets)
            .inspect_err(|error| {
                tracing::error!(event = "relay_budget_rollover_failed", timestamp,
                    monthly = budgets.monthly.is_some(), public_daily = budgets.public_daily.is_some(), %error);
            })
            .context("persisting rolled-over relay budgets")?;

        let mut state = self.state.lock().expect("node state");
        state.budgets.advance(budgets);
        let availability = self.refresh_availability(&mut state, timestamp);
        self.schedule_rollover(&state);
        self.bump_descriptor_revision();
        drop(state);
        availability.log();
        Ok(())
    }

    fn schedule_rollover(&self, state: &State) {
        // Owner writes can advance just the month while the public day is still due.
        self.next_rollover.store(
            state
                .budgets
                .next_rollover(Limits::configured(&state.settings)),
            Ordering::Release,
        );
    }

    fn refresh_settings(&self, path: Option<&Path>, timestamp: i64) -> Result<()> {
        let Some(path) = path else {
            return self.rollover_budgets(timestamp);
        };
        let raw = match std::fs::read(path) {
            Ok(raw) => raw,
            Err(error) => {
                if let Err(rollover) = self.rollover_budgets(timestamp) {
                    tracing::warn!(event = "node_active_settings_refresh_failed", timestamp, %rollover);
                }
                return Err(error.into());
            }
        };
        let unchanged = self
            .last_config_bytes
            .lock()
            .expect("config cache")
            .as_deref()
            == Some(raw.as_slice());
        if unchanged {
            return self.rollover_budgets(timestamp);
        }
        let result = Configuration::read_bytes(path, &raw)
            .and_then(|config| self.update(config.node, timestamp));
        if result.is_ok() {
            *self.last_config_bytes.lock().expect("config cache") = Some(raw);
            return Ok(());
        }
        // A rejected file must not freeze the active ledger at the end of its month.
        if let Err(error) = self.rollover_budgets(timestamp) {
            tracing::warn!(event = "node_active_settings_refresh_failed", timestamp, %error);
        }
        result
    }

    fn log_load_summary(&self) {
        let registrations = self.metrics.registrations().summary();
        let idle = registrations.idle;
        let first = registrations.first_activations;
        let repeat = registrations.repeat_activations;
        tracing::info!(
            event = "node_load_summary",
            summary = ?self.snapshot(),
            published_registrations = registrations.published,
            idle_registrations = idle.total,
            idle_registrations_ge_6m = idle.m6,
            idle_registrations_ge_10m = idle.m10,
            idle_registrations_ge_1h = idle.h1,
            idle_registrations_ge_6h = idle.h6,
            idle_registrations_ge_24h = idle.h24,
            idle_registrations_ge_72h = idle.h72,
            idle_registrations_ge_96h = idle.h96,
            first_activations_total = first.total,
            first_activations_after_6m_total = first.m6,
            first_activations_after_10m_total = first.m10,
            first_activations_after_1h_total = first.h1,
            first_activations_after_6h_total = first.h6,
            first_activations_after_24h_total = first.h24,
            first_activations_after_72h_total = first.h72,
            first_activations_after_96h_total = first.h96,
            repeat_activations_total = repeat.total,
            repeat_activations_after_6m_total = repeat.m6,
            repeat_activations_after_10m_total = repeat.m10,
            repeat_activations_after_1h_total = repeat.h1,
            repeat_activations_after_6h_total = repeat.h6,
            repeat_activations_after_24h_total = repeat.h24,
            repeat_activations_after_72h_total = repeat.h72,
            repeat_activations_after_96h_total = repeat.h96,
        );
    }

    pub(crate) async fn maintain(&self, path: Option<PathBuf>) {
        let mut tick = tokio::time::interval(SETTINGS_INTERVAL);
        let mut summary = Instant::now();
        loop {
            tick.tick().await;
            let timestamp = now();
            if summary.elapsed() >= SUMMARY_INTERVAL {
                // Prune expired quota entries periodically even while the governor sleeps idle.
                self.access.expire_quotas(timestamp.unsigned_abs()).log();
                self.log_load_summary();
                summary = Instant::now();
            }
            if path.is_none() && timestamp < self.next_rollover.load(Ordering::Acquire) {
                continue;
            }
            let runtime = self.clone();
            let path = path.clone();
            let result = tokio::task::spawn_blocking(move || {
                runtime.refresh_settings(path.as_deref(), timestamp)
            })
            .await;
            if !matches!(result, Ok(Ok(()))) {
                tracing::warn!(event = "node_settings_refresh_failed", ?result);
            }
        }
    }
}

#[cfg(test)]
#[path = "reload_tests.rs"]
mod tests;
