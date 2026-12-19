use super::{AccountEntry, AccountPage, RegistrationIntent};
use crate::{
    desktop::Desktop,
    flow_state::ShareFlow,
    localization::{Language, Text, format_bytes_compact_floor, language},
    model::{Action, Page, SettingsSection, Share, ShareState},
};
use gpui::{Div, prelude::*, px};
use windshare_host::{
    AccountRecovery, AccountState, AccountStatus, AccountView, Allowance, ConfigFailure,
    ConfigFailureKind, ShareAuthorization,
};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, row};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum AccountNoticeSurface {
    AccountSettings,
    OfficialAuthorizationCard,
    Ambient,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
struct ActiveShareDemand {
    preparing: bool,
    official_auth_wait: bool,
}

const fn is_official_authorization_wait(share: &Share) -> bool {
    matches!(
        share.state,
        ShareState::AwaitingAuthorization(ShareAuthorization::Official)
    )
}

const fn should_show_account_notice(
    status: &AccountStatus,
    surface: AccountNoticeSurface,
    active_shares: Option<ActiveShareDemand>,
) -> bool {
    if !status.active || !matches!(surface, AccountNoticeSurface::Ambient) {
        return false;
    }
    let Some(demand) = active_shares else {
        return false;
    };
    match status.state {
        // Silent background setup and routine ticket/allowance renewal settle
        // quickly on their own; flashing an in-flow notice jolts the share stage.
        AccountState::PendingSetup | AccountState::RefreshRequired | AccountState::Refreshing => {
            false
        }
        AccountState::Ready => matches!(status.allowance, Allowance::Spent),
        // Anonymous or independent relays may already publish the share; only
        // surface a registration or email prompt while a share is blocked on it.
        AccountState::RegistrationRequired
        | AccountState::RegistrationPaused
        | AccountState::EmailRequired => demand.official_auth_wait,
        AccountState::Registering { .. } => demand.preparing,
        AccountState::TemporarilyUnavailable => {
            !matches!(status.recovery, Some(AccountRecovery::WaitForRetry))
                || demand.official_auth_wait
        }
        AccountState::StorageError | AccountState::Denied => true,
    }
}

pub fn account_status_summary(view: &AccountView, locale: Language) -> String {
    let value = &view.status;
    let intent = RegistrationIntent::for_view(view);
    if intent.is_lookup() && value.state != AccountState::Denied {
        return locale.text(intent.detail()).to_owned();
    }
    if value.state == AccountState::StorageError
        && let Some(failure) = view.config_failure.as_deref()
    {
        return locale.config_failure_error(failure);
    }
    if matches!(
        value.state,
        AccountState::Denied | AccountState::StorageError | AccountState::TemporarilyUnavailable
    ) && let Some(failure) = value.failure
    {
        return super::failure::issue_message(
            failure,
            AccountPage::Overview,
            None,
            value.recovery,
            view.retry_local.as_deref(),
            locale,
        );
    }
    let text = match value.state {
        AccountState::PendingSetup | AccountState::RegistrationRequired => Text::AccountDormant,
        AccountState::Registering { .. } => Text::AccountSetup,
        AccountState::EmailRequired => Text::AccountEmailNeeded,
        AccountState::RegistrationPaused => Text::EmailRegistrationUnavailable,
        AccountState::RefreshRequired => Text::AccountRefreshRequired,
        AccountState::Refreshing => Text::AccountRefreshing,
        AccountState::TemporarilyUnavailable => Text::AccountUnavailable,
        AccountState::StorageError => Text::AccountStorageError,
        AccountState::Denied => Text::AccountDenied,
        AccountState::Ready => match value.allowance {
            Allowance::PrioritySpent => Text::AccountPrioritySpent,
            Allowance::Spent => Text::AccountSpent,
            Allowance::Stale => Text::AccountStale,
            Allowance::Available => {
                return format!(
                    "{} · {}",
                    locale.text(Text::AccountRemaining),
                    format_bytes_compact_floor(value.remaining_bytes)
                );
            }
        },
    };
    locale.text(text).into()
}

impl Desktop {
    pub(crate) fn paused_registration_actions(&self, cx: &Context<Self>) -> [Button; 2] {
        let busy = self.account_busy(cx);
        let login = Self::account_modal_button(
            "share-login",
            Text::LoginExisting,
            Icon::Lock,
            ButtonStyle::Primary,
            AccountPage::Login,
            cx,
        )
        .disabled(busy);
        let retry = Button::new("retry-registration", language(cx).text(Text::Retry))
            .icon(Icon::Refresh)
            .style(ButtonStyle::Secondary)
            .disabled(busy)
            .on_press(cx.listener(|this, (), _, cx| {
                // A concurrent login or a new challenge can replace the offer before dispatch.
                if this.account_view(cx).is_some_and(|view| {
                    AccountEntry::Registration(RegistrationIntent::Retry).available(view)
                }) {
                    this.register_account(cx);
                }
            }));
        [login, retry]
    }

    pub(super) fn account_recovery_button(
        view: &AccountView,
        busy: bool,
        cx: &Context<Self>,
    ) -> Option<Button> {
        let recovery = view.status.recovery;
        if super::rate_limit_retry_scheduled(view) {
            return None;
        }
        let button = if matches!(
            recovery,
            Some(AccountRecovery::SignInAgain | AccountRecovery::SignInIfConfigured)
        ) {
            Self::account_modal_button(
                "account-login",
                Text::AccountLogin,
                Icon::Lock,
                ButtonStyle::Primary,
                AccountPage::Login,
                cx,
            )
        } else {
            let label = match recovery {
                Some(AccountRecovery::WaitForRetry) => Text::AccountRetryNow,
                Some(AccountRecovery::CheckDevice) => Text::AccountCheckAccess,
                _ => Text::RetryConnection,
            };
            Button::new("retry-account", language(cx).text(label))
                .icon(Icon::Refresh)
                .style(ButtonStyle::Secondary)
                .on_press(cx.listener(|this, (), _, cx| this.refresh_account(cx)))
        };
        Some(button.compact().disabled(busy))
    }

    fn account_notice_surface(&self) -> AccountNoticeSurface {
        if self.page == Page::Settings && self.settings_section == SettingsSection::Account {
            return AccountNoticeSurface::AccountSettings;
        }
        if self.page == Page::Share
            && matches!(self.share_flow, ShareFlow::Running(run) if self
                .shares
                .iter()
                .find(|share| share.id == run.share_id)
                .is_some_and(is_official_authorization_wait))
        {
            return AccountNoticeSurface::OfficialAuthorizationCard;
        }
        AccountNoticeSurface::Ambient
    }

    fn active_share_demand(&self) -> Option<ActiveShareDemand> {
        let mut any_unfinished = false;
        let mut demand = ActiveShareDemand::default();
        for share in &self.shares {
            if share.finished() {
                continue;
            }
            any_unfinished = true;
            demand.preparing |= matches!(share.state, ShareState::Preparing { .. });
            demand.official_auth_wait |= is_official_authorization_wait(share);
        }
        any_unfinished.then_some(demand)
    }

    pub(crate) fn account_notice_config_failure<'a>(
        &'a self,
        cx: &'a gpui::App,
    ) -> Option<&'a ConfigFailure> {
        let view = self.account_view(cx)?;
        if !should_show_account_notice(
            &view.status,
            self.account_notice_surface(),
            self.active_share_demand(),
        ) {
            return None;
        }
        (view.status.state == AccountState::StorageError)
            .then_some(view.config_failure.as_deref())
            .flatten()
    }

    pub fn account_notice(&self, theme: Theme, cx: &Context<Self>) -> Option<Div> {
        let view = self.account_view(cx)?;
        let demand = self.active_share_demand();
        if !should_show_account_notice(&view.status, self.account_notice_surface(), demand) {
            return None;
        }
        let locale = language(cx);
        let empty_env = view
            .config_failure
            .as_deref()
            .is_some_and(|failure| failure.kind == ConfigFailureKind::EmptyEnvPath);
        let entry = AccountEntry::for_view(view);
        let banner = row()
            .gap(px(12.))
            .justify_between()
            .child(theme.caption(account_status_summary(view, locale)));
        Some(if empty_env {
            banner
        } else {
            banner.child(
                Self::button(
                    "account-attention",
                    locale.text(entry.label()),
                    Icon::User,
                    ButtonStyle::Quiet,
                    Action::OpenAccount(entry),
                    cx,
                )
                .compact(),
            )
        })
    }
}

#[cfg(test)]
#[path = "notice_tests.rs"]
mod tests;
