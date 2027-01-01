//! Node-local observations stay independent of the signed authority report.
use super::{Runtime, idle::IdleByTier};
use crate::{
    connection::load::{PoolSnapshot, PublicSnapshot},
    storage::Database,
};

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
        let registrations = self.metrics.registrations().summary();
        let mut by_tier = IdleByTier::default();
        let residents = self.access.resident_load(durable, |share, tier| {
            by_tier.observe(&registrations, share, tier);
        });
        let summary = self.snapshot();
        let lifecycle = self.metrics.lifecycle();
        let connections = summary.connections.as_ref();
        let senders = connections.map(|c| &c.senders);
        let receivers = connections.map(|c| &c.receivers);
        let controls = connections.map(|c| &c.controls);
        let public = connections.and_then(|c| c.public.as_ref());
        let idle = registrations.idle;
        let first = registrations.first_activations;
        let repeat = registrations.repeat_activations;
        tracing::info!(
            event = "node_load_summary",
            connections_ended_total = lifecycle.ended.get(),
            join_not_found_total = lifecycle.join_not_found.get(),
            connection_silent_total = lifecycle.silent.get(),
            connection_read_errors_total = lifecycle.read_errors.get(),
            connection_write_errors_total = lifecycle.write_errors.get(),
            connection_drain_expired_total = lifecycle.drain_expired.get(),
            active_sessions_disconnected_total = lifecycle.active_disconnected.get(),
            owner_detached_total = lifecycle.owner_detached.get(),
            owner_resumed_total = lifecycle.owner_resumed.get(),
            connection_details_suppressed_total = lifecycle.suppressed.get(),
            forwarded_bytes = summary.forwarded_bytes,
            wire_bytes = summary.wire_bytes,
            forwarding_nanoseconds = summary.forwarding_nanoseconds,
            completed_sessions = summary.completed_sessions,
            admission_refusals_total = summary.admission_refusals,
            queue_refusals_total = summary.queue_refusals,
            throughput_bytes_per_second_bounds = ?summary.throughput_bytes_per_second_bounds,
            throughput_sessions = ?summary.throughput_sessions,
            share_actor_refusals_total = summary.share_actor_refusals,
            resident_shares = residents.total(),
            resident_limit = residents.limit,
            resident_standard_limit = residents.standard_limit,
            resident_anonymous_limit = residents.anonymous_limit,
            resident_anonymous_source_limit = residents.anonymous_source_limit,
            resident_principal_limit = residents.principal_limit,
            resident_global_refusals_total = residents.refusals.global,
            resident_anonymous_source_refusals_total = residents.refusals.anonymous_source,
            resident_principal_refusals_total = residents.refusals.principal,
            resident_owner = residents.owner,
            resident_account = residents.account,
            resident_anonymous = residents.anonymous,
            resident_credential = residents.credential,
            resident_public = residents.public(),
            http_requests = connections.map(|c| c.http.in_use),
            http_request_limit = connections.map(|c| c.http.limit),
            http_request_refusals_total = connections.map(|c| c.http.refusals),
            sender_connections = senders.map(|p| p.in_use),
            sender_limit = senders.map(|p| p.global.limit),
            sender_standard_limit = senders.map(|p| p.global.standard_limit),
            sender_anonymous_limit = senders.map(|p| p.global.anonymous_limit),
            sender_source_limit = senders.map(|p| p.source.limit),
            sender_source_standard_limit = senders.map(|p| p.source.standard_limit),
            sender_source_anonymous_limit = senders.map(|p| p.source.anonymous_limit),
            sender_global_refusals_total = senders.map(|p| p.global.refusals),
            sender_source_refusals_total = senders.map(|p| p.source.refusals),
            sender_refusals_total = senders.map(PoolSnapshot::refusals),
            receiver_connections = receivers.map(|p| p.in_use),
            receiver_limit = receivers.map(|p| p.global.limit),
            receiver_standard_limit = receivers.map(|p| p.global.standard_limit),
            receiver_anonymous_limit = receivers.map(|p| p.global.anonymous_limit),
            receiver_source_limit = receivers.map(|p| p.source.limit),
            receiver_source_standard_limit = receivers.map(|p| p.source.standard_limit),
            receiver_source_anonymous_limit = receivers.map(|p| p.source.anonymous_limit),
            receiver_global_refusals_total = receivers.map(|p| p.global.refusals),
            receiver_source_refusals_total = receivers.map(|p| p.source.refusals),
            receiver_refusals_total = receivers.map(PoolSnapshot::refusals),
            control_connections = controls.map(|p| p.in_use),
            control_limit = controls.map(|p| p.global.limit),
            control_standard_limit = controls.map(|p| p.global.standard_limit),
            control_anonymous_limit = controls.map(|p| p.global.anonymous_limit),
            control_source_limit = controls.map(|p| p.source.limit),
            control_source_standard_limit = controls.map(|p| p.source.standard_limit),
            control_source_anonymous_limit = controls.map(|p| p.source.anonymous_limit),
            control_global_refusals_total = controls.map(|p| p.global.refusals),
            control_source_refusals_total = controls.map(|p| p.source.refusals),
            control_refusals_total = controls.map(PoolSnapshot::refusals),
            attempt_rate_refusals_total = connections.map(|c| c.attempt_rate_refusals),
            public_senders = public.map(|p| p.senders),
            public_receivers = public.map(|p| p.receivers),
            public_connection_limit = public.map(|p| p.limit),
            public_sender_limit = public.map(|p| p.sender_limit),
            public_sender_threshold = public.map(|p| p.sender_threshold),
            public_sender_refusals_total = public.map(|p| p.sender_refusals),
            public_receiver_refusals_total = public.map(|p| p.receiver_refusals),
            public_connection_refusals_total = public.map(PublicSnapshot::refusals),
            active_sessions = summary.active_sessions,
            published_registrations = registrations.published,
            idle_registrations = idle.total,
            idle_registrations_ge_6m = idle.m6,
            idle_registrations_ge_10m = idle.m10,
            idle_anonymous_ge_6m = by_tier.anonymous_m6,
            idle_anonymous_ge_10m = by_tier.anonymous_m10,
            idle_standard_ge_10m = by_tier.standard_m10,
            idle_owner_ge_10m = by_tier.owner_m10,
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
