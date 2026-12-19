use super::{
    NativeReceiveStage, classify_native_receive_stage,
    state::{EntryTransferBadge, SelectionSummary, host_entry_transfer_badges},
    transfer_dock::{ShareTransferDock, select_share_transfer_dock, separate_resume},
};
use crate::desktop::Desktop;
use gpui::Context;
use std::collections::{HashMap, HashSet};
use windshare_host::{Model, ReceiveSession, ReceiveTransfer};

#[cfg(test)]
#[path = "presentation_tests.rs"]
mod tests;

pub(super) enum ExplorerFooterMode<'a> {
    Selection,
    Transfer(&'a ShareTransferDock<'a>),
    Idle,
    Hidden,
}

/// The resume banner must still exclude dock candidates while selection owns the footer.
/// Only the primary task and explicit results on the current page can replace a toast.
pub(super) struct ExplorerTransfers<'a> {
    session: &'a ReceiveSession,
    pub dock: Option<ShareTransferDock<'a>>,
    pub badges: HashMap<&'a str, EntryTransferBadge<'a>>,
    pub summary: SelectionSummary,
}

impl<'a> ExplorerTransfers<'a> {
    pub(super) fn resolve(
        model: &'a Model,
        session: &'a ReceiveSession,
        summary: SelectionSummary,
        is_dismissed: impl Fn(&str) -> bool,
        separate: impl Fn(&ReceiveTransfer) -> bool,
    ) -> Self {
        let dock = select_share_transfer_dock(model, session, is_dismissed)
            .filter(|dock| !session.can_download() || !separate(dock.primary));
        Self {
            session,
            dock,
            badges: host_entry_transfer_badges(model, session),
            summary,
        }
    }

    pub(super) fn footer(&self) -> ExplorerFooterMode<'_> {
        if !self.summary.is_empty() {
            ExplorerFooterMode::Selection
        } else if let Some(dock) = &self.dock {
            ExplorerFooterMode::Transfer(dock)
        } else if self.session.is_root_permanently_unavailable() {
            ExplorerFooterMode::Hidden
        } else {
            ExplorerFooterMode::Idle
        }
    }

    fn shows_results(&self, results: &[&ReceiveTransfer]) -> bool {
        let primary = match self.footer() {
            ExplorerFooterMode::Transfer(dock) => Some(dock.primary.operation_id.as_str()),
            _ => None,
        };
        let mut missing: HashSet<_> = results
            .iter()
            .map(|task| task.operation_id.as_str())
            .filter(|id| Some(*id) != primary)
            .collect();
        if missing.is_empty() {
            return true;
        }
        // A recovery action or a "+N" count doesn't distinguish failure from partial success.
        for entry in &self.session.entries {
            if let Some(EntryTransferBadge::Downloaded { operation_id, .. }) =
                self.badges.get(entry.canonical_path.as_str())
            {
                missing.remove(operation_id);
                if missing.is_empty() {
                    return true;
                }
            }
        }
        false
    }
}

impl Desktop {
    pub(super) fn explorer_transfers<'a>(
        &self,
        model: &'a Model,
        session: &'a ReceiveSession,
        cx: &Context<Self>,
    ) -> ExplorerTransfers<'a> {
        ExplorerTransfers::resolve(
            model,
            session,
            self.receive_ui.selection_summary(),
            |id| self.receive_ui.is_dock_transfer_dismissed(id),
            |task| separate_resume(task, cx),
        )
    }

    pub(crate) fn receive_shows_results(
        &self,
        model: &Model,
        results: &[&ReceiveTransfer],
        cx: &Context<Self>,
    ) -> bool {
        let Some(session) = &model.receive_session else {
            return false;
        };
        match classify_native_receive_stage(Some(session)) {
            NativeReceiveStage::SingleFile => matches!(results, [result] if self
                .find_inline_single_file_transfer(model, session)
                .is_some_and(|inline| inline.operation_id == result.operation_id)),
            NativeReceiveStage::Explorer => self
                .explorer_transfers(model, session, cx)
                .shows_results(results),
            _ => false,
        }
    }
}
