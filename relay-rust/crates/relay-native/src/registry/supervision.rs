use super::{Attachments, Identity, Recovery, Registry};
use crate::{config::STORAGE_RETRY, generation::Exit, storage::Persistence};
use anyhow::Result;
use std::sync::{Arc, Weak};
use windshare_relay_core::{authority::StoredAuthority, lifecycle::Record};

impl Registry {
    pub(super) async fn finish(registry: Weak<Self>, previous: Identity, exit: Exit) {
        let Exit::Failed(recovery) = exit else {
            if let Some(registry) = registry.upgrade() {
                registry.remove_idle(previous);
            }
            return;
        };

        // A read failure is not evidence of vacancy. Retain the same slot
        // through retries, without keeping the server alive.
        while let Err(error) = Self::recover(&registry, previous, recovery).await {
            tracing::error!(event = "share_recovery_deferred", share = ?previous.share,
                incarnation = ?previous.incarnation, %error);
            tokio::time::sleep(STORAGE_RETRY).await;
        }
    }

    async fn recover(registry: &Weak<Self>, previous: Identity, recovery: Recovery) -> Result<()> {
        let store = {
            let Some(node) = registry.upgrade() else {
                return Ok(());
            };
            let actors = node.actors.lock().expect("registry");
            if !actors
                .get(&previous.share)
                .is_some_and(|handle| handle.generation.identity() == previous)
            {
                return Ok(());
            }
            drop(actors);
            node.store.clone()
        };
        // The old generation has joined its writers and transactions. Only now
        // can we tell an abandoned registration from a lost commit receipt.
        let authority = tokio::task::spawn_blocking(move || store.load(previous.share)).await??;
        if let Some(node) = registry.upgrade() {
            node.reconcile(previous, recovery, authority)?;
        }
        Ok(())
    }

    fn remove_idle(&self, previous: Identity) {
        let mut actors = self.actors.lock().expect("registry");
        if actors
            .get(&previous.share)
            .is_some_and(|handle| handle.generation.identity() == previous)
        {
            actors.remove(&previous.share);
        }
    }

    fn reconcile(
        self: &Arc<Self>,
        previous: Identity,
        recovery: Recovery,
        authority: Option<StoredAuthority>,
    ) -> Result<()> {
        let share = previous.share;
        let mut actors = self.actors.lock().expect("registry");
        // Shutdown takes the entire map before cancelling tasks. A late load
        // may never resurrect a removed slot or replace a newer incarnation.
        let Some(slot) = actors
            .get_mut(&share)
            .filter(|handle| handle.generation.identity() == previous)
        else {
            return Ok(());
        };
        let Some(authority) = authority.filter(|row| !matches!(row.record(), Record::Stopped(_)))
        else {
            actors.remove(&share);
            tracing::debug!(event = "share_recovery_vacant", ?share, incarnation = ?previous.incarnation);
            return Ok(());
        };
        // Reuse the startup path: detach an orphaned publisher into grace, keep
        // an existing deadline, or finish STOP even if no socket ever returns.
        *slot = self.spawn(share, recovery, Attachments::default(), |startup| {
            startup.restore(Some(authority))
        })?;
        tracing::info!(event = "share_recovered", ?share, previous = ?previous.incarnation,
            incarnation = ?slot.generation.identity().incarnation);
        Ok(())
    }
}
