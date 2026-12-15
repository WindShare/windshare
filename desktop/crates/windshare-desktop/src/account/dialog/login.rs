use super::{AccountDialog, AccountEntry, AccountFormError, AccountPage, AccountScreen};
use crate::localization::{Text, language};
use gpui::{Context, Div, prelude::*, px};
use std::time::SystemTime;
use windshare_host::{AccountCommand, AccountView, LoginContext};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, column, row};

impl AccountDialog {
    pub(super) fn reconcile_login(
        &mut self,
        previous: Option<&AccountView>,
        view: &AccountView,
        cx: &mut Context<Self>,
    ) {
        self.clear_secrets(cx);
        if let Some(pending) =
            previous.and_then(|old| view.expired_login_since(old, SystemTime::now()))
        {
            self.page = AccountScreen::Login;
            self.username.update(cx, |input, cx| {
                input.set_value(pending.username.clone(), cx);
            });
            self.feedback = Some(Err(AccountFormError::LoginExpired));
        } else {
            self.page = AccountEntry::for_selection(view).page();
        }
    }

    fn resolve_login(&mut self, command: AccountCommand, cx: &mut Context<Self>) {
        if !self.busy(cx) && self.page() == AccountPage::PendingLogin {
            self.feedback = None;
            self.dispatch_command(command, cx);
            cx.notify();
        }
    }

    pub(in crate::account) fn pending_login_body(&self, theme: Theme, cx: &Context<Self>) -> Div {
        let Some(view) = self.view(cx) else {
            return column();
        };
        let Some(pending) = &view.status.pending_login else {
            return column();
        };
        let locale = language(cx);
        let context = match pending.context {
            LoginContext::SignedOut => Text::PendingLoginSignedOut,
            LoginContext::SelectionUnknown => Text::PendingLoginUnknown,
            LoginContext::SameAccount => Text::PendingLoginSameAccount,
            LoginContext::SelectedOnly => Text::PendingLoginSelected,
            LoginContext::ShareReady => Text::PendingLoginActive,
        };
        let current_name = if view.status.username.is_empty() {
            view.status
                .selected()
                .map_or("", |device| device.account.as_str())
        } else {
            &view.status.username
        };
        let active = locale.text(context).replace("{account}", current_name);
        let finish_id = pending.id.clone();
        let cancel_id = pending.id.clone();
        let finish_label = AccountPage::PendingLogin.title(view);
        let finish = Button::new("finish-login", locale.text(finish_label))
            .style(ButtonStyle::Primary)
            .icon(Icon::Arrow)
            .disabled(self.busy(cx))
            .on_press(cx.listener(move |this, (), _, cx| {
                this.resolve_login(
                    AccountCommand::CompleteLogin {
                        switch_id: finish_id.clone(),
                    },
                    cx,
                );
            }));
        let cancel = Button::new("cancel-login", locale.text(Text::Cancel))
            .style(ButtonStyle::Quiet)
            .disabled(self.busy(cx))
            .on_press(cx.listener(move |this, (), _, cx| {
                this.resolve_login(
                    AccountCommand::CancelLogin {
                        switch_id: cancel_id.clone(),
                    },
                    cx,
                );
            }));
        column()
            .gap(px(12.))
            .child(
                theme.heading(
                    locale
                        .text(Text::PendingLogin)
                        .replace("{username}", &pending.username),
                    18.,
                ),
            )
            .child(theme.caption(active))
            .child(row().gap(px(8.)).child(finish).child(cancel))
    }
}
