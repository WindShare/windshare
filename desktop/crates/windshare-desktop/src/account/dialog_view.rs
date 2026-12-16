use super::{
    AccountDialog, AccountDialogEvent, AccountEntry, AccountFormError, AccountOrigin, AccountPage,
    EmailPurpose, EmailStep, RegistrationIntent, registration::registration_panel_view,
    settings::account_identity_view,
};
use crate::localization::{Text, language};
use gpui::{App, Context, Div, Entity, Role, Window, prelude::*, px};
use windshare_host::AccountView;
use windshare_ui::{Button, ButtonStyle, Icon, Input, Theme, Tone, column, row};

pub(super) fn account_feedback_banner(
    feedback: Option<&Result<Text, AccountFormError>>,
    page: AccountPage,
    view: Option<&AccountView>,
    theme: Theme,
    cx: &App,
) -> Option<gpui::Stateful<Div>> {
    let result = feedback?;
    let locale = language(cx);
    let (message, tone) = match result {
        Ok(text) => (locale.text(*text).to_owned(), Tone::Mint),
        Err(AccountFormError::AccountChanged) => {
            (locale.text(Text::AccountChanged).to_owned(), Tone::Rose)
        }
        Err(AccountFormError::Submission { error, .. }) => (
            super::failure::submission_message(error, locale),
            Tone::Rose,
        ),
        Err(AccountFormError::Command { receipt: error, .. }) => (
            super::failure::failure_message(error, page, view, locale),
            Tone::Rose,
        ),
    };
    Some(
        theme
            .caption(message.clone())
            .id("account-feedback")
            .role(if result.is_err() {
                Role::Alert
            } else {
                Role::Status
            })
            .aria_label(message)
            .text_color(tone.text(theme)),
    )
}

// A stale form error must not hide the reason that loading the account is
// blocked. A matching receipt can add the outcome of the remote operation.
pub(super) fn storage_feedback(
    view: &AccountView,
    feedback: Option<&Result<Text, AccountFormError>>,
    theme: Theme,
    cx: &App,
) -> Div {
    let locale = language(cx);
    let message = match feedback {
        Some(Err(AccountFormError::Command { receipt, .. }))
            if super::failure::outcome_text(receipt).is_some()
                && view
                    .status
                    .failure
                    .is_some_and(|issue| issue.same_cause(receipt.issue)) =>
        {
            super::failure::failure_message(receipt, AccountPage::Overview, Some(view), locale)
        }
        _ => super::account_status_summary(view, locale),
    };
    column()
        .gap(px(5.))
        .child(
            theme
                .caption(message.clone())
                .id("account-storage-error")
                .role(Role::Alert)
                .aria_label(message)
                .text_color(Tone::Rose.text(theme)),
        )
        .when(!view.storage_path.is_empty(), |body| {
            body.child(theme.caption(view.storage_path.clone()))
        })
}

impl Render for AccountDialog {
    fn render(&mut self, window: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        let theme = Theme::current(window, cx);
        let view = self.view(cx);
        if let Some(view) = view.filter(|view| view.status.unknown()) {
            return self.unreadable_account(theme, view, cx);
        }
        let mut panel = match self.page() {
            AccountPage::Registration => self.registration_body(theme, cx),
            AccountPage::Overview => self.overview_body(theme, cx),
            _ => self.editor_body(theme, cx),
        };
        if let Some(view) = view
            && let Some(value) = self.review.current_value(view, language(cx))
        {
            panel = panel.child(
                theme
                    .caption(value.clone())
                    .id("profile-current")
                    .role(Role::Status)
                    .aria_label(value),
            );
        }
        if let Some(banner) =
            account_feedback_banner(self.feedback.as_ref(), self.page(), view, theme, cx)
        {
            panel = panel.child(banner);
            if self.page() != AccountPage::Login
                && matches!(&self.feedback, Some(Err(AccountFormError::Command { receipt: error, .. })) if error.offers_login())
            {
                panel = panel.child(
                    Button::new(
                        "account-recovery-login",
                        language(cx).text(Text::AccountLogin),
                    )
                    .icon(Icon::Lock)
                    .style(ButtonStyle::Primary)
                    .disabled(self.busy(cx))
                    .on_press(
                        cx.listener(|this, (), _, cx| this.open_page(AccountPage::Login, cx)),
                    ),
                );
            }
        }
        panel
    }
}

impl AccountDialog {
    // Reloading is local. A recovered draft still requires explicit submission.
    fn unreadable_account(&self, theme: Theme, view: &AccountView, cx: &Context<Self>) -> Div {
        column()
            .gap(px(12.))
            .child(storage_feedback(view, self.feedback.as_ref(), theme, cx))
            .when(view.can_reload_selection(), |panel| {
                panel.child(
                    Button::new("reload-account", language(cx).text(Text::ReloadAccount))
                        .style(ButtonStyle::Primary)
                        .icon(Icon::Refresh)
                        .disabled(self.busy(cx))
                        .on_press(cx.listener(|_, (), _, cx| {
                            cx.emit(AccountDialogEvent::ReloadSelection);
                        })),
                )
            })
    }

    fn registration_body(&self, theme: Theme, cx: &Context<Self>) -> Div {
        let Some(view) = self.view(cx) else {
            return column();
        };
        let locale = language(cx);
        let create = Button::new(
            "create-account",
            locale.text(if self.busy(cx) {
                Text::AccountWorking
            } else {
                RegistrationIntent::for_view(view).label(matches!(
                    self.feedback,
                    Some(Err(AccountFormError::Command { .. }))
                ))
            }),
        )
        .icon(Icon::Arrow)
        .style(ButtonStyle::Primary)
        .disabled(!self.can_register(cx))
        .on_press(cx.listener(|this, (), _, cx| this.submit(cx)));
        let login = Button::new("registration-login", locale.text(Text::LoginExisting))
            .icon(Icon::Lock)
            .style(ButtonStyle::Quiet)
            .disabled(self.busy(cx))
            .on_press(cx.listener(|this, (), _, cx| this.open_page(AccountPage::Login, cx)));
        registration_panel_view(
            theme,
            view,
            self.registering(cx),
            true,
            [create, login],
            self.feedback.as_ref(),
            cx,
        )
    }

    fn overview_body(&self, theme: Theme, cx: &Context<Self>) -> Div {
        let Some(view) = self.view(cx) else {
            return column();
        };
        let locale = language(cx);
        let locked = view.nickname_locked_until().is_some();
        let nickname = Button::new(
            "account-nickname",
            locale.text(AccountPage::Nickname(()).title(view)),
        )
        .icon(Icon::Pencil)
        .style(ButtonStyle::Secondary)
        .compact()
        .disabled(self.busy(cx) || locked || !view.can_edit_profile())
        .on_press(cx.listener(|this, (), _, cx| {
            this.open_page(AccountPage::Nickname(()), cx);
        }));
        let copy = Button::new(
            "copy-account-uid",
            locale.text(if self.uid_copied {
                Text::Copied
            } else {
                Text::CopyUid
            }),
        )
        .icon(if self.uid_copied {
            Icon::Check
        } else {
            Icon::Copy
        })
        .style(if self.uid_copied {
            ButtonStyle::Tinted(Tone::Mint)
        } else {
            ButtonStyle::Secondary
        })
        .compact()
        .on_press(cx.listener(|this, (), _, cx| this.copy_uid(cx)));
        account_identity_view(theme, view, nickname, copy, cx)
    }

    fn editor_body(&self, theme: Theme, cx: &Context<Self>) -> Div {
        let Some(view) = self.view(cx) else {
            return column();
        };
        let locale = language(cx);
        if self.review.required() {
            return column()
                .gap(px(16.))
                .when(self.feedback.is_none(), |panel| {
                    panel.child(theme.caption(locale.text(Text::AccountChangeUnconfirmed)))
                })
                .child(self.editor_actions(Text::ReviewProfile, cx));
        }
        let field = |input: &Entity<Input>, label| {
            column()
                .gap(px(7.))
                .child(theme.caption(locale.text(label)))
                .child(input.clone())
        };
        let mut panel = column().gap(px(16.));
        let submit = match self.page() {
            AccountPage::Login | AccountPage::Credentials(()) => {
                let login = self.page() == AccountPage::Login;
                panel = panel
                    .child(theme.caption(locale.text(if login {
                        Text::AccountNewShares
                    } else {
                        Text::AccountPasswordDetail
                    })))
                    .child(field(
                        &self.username,
                        if login {
                            Text::AccountUsername
                        } else {
                            Text::CredentialUsername
                        },
                    ))
                    .child(field(
                        &self.password,
                        if login {
                            Text::AccountPasswordLabel
                        } else {
                            Text::CredentialPassword
                        },
                    ));
                if login {
                    Text::AccountLogin
                } else {
                    Text::SaveSettings
                }
            }
            AccountPage::Nickname(()) => {
                panel = panel
                    .child(field(&self.nickname, Text::NicknameField))
                    .child(theme.caption(locale.text(Text::NicknameInterval)));
                Text::SaveSettings
            }
            AccountPage::Email(purpose, EmailStep::Code) => {
                let prompt = if purpose == EmailPurpose::Profile(())
                    && let Some(pending) = &view.status.pending_email
                {
                    locale.code_sent_to(&pending.address)
                } else {
                    locale.text(Text::AccountCheckInbox).into()
                };
                panel = panel
                    .child(theme.caption(prompt))
                    .child(field(&self.code, Text::AccountCode));
                Text::AccountVerify
            }
            AccountPage::Email(purpose, EmailStep::Address) => {
                panel = panel
                    .when(purpose == EmailPurpose::Registration, |panel| {
                        panel.child(theme.caption(locale.text(Text::AccountEmailNeeded)))
                    })
                    .child(field(&self.email, Text::AccountEmailLabel))
                    .child(theme.caption(locale.text(Text::SupportedEmailProviders)));
                Text::AccountSendCode
            }
            AccountPage::Overview | AccountPage::Registration => {
                return panel;
            }
        };
        panel.child(self.editor_actions(submit, cx))
    }

    fn editor_actions(&self, submit: Text, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let submit_icon = match submit {
            Text::ReviewProfile => Icon::Refresh,
            Text::SaveSettings | Text::AccountVerify => Icon::Check,
            _ => Icon::Arrow,
        };
        let busy = self.busy(cx);
        let can_submit = self.can_submit(cx);
        let mut actions = row().gap(px(8.)).flex_wrap().child(
            Button::new(
                "account-submit",
                locale.text(if busy { Text::AccountWorking } else { submit }),
            )
            .icon(submit_icon)
            .style(ButtonStyle::Primary)
            .disabled(!can_submit)
            .on_press(cx.listener(|this, (), _, cx| this.submit(cx))),
        );
        if let AccountPage::Email(purpose, EmailStep::Code) = self.page() {
            actions = actions.child(
                Button::new("new-email-code", locale.text(Text::AccountRequestAnother))
                    .icon(Icon::Refresh)
                    .style(ButtonStyle::Quiet)
                    .disabled(busy)
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.open_page(AccountPage::Email(purpose, EmailStep::Address), cx);
                    })),
            );
        }
        actions.children(self.alternative_button(cx))
    }

    fn alternative_button(&self, cx: &Context<Self>) -> Option<Button> {
        enum Alternative {
            Close,
            Open(AccountPage),
        }
        let view = self.view(cx)?;
        let (label, target, icon) = match self.page() {
            AccountPage::Email(purpose, EmailStep::Address) if purpose.has_code(view) => {
                let page = purpose.entry(view);
                if super::ProfileField::pending(page, view).is_some() {
                    (page.title(view), Alternative::Open(page), Icon::Refresh)
                } else {
                    (
                        Text::EnterExistingCode,
                        Alternative::Open(page),
                        Icon::Shield,
                    )
                }
            }
            AccountPage::Login
            | AccountPage::Credentials(())
            | AccountPage::Nickname(())
            | AccountPage::Email(EmailPurpose::Profile(()), _)
                if self.origin == AccountOrigin::Settings =>
            {
                (Text::Cancel, Alternative::Close, Icon::Close)
            }
            AccountPage::Login
            | AccountPage::Credentials(())
            | AccountPage::Nickname(())
            | AccountPage::Email(EmailPurpose::Profile(()), _)
                if view.status.selected().is_some() =>
            {
                (
                    Text::BackToAccount,
                    Alternative::Open(AccountPage::Overview),
                    Icon::ArrowLeft,
                )
            }
            AccountPage::Email(EmailPurpose::Registration, _) => (
                Text::LoginExisting,
                Alternative::Open(AccountPage::Login),
                Icon::Arrow,
            ),
            AccountPage::Login if view.status.signed_out() => {
                let entry = AccountEntry::for_view(view);
                (entry.label(), Alternative::Open(entry.page()), Icon::User)
            }
            _ => return None,
        };
        let button = Button::new("account-alternative", language(cx).text(label))
            .icon(icon)
            .style(ButtonStyle::Quiet)
            .disabled(self.busy(cx));
        Some(match target {
            Alternative::Close => {
                button.on_press(cx.listener(|_, (), _, cx| cx.emit(AccountDialogEvent::Close)))
            }
            Alternative::Open(page) => {
                button.on_press(cx.listener(move |this, (), _, cx| this.open_page(page, cx)))
            }
        })
    }
}
