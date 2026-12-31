use crate::{
    account::AccountEntry,
    desktop::Desktop,
    localization::{Language, Text, language},
    model::{Action, ConfigurationRecovery, Share, ShareSource},
};
use gpui::{App, Div, prelude::*, px};
use std::time::{Duration, SystemTime};
use windshare_host::{
    AccountState, AccountView, BlockingReason, ConfigFailureKind, CreationBlock, RecoveryAction,
    Setup, SetupContext,
};
use windshare_ui::{ButtonStyle, Icon, Theme, column, row};

const BLOCKED_CARD_WIDTH: f32 = 560.;
const SECONDS_PER_MINUTE: u64 = 60;
const SECONDS_PER_HOUR: u64 = 60 * SECONDS_PER_MINUTE;
const SECONDS_PER_DAY: u64 = 24 * SECONDS_PER_HOUR;

pub fn retry_deadline(blocking: CreationBlock) -> Option<SystemTime> {
    blocking
        .retry_at_ms
        .and_then(|at| SystemTime::UNIX_EPOCH.checked_add(Duration::from_millis(at)))
}

impl Desktop {
    pub(crate) fn share_setup_blocker<'a>(
        &self,
        share: &Share,
        cx: &'a App,
    ) -> Option<(&'a Setup, &'a SetupContext)> {
        let (super::Runtime::Native(session), ShareSource::Native { operation_id }) =
            (&self.runtime, &share.source)
        else {
            return None;
        };
        let setup = &session.model(cx).setup;
        Some((setup, setup.configuration_blocker_for(operation_id)?))
    }

    fn setup_blocked_share(&self, theme: Theme, share: &Share, cx: &Context<Self>) -> Option<Div> {
        let (setup, context) = self.share_setup_blocker(share, cx)?;
        let progress = self.setup_return_for_context(theme, setup, context, cx);
        Some(
            column().w_full().items_center().py(px(24.)).child(
                theme
                    .card()
                    .w_full()
                    .max_w(px(BLOCKED_CARD_WIDTH))
                    .p(px(28.))
                    .gap(px(20.))
                    .child(theme.heading(share.display_name(), 24.))
                    .child(progress)
                    .child(Self::button(
                        "cancel-share-awaiting-setup",
                        language(cx).text(Text::Cancel),
                        Icon::Close,
                        ButtonStyle::Quiet,
                        Action::StopShare(share.id),
                        cx,
                    )),
            ),
        )
    }

    pub fn authorization_share(
        &self,
        theme: Theme,
        share: &Share,
        authorization: &windshare_host::ShareAuthorization,
        alternatives: Option<&windshare_host::RelayAlternatives>,
        cx: &Context<Self>,
    ) -> Div {
        if let Some(progress) = self.setup_blocked_share(theme, share, cx) {
            return progress;
        }
        let locale = language(cx);
        let official = matches!(authorization, windshare_host::ShareAuthorization::Official);
        let account = self.account_view(cx).filter(|_| official);
        if let Some(view) = account.filter(|view| view.status.state == AccountState::StorageError) {
            return Self::account_storage_error_share(theme, share, view, cx);
        }
        let paused =
            account.is_some_and(|view| view.status.state == AccountState::RegistrationPaused);
        let actions = row().gap(px(10.)).flex_wrap();
        let actions = if paused {
            actions.children(self.paused_registration_actions(cx))
        } else {
            let (label, action) = match (official, account) {
                (_, Some(view)) => {
                    let entry = AccountEntry::for_view(view);
                    (entry.label(), Action::OpenAccount(entry))
                }
                (true, None) => (Text::ChooseRelays, Action::ChooseShareRelays(share.id)),
                (false, None) => (Text::ApproveDevice, Action::ConfigureShare(share.id)),
            };
            actions.child(Self::button(
                "authorize-share",
                locale.text(label),
                Icon::Shield,
                ButtonStyle::Primary,
                action,
                cx,
            ))
        }
        .when(account.is_some(), |row| {
            row.child(Self::button(
                "other-relays",
                locale.text(Text::ChooseRelays),
                Icon::Sliders,
                ButtonStyle::Secondary,
                Action::ChooseShareRelays(share.id),
                cx,
            ))
        });
        column().w_full().items_center().py(px(24.)).child(
            theme
                .card()
                .w_full()
                .max_w(px(BLOCKED_CARD_WIDTH))
                .p(px(28.))
                .gap(px(20.))
                .child(theme.heading(locale.text(share.status().0), 24.))
                .child(theme.label(share.display_name(), 16.))
                .when(official, |card| {
                    card.child(theme.caption(locale.text(if paused {
                        Text::EmailRegistrationUnavailable
                    } else if alternatives.is_some() {
                        Text::TryingOtherRelays
                    } else {
                        Text::OfficialAuthorizationRequired
                    })))
                })
                .when_some(
                    alternatives.and_then(|a| a.retry_local.as_deref()),
                    |card, at| card.child(theme.caption(locale.relay_retry(at))),
                )
                .child(actions.child(Self::button(
                    "cancel-authorization",
                    locale.text(Text::Cancel),
                    Icon::Close,
                    ButtonStyle::Quiet,
                    Action::StopShare(share.id),
                    cx,
                ))),
        )
    }

    fn account_storage_error_share(
        theme: Theme,
        share: &Share,
        view: &AccountView,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let empty_env = view
            .config_failure
            .as_deref()
            .is_some_and(|failure| failure.kind == ConfigFailureKind::EmptyEnvPath);
        let mut card = theme
            .card()
            .w_full()
            .max_w(px(BLOCKED_CARD_WIDTH))
            .p(px(28.))
            .gap(px(20.))
            .child(theme.heading(locale.text(Text::SetupNeedsAttention), 24.))
            .child(theme.label(share.display_name(), 16.));
        card = card.child(theme.caption(crate::account::account_status_summary(view, locale)));
        if !view.storage_path.is_empty() {
            card = card.child(theme.caption(view.storage_path.clone()));
        }
        if !empty_env {
            card = card.child(theme.caption(locale.text(Text::OfficialAccountStorageError)));
        }
        let mut actions = row().gap(px(10.)).flex_wrap();
        if !empty_env {
            actions = actions
                .child(Self::button(
                    "other-relays",
                    locale.text(Text::ChooseRelays),
                    Icon::Sliders,
                    ButtonStyle::Primary,
                    Action::ChooseShareRelays(share.id),
                    cx,
                ))
                .child(Self::button(
                    "reload-account",
                    locale.text(Text::RetryConnection),
                    Icon::Refresh,
                    ButtonStyle::Secondary,
                    Action::ReloadAccountSelection,
                    cx,
                ));
        }
        column()
            .w_full()
            .items_center()
            .py(px(24.))
            .child(card.child(actions.child(Self::button(
                "cancel-authorization",
                locale.text(Text::Cancel),
                Icon::Close,
                ButtonStyle::Quiet,
                Action::StopShare(share.id),
                cx,
            ))))
    }

    pub fn blocked_share(
        &self,
        theme: Theme,
        share: &Share,
        blocking: CreationBlock,
        cx: &Context<Self>,
    ) -> Div {
        if let Some(progress) = self.setup_blocked_share(theme, share, cx) {
            return progress;
        }
        let card = theme
            .card()
            .w_full()
            .max_w(px(BLOCKED_CARD_WIDTH))
            .p(px(28.))
            .gap(px(20.))
            .child(theme.heading(language(cx).text(share.status().0), 24.))
            .child(theme.label(share.display_name(), 16.))
            .child(self.share_recovery(theme, share, blocking, cx));
        column().w_full().items_center().py(px(24.)).child(card)
    }

    pub(crate) fn share_recovery(
        &self,
        theme: Theme,
        share: &Share,
        blocking: CreationBlock,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let message = match blocking.reason {
            BlockingReason::SettingsUnavailable => Text::SettingsNeedRepair,
            BlockingReason::ConfigurationRequired => Text::RelayRequired,
            BlockingReason::FrontendRequired => Text::FrontendRequired,
            BlockingReason::Unprovisioned => Text::NetworkNotProvisioned,
            BlockingReason::InvalidNetworkConfiguration => Text::NetworkBuildInvalid,
            BlockingReason::TrustStateUnreadable => Text::TrustStateUnreadable,
            BlockingReason::TrustStateInvalid => Text::TrustStateInvalid,
            BlockingReason::TrustStateUnwritable => Text::TrustStateUnwritable,
            BlockingReason::SelectedRelaysUnavailable => Text::SelectedRelaysUnavailable,
            BlockingReason::NoRelayCandidates => Text::NoRelayCandidates,
            BlockingReason::ProxyAuth => Text::ProxyAuth,
            BlockingReason::ProxyCertificate => Text::ProxyCertificate,
            BlockingReason::ProxyConfig => Text::ProxyConfig,
            BlockingReason::ProxyUnavailable => Text::ProxyUnavailable,
            BlockingReason::DirectoryUnavailable => Text::DirectoryUnavailable,
        };
        let config_recovery = share.configuration_recovery();
        let show_reason_caption =
            config_recovery.is_none_or(ConfigurationRecovery::uses_reason_caption);
        let allow_configure = config_recovery.is_none_or(ConfigurationRecovery::can_configure);
        let check_proxy = blocking.recovery == RecoveryAction::CheckProxySettings;
        let continuation = match config_recovery {
            Some(recovery) => recovery.can_retry_saved_settings().then_some((
                Text::RetryConnection,
                Icon::Refresh,
                Action::UseSavedSettings(share.id),
            )),
            None if check_proxy || blocking.recovery == RecoveryAction::Retry => {
                Some(share.control())
            }
            None => None,
        };
        let cooling_down = retry_deadline(blocking).is_some_and(|at| at > SystemTime::now());
        let mut content = column().gap(px(20.));
        if show_reason_caption {
            content = content.child(theme.caption(locale.text(message)));
        }
        if cooling_down && let Some(at) = blocking.retry_at_ms {
            content = content.child(theme.caption(retry_time(locale, at)));
        }
        if blocking.recovery == RecoveryAction::RepairSettings
            && let Some(error) = share.error_message(locale)
        {
            content = content.child(theme.caption(error));
        }
        let retry = continuation.map(|(label, icon, action)| {
            Self::button(
                "retry-share",
                locale.text(label),
                icon,
                ButtonStyle::Primary,
                action,
                cx,
            )
            .disabled(cooling_down || self.runtime.selection_disabled(cx))
        });
        let configure = allow_configure.then(|| {
            let (configure_label, configure_icon) =
                if blocking.reason == BlockingReason::FrontendRequired {
                    (Text::SetReceiverSite, Icon::Link)
                } else {
                    (Text::ChooseRelays, Icon::Settings)
                };
            Self::button(
                "configure-relay",
                locale.text(configure_label),
                configure_icon,
                ButtonStyle::Secondary,
                Action::ConfigureShare(share.id),
                cx,
            )
        });
        let actions = row().gap(px(10.)).flex_wrap();
        // The process snapshots proxy addresses, but a protocol mismatch can
        // also be fixed on the proxy itself without restarting WindShare.
        let actions = if check_proxy {
            actions
                .children(configure)
                .children(retry.map(|button| button.style(ButtonStyle::Secondary)))
        } else {
            actions.children(retry).children(configure)
        };
        content.child(actions.child(Self::button(
            "cancel-blocked-share",
            locale.text(Text::Cancel),
            Icon::Close,
            ButtonStyle::Quiet,
            Action::StopShare(share.id),
            cx,
        )))
    }
}

fn retry_time(locale: Language, milliseconds: u64) -> String {
    let seconds = milliseconds.div_ceil(1000) % SECONDS_PER_DAY;
    let clock = format!(
        "{:02}:{:02}:{:02} UTC",
        seconds / SECONDS_PER_HOUR,
        seconds / SECONDS_PER_MINUTE % SECONDS_PER_MINUTE,
        seconds % SECONDS_PER_MINUTE
    );
    match locale {
        Language::English => format!("Retry available after {clock}"),
        Language::SimplifiedChinese => format!("可在 {clock} 后重试"),
    }
}
