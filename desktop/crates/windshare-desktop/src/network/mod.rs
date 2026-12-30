mod dialog;
mod dialog_host;
mod dialog_view;
mod mount_repair;
mod recovery;
mod relay_form;
mod relay_preferences;
mod settings;
mod setup;
mod setup_feedback;

pub use dialog::{SetupDialog, SetupDialogEvent, SetupSource};
pub use settings::setting_row;

use crate::localization::Text;
use windshare_host::{
    Model, RelayOperation, RelayPreferences, RelayRemoval, Setup, SetupContext, SetupRequest,
    SetupSettlement,
};

use windshare_ui::Tone;

#[cfg(test)]
#[path = "network_tests.rs"]
mod tests;

const MAX_ACTIVE_RELAYS: usize = 8;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SetupPage {
    Selection,
    Relay(RelayOperation),
    ReceiverSite,
}

impl SetupPage {
    pub const fn title(self) -> Text {
        match self {
            Self::Selection => Text::ChooseRelays,
            Self::Relay(RelayOperation::AddProfile) => Text::ConnectRelay,
            Self::Relay(RelayOperation::AuthorizeDevice) => Text::ApproveDevice,
            Self::ReceiverSite => Text::ReceiverSite,
        }
    }
}

const fn setup_notice_tone(label: Text) -> Tone {
    match label {
        Text::RelaySavedCleanupPending => Tone::Peach,
        _ => Tone::Mint,
    }
}

const fn setup_cancelled_feedback(model: &Model) -> Text {
    if matches!(
        &model.setup,
        Setup::Cancelled {
            revocation_pending: true,
            ..
        }
    ) {
        // A pending receipt can still be in flight. Only the relay's
        // recovery row should offer intervention after a failed attempt.
        Text::PairingAbandonedLocally
    } else {
        Text::SetupCancelled
    }
}

fn setup_finished_feedback(model: &Model) -> Option<Text> {
    let Setup::Finished {
        context,
        revocation_pending,
    } = &model.setup
    else {
        return None;
    };
    if *revocation_pending {
        Some(Text::RelaySavedCleanupPending)
    } else if context.frontend_saved {
        Some(Text::FrontendSaved)
    } else if context.relay_saved {
        let enabled = model
            .preferences
            .relays
            .iter()
            .any(|relay| relay.url == context.relay_url && relay.enabled);
        Some(
            if model.waits_for_official_authorization(&context.operation_id) {
                Text::RelaySaved
            } else if enabled {
                Text::RelayConnected
            } else if model.preferences.at_capacity {
                Text::RelaySavedAtCapacity
            } else {
                Text::RelaySavedInactive
            },
        )
    } else {
        None
    }
}

/// Live share-scoped setups keep their return path while the share still awaits
/// a live link, whereas active cancellation/cleanup on an ended share stays inline.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum SettingsSetupBanner<'a> {
    InlineProgress(&'a SetupContext),
    ReturnToShare(&'a SetupContext),
}

fn settings_setup_banner(model: &Model) -> Option<SettingsSetupBanner<'_>> {
    let context = model.live_setup()?;
    if context.operation_id.is_empty()
        || matches!(model.setup, Setup::Cancelling { .. })
        || model.is_operation_ended(&context.operation_id)
    {
        Some(SettingsSetupBanner::InlineProgress(context))
    } else {
        Some(SettingsSetupBanner::ReturnToShare(context))
    }
}

pub fn relay_removed_toast(previous: &Model, current: &Model) -> Option<Text> {
    let Setup::Finished { context, .. } = &current.setup else {
        return None;
    };
    let message = match context.removal? {
        RelayRemoval::Profile => Text::RelayRemoved,
        RelayRemoval::Selection => Text::RelaySelectionRemoved,
    };
    let already_shown = matches!(
        &previous.setup,
        Setup::Finished { context: prev, .. } if prev.id == context.id && prev.removal == context.removal
    );
    (!already_shown).then_some(message)
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct CommunityNoticeState {
    seen: u64,
    visible: bool,
}

impl CommunityNoticeState {
    /// Tracks host notice counters starting from 0 so a notice already latched
    /// in the initial host model before `ModelCursor` attaches still surfaces.
    pub const fn observe(&mut self, notice: u64) -> bool {
        if notice > self.seen {
            self.seen = notice;
            self.visible = true;
            return true;
        }
        false
    }

    pub const fn visible(self) -> bool {
        self.visible
    }

    pub const fn dismiss(&mut self) -> bool {
        let was_visible = self.visible;
        self.visible = false;
        was_visible
    }
}

#[derive(Default)]
pub struct NetworkSettingsState {
    recovery: recovery::RecoveryState,
    pub expanded_relay: Option<String>,
    pub inline_request_id: Option<String>,
}

impl NetworkSettingsState {
    pub fn clear_transient(&mut self) {
        self.expanded_relay = None;
        self.recovery.expanded = None;
        self.inline_request_id = None;
    }

    pub fn observe_active_setup(&mut self, model: &Model) -> Option<&str> {
        let active_id = match &model.setup_request {
            SetupRequest::Pending {
                id, operation_id, ..
            } if operation_id.is_empty() => id.as_str(),
            _ => match settings_setup_banner(model)? {
                SettingsSetupBanner::InlineProgress(context) => context.id.as_str(),
                SettingsSetupBanner::ReturnToShare(_) => return None,
            },
        };
        if self.inline_request_id.as_deref() == Some(active_id) {
            return None;
        }
        self.inline_request_id = Some(active_id.to_owned());
        self.inline_request_id.as_deref()
    }

    pub fn prune_expanded(&mut self, prefs: &RelayPreferences) {
        if let Some(url) = &self.expanded_relay
            && !prefs.relays.iter().any(|relay| &relay.url == url)
        {
            self.expanded_relay = None;
        }
    }

    pub fn inline_feedback(
        &self,
        model: &Model,
    ) -> Option<Result<Text, Box<windshare_host::Failure>>> {
        let tracked = self.inline_request_id.as_deref()?;
        match model.setup_settlement(tracked)? {
            SetupSettlement::Finished => setup_finished_feedback(model).map(Ok),
            SetupSettlement::Cancelled => Some(Ok(setup_cancelled_feedback(model))),
            SetupSettlement::Failed(error) => Some(Err(Box::new(error.clone()))),
        }
    }
}
