use windshare_host::{
    ActionRejection, Failure, HostAction, Model, ReceiveBlocker, ReceiveTransfer,
    ReceiveTransferState,
};

#[cfg(test)]
#[path = "recovery_tests.rs"]
mod tests;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Remedy {
    Start,
    Inspect,
    Discard,
    ExternalOwner(Ownership),
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Ownership {
    Held,
    Released,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Recovery {
    Unchanged,
    ExternalOwnerReleased,
    Resolved,
}

pub(super) struct TransferRecovery {
    blocker: ReceiveBlocker,
    remedy: Remedy,
}

impl TransferRecovery {
    pub(super) fn for_rejection(action: &HostAction, rejection: &ActionRejection) -> Option<Self> {
        let blocker = rejection.blocker.clone()?;
        let remedy = match (action, rejection.failure.code.as_str()) {
            (HostAction::Discard(_), _) => Remedy::Discard,
            (_, "receive_requires_attention" | "output_needs_attention") => Remedy::Inspect,
            (_, Failure::CODE_OUTPUT_OPERATION_ALREADY_RUNNING) => {
                Remedy::ExternalOwner(Ownership::Held)
            }
            _ => Remedy::Start,
        };
        Some(Self { blocker, remedy })
    }

    pub(super) fn same_problem(&self, other: &Self) -> bool {
        // A renewed refusal replaces the same launch even after the previous owner left.
        self.blocker.transfer_id == other.blocker.transfer_id
            && std::mem::discriminant(&self.remedy) == std::mem::discriminant(&other.remedy)
    }

    pub(super) fn external_owner_released(&self) -> bool {
        self.remedy == Remedy::ExternalOwner(Ownership::Released)
    }

    pub(super) fn observe(&mut self, model: &Model) -> Recovery {
        if model.revision <= self.blocker.revision {
            return Recovery::Unchanged;
        }
        // A newer full inventory also covers a task discarded entirely between wakeups.
        let row = model
            .receives
            .iter()
            .find(|row| row.operation_id == self.blocker.transfer_id);
        if row.is_none_or(|row| self.restored(row)) {
            tracing::debug!(
                event = "desktop.transfer_failure_resolved",
                transfer_id = %self.blocker.transfer_id,
                remedy = ?self.remedy,
                rejected_at = self.blocker.revision,
                revision = model.revision,
                started_attempt = row.map(|tr| tr.started_attempt),
            );
            return Recovery::Resolved;
        }
        // Release is a transition. Replaying it on every progress update could
        // clear a late banner as soon as its first frame is drawn.
        if self.remedy == Remedy::ExternalOwner(Ownership::Held)
            && row.is_some_and(|row| !row.external_running)
        {
            self.remedy = Remedy::ExternalOwner(Ownership::Released);
            return Recovery::ExternalOwnerReleased;
        }
        Recovery::Unchanged
    }

    fn restored(&self, row: &ReceiveTransfer) -> bool {
        let started = row.started_attempt > self.blocker.started_attempt;
        let delivered = row.state == ReceiveTransferState::Completed;
        let checkpoint_replaced = started
            && !self.blocker.receive_operation_id.is_empty()
            && self.blocker.receive_operation_id != row.receive_operation_id;
        let output_clear = !row.external_running
            && row.discard_prompt.is_none()
            && !row.has_output_cleanup_error()
            && row.attention.is_empty();
        match self.remedy {
            // A later failure belongs to the new attempt, even when its entire
            // lifetime fits between two observations. Cleanup alone does not start it.
            Remedy::Start | Remedy::ExternalOwner(_) => started || delivered,
            // A successful resume can reuse the same checkpoint. Only retirement
            // or replacement proves a request to discard it has been satisfied.
            Remedy::Discard => checkpoint_replaced || (output_clear && row.can_dismiss),
            Remedy::Inspect => {
                checkpoint_replaced
                    || (output_clear && (started || delivered || row.can_resume || row.can_dismiss))
            }
        }
    }
}
