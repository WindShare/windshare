mod dialog;
mod dialog_host;
mod dialog_view;
mod relay_preferences;
mod settings;
mod setup;
mod setup_feedback;

pub use dialog::{SetupDialog, SetupDialogEvent, SetupSource};
pub use settings::setting_row;

use crate::localization::Text;
use windshare_host::{
    Model, RelayOperation, RelayPreferences, Setup, SetupContext, SetupRequest, SetupRequestKind,
    SetupSettlement,
};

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

fn setup_finished_feedback(model: &Model) -> Option<Text> {
    let Setup::Finished {
        context,
        revocation_pending,
    } = &model.setup
    else {
        return None;
    };
    if *revocation_pending {
        Some(Text::KeySavedRevocationPending)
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
            } else {
                Text::RelaySavedInactive
            },
        )
    } else {
        None
    }
}

fn settings_visible_setup(model: &Model) -> Option<&SetupContext> {
    let ctx = model.live_setup()?;
    (ctx.operation_id.is_empty()
        || model.setup.requires_cancellation()
        || model.is_operation_ended(&ctx.operation_id))
    .then_some(ctx)
}

/// Live share-scoped setups keep their return path while the share still awaits
/// a live link, whereas active cancellation/cleanup on an ended share stays inline.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum SettingsSetupBanner<'a> {
    InlineProgress,
    ReturnToShare(&'a SetupContext),
}

fn settings_setup_banner(model: &Model) -> Option<SettingsSetupBanner<'_>> {
    let ctx = model.live_setup()?;
    if settings_visible_setup(model).is_some() {
        return Some(SettingsSetupBanner::InlineProgress);
    }
    Some(SettingsSetupBanner::ReturnToShare(ctx))
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
struct PausedInlineSetup<'a> {
    relay_url: &'a str,
    resumable_operation: Option<RelayOperation>,
}

/// Projects relay identity and resume eligibility for paused pairings rendered
/// inline on Network Settings. `Cancel` pairings still show which relay needs
/// cleanup while withholding the resume entry until cancelled.
fn settings_paused_pairing(model: &Model) -> Option<PausedInlineSetup<'_>> {
    if !model.setup.is_paused_pairing() {
        return None;
    }
    let ctx = settings_visible_setup(model)?;
    if ctx.relay_url.is_empty() {
        return None;
    }
    let resumable_operation = model
        .setup
        .resumable_pairing()
        .filter(|pairing| pairing.operation_id.is_empty())
        .and_then(|pairing| pairing.relay_operation);
    Some(PausedInlineSetup {
        relay_url: &ctx.relay_url,
        resumable_operation,
    })
}

pub fn relay_removed_toast(previous: &Model, current: &Model) -> Option<Text> {
    let Setup::Finished { context, .. } = &current.setup else {
        return None;
    };
    if !context.relay_removed {
        return None;
    }
    let already_shown = matches!(
        &previous.setup,
        Setup::Finished { context: prev, .. } if prev.id == context.id && prev.relay_removed
    );
    (!already_shown).then_some(Text::RelayRemoved)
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

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
struct InlineSetupBanner<'a> {
    relay_url: Option<&'a str>,
    can_resume: bool,
}

#[derive(Default)]
pub struct NetworkSettingsState {
    pub expanded_relay: Option<String>,
    pub inline_request_id: Option<String>,
}

impl NetworkSettingsState {
    pub fn clear_transient(&mut self) {
        self.expanded_relay = None;
        self.inline_request_id = None;
    }

    pub fn observe_active_setup(&mut self, model: &Model) -> Option<&str> {
        let active_id = match &model.setup_request {
            SetupRequest::Pending {
                id, operation_id, ..
            } if operation_id.is_empty() => Some(id.as_str()),
            _ => settings_visible_setup(model).map(|context| context.id.as_str()),
        }?;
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

    /// Keeps the transient revocation retry entry mounted while Settings owns
    /// the settled `Revoke` setup, including its own in-flight `Cancel` retry
    /// request before `Setup::Cancelling` arrives so clicking retry never
    /// flickers the banner away and back.
    pub fn revocation_retry_visible(&self, model: &Model) -> bool {
        let Some(tracked) = self.inline_request_id.as_deref() else {
            return false;
        };
        if !dialog_host::revocation_pending_for(&model.setup, tracked) {
            return false;
        }
        !matches!(
            &model.setup_request,
            SetupRequest::Pending { id, kind, .. }
                if id != tracked || !matches!(kind, SetupRequestKind::Cancel { .. })
        )
    }

    fn inline_setup_banner<'a>(&self, model: &'a Model) -> Option<InlineSetupBanner<'a>> {
        if matches!(
            settings_setup_banner(model),
            Some(SettingsSetupBanner::InlineProgress)
        ) {
            let paused = settings_paused_pairing(model);
            return Some(InlineSetupBanner {
                relay_url: paused.map(|paused| paused.relay_url),
                can_resume: paused.is_some_and(|paused| paused.resumable_operation.is_some()),
            });
        }
        if self.revocation_retry_visible(model) {
            let relay_url = model
                .setup
                .context()
                .map(|ctx| ctx.relay_url.as_str())
                .filter(|url| !url.is_empty());
            return Some(InlineSetupBanner {
                relay_url,
                can_resume: false,
            });
        }
        None
    }

    pub fn inline_feedback(
        &self,
        model: &Model,
    ) -> Option<Result<Text, Box<windshare_host::Failure>>> {
        let tracked = self.inline_request_id.as_deref()?;
        match model.setup_settlement(tracked)? {
            SetupSettlement::Finished => setup_finished_feedback(model).map(Ok),
            SetupSettlement::Cancelled => Some(Ok(Text::SetupCancelled)),
            SetupSettlement::Failed(error) => Some(Err(Box::new(error.clone()))),
        }
    }
}
