//! Node-local observations stay independent of the signed authority report.
use super::Runtime;
use crate::storage::Database;

impl Runtime {
    pub(super) async fn report_load(&self) {
        if !tracing::enabled!(tracing::Level::INFO) {
            return;
        }
        // Maintenance shares the listener's select loop. Keep inventory scans
        // off that loop and await completion so slow logging cannot pile up.
        let node = self.clone();
        if let Err(error) = tokio::task::spawn_blocking(move || node.log_load_summary()).await {
            tracing::warn!(event = "node_load_summary_failed", %error);
        }
    }

    fn log_load_summary(&self) {
        let store = self.state.lock().expect("node state").control.clone();
        let durable = store.as_ref().map_or_default(Database::resident_inventory);
        let residents = self.access.resident_load(durable);
        let summary = self.snapshot();
        let connections = summary.connections.as_ref();
        let public = connections.and_then(|c| c.public.as_ref());
        let registrations = self.metrics.registrations().summary();
        let idle = registrations.idle;
        let first = registrations.first_activations;
        let repeat = registrations.repeat_activations;
        tracing::info!(
            event = "node_load_summary",
            ?summary,
            resident_shares = residents.total(),
            resident_limit = residents.limit,
            resident_standard_limit = residents.standard_limit,
            resident_anonymous_limit = residents.anonymous_limit,
            resident_owner = residents.owner,
            resident_account = residents.account,
            resident_anonymous = residents.anonymous,
            resident_credential = residents.credential,
            resident_public = residents.public(),
            sender_connections = connections.map(|c| c.senders.in_use),
            sender_limit = connections.map(|c| c.senders.limit),
            sender_standard_limit = connections.map(|c| c.senders.standard_limit),
            sender_anonymous_limit = connections.map(|c| c.senders.anonymous_limit),
            sender_refusals_total = connections.map(|c| c.senders.refusals),
            receiver_connections = connections.map(|c| c.receivers.in_use),
            receiver_limit = connections.map(|c| c.receivers.limit),
            receiver_standard_limit = connections.map(|c| c.receivers.standard_limit),
            receiver_anonymous_limit = connections.map(|c| c.receivers.anonymous_limit),
            receiver_refusals_total = connections.map(|c| c.receivers.refusals),
            control_connections = connections.map(|c| c.controls.in_use),
            control_limit = connections.map(|c| c.controls.limit),
            control_standard_limit = connections.map(|c| c.controls.standard_limit),
            control_anonymous_limit = connections.map(|c| c.controls.anonymous_limit),
            control_refusals_total = connections.map(|c| c.controls.refusals),
            attempt_rate_refusals_total = connections.and_then(|c| c.attempt_rate_refusals),
            public_senders = public.map(|p| p.senders),
            public_receivers = public.map(|p| p.receivers),
            public_connection_limit = public.map(|p| p.limit),
            public_sender_limit = public.map(|p| p.sender_limit),
            public_sender_threshold =
                public.map(|p| p.sender_limit.min(p.limit.saturating_sub(p.receivers))),
            public_connection_refusals_total = public.map(|p| p.refusals),
            active_sessions = summary.active_sessions,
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
}

#[cfg(test)]
#[path = "load_tests.rs"]
mod tests;
