use crate::{
    account::{AccountEntry, EmailStep, ShareAccountEntries},
    desktop::Desktop,
    localization::{Language, Text, language},
    model::{Action, ConfigurationRecovery, Share},
};
use gpui::{Div, prelude::*, px, relative};
use std::time::{Duration, SystemTime};
use windshare_host::{
    AccountState, AccountView, BlockingReason, ConfigFailureKind, CreationBlock, RecoveryAction,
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
    fn setup_blocked_share(&self, theme: Theme, share: &Share, cx: &Context<Self>) -> Option<Div> {
        let crate::model::ShareSource::Native { operation_id } = &share.source else {
            return None;
        };
        let progress = self.setup_return(theme, operation_id, cx)?;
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

    pub(crate) fn share_account_choices(
        view: &AccountView,
        entries: ShareAccountEntries,
        cx: &Context<Self>,
    ) -> Option<Div> {
        let alternative = entries.alternative?;
        let pending = view.status.pending_login.as_ref()?;
        let locale = language(cx);
        let button = |entry: AccountEntry, style| {
            let (id, label, icon) = match entry {
                AccountEntry::PendingLogin => (
                    "finish-share-login",
                    locale
                        .text(Text::FinishLoginAs)
                        .replace("{username}", &pending.username),
                    Icon::User,
                ),
                AccountEntry::Email(step) => {
                    let label = match step {
                        EmailStep::Address => Text::RegisterByEmail,
                        EmailStep::Code => Text::EnterEmailCode,
                    };
                    (
                        "authorize-share-email",
                        locale.text(label).to_owned(),
                        Icon::Mail,
                    )
                }
                _ => (
                    "authorize-share-setup",
                    locale.text(entry.label(view)).to_owned(),
                    Icon::Shield,
                ),
            };
            Self::button(id, label, icon, style, Action::OpenAccount(entry), cx)
                .max_width(relative(1.))
        };
        Some(
            row()
                .flex_wrap()
                .gap(px(10.))
                .child(button(entries.primary, ButtonStyle::Primary))
                .child(button(alternative, ButtonStyle::Secondary)),
        )
    }

    pub fn authorization_share(
        &self,
        theme: Theme,
        share: &Share,
        authorization: &windshare_host::ShareAuthorization,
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
        let (label, action, choices) = match (official, account) {
            (_, Some(view)) => {
                let entries = ShareAccountEntries::for_view(view);
                (
                    entries.primary.label(view),
                    Action::OpenAccount(entries.primary),
                    Self::share_account_choices(view, entries, cx),
                )
            }
            (true, None) => (
                Text::ChooseRelays,
                Action::ChooseShareRelays(share.id),
                None,
            ),
            (false, None) => (Text::ApproveDevice, Action::ConfigureShare(share.id), None),
        };
        let actions = row()
            .gap(px(10.))
            .flex_wrap()
            .when(choices.is_none(), |row| {
                row.child(Self::button(
                    "authorize-share",
                    locale.text(label),
                    Icon::Shield,
                    ButtonStyle::Primary,
                    action,
                    cx,
                ))
            })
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
                .child(theme.heading(locale.text(Text::AuthorizationRequired), 24.))
                .child(theme.label(share.display_name(), 16.))
                .when(official, |card| {
                    card.child(theme.caption(locale.text(Text::OfficialAuthorizationRequired)))
                })
                .children(choices)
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
            BlockingReason::DirectoryUnavailable | BlockingReason::AliasUnavailable => {
                Text::DirectoryUnavailable
            }
        };
        let config_recovery = share.configuration_recovery();
        let show_reason_caption =
            config_recovery.is_none_or(ConfigurationRecovery::uses_reason_caption);
        let allow_configure = config_recovery.is_none_or(ConfigurationRecovery::can_configure);
        let continuation = match config_recovery {
            Some(recovery) => recovery
                .can_retry_saved_settings()
                .then_some((Text::RetryConnection, Action::UseSavedSettings(share.id))),
            None if blocking.recovery == RecoveryAction::Retry => {
                Some((Text::RetryConnection, Action::ResumeShare(share.id)))
            }
            None => None,
        };
        let cooling_down = retry_deadline(blocking).is_some_and(|at| at > SystemTime::now());
        let mut card = theme
            .card()
            .w_full()
            .max_w(px(BLOCKED_CARD_WIDTH))
            .p(px(28.))
            .gap(px(20.))
            .child(theme.heading(locale.text(share.status().0), 24.))
            .child(theme.label(share.display_name(), 16.));
        if show_reason_caption {
            card = card.child(theme.caption(locale.text(message)));
        }
        if cooling_down && let Some(at) = blocking.retry_at_ms {
            card = card.child(theme.caption(retry_time(locale, at)));
        }
        if blocking.recovery == RecoveryAction::RepairSettings
            && let Some(error) = share.error_message(locale)
        {
            card = card.child(theme.caption(error));
        }
        let mut actions = row().gap(px(10.)).flex_wrap();
        if let Some((label, action)) = continuation {
            actions = actions.child(
                Self::button(
                    "retry-share",
                    locale.text(label),
                    Icon::Refresh,
                    ButtonStyle::Primary,
                    action,
                    cx,
                )
                .disabled(cooling_down || self.runtime.selection_disabled(cx)),
            );
        }
        if allow_configure {
            let (configure_label, configure_icon) =
                if blocking.reason == BlockingReason::FrontendRequired {
                    (Text::SetReceiverSite, Icon::Link)
                } else {
                    (Text::ChooseRelays, Icon::Settings)
                };
            actions = actions.child(Self::button(
                "configure-relay",
                locale.text(configure_label),
                configure_icon,
                ButtonStyle::Secondary,
                Action::ConfigureShare(share.id),
                cx,
            ));
        }
        card = card.child(actions.child(Self::button(
            "cancel-blocked-share",
            locale.text(Text::Cancel),
            Icon::Close,
            ButtonStyle::Quiet,
            Action::StopShare(share.id),
            cx,
        )));
        column().w_full().items_center().py(px(24.)).child(card)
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
