use super::{LinkKind, SharePublication};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
    model::{Action, Overlay, Share},
};
use gpui::{
    Div, FontWeight, InteractiveText, SharedString, StyledText, Window, div, prelude::*, px,
};
use windshare_ui::{Button, ButtonStyle, FONT, Icon, Theme, Tone, column, row, text_tooltip};

pub(super) const LINK_PANEL_WIDTH: f32 = 680.;
const LINK_COLUMN_GAP: f32 = 28.;
const LINK_TEXT_MIN_WIDTH: f32 = 268.;
const FILE_ICON_SIZE: f32 = 48.;
const FILE_TITLE_SIZE: f32 = 20.;
const LIBRARY_COPY_WIDTH: f32 = 126.;

#[derive(Clone, Copy)]
pub(super) enum CopySurface<'a> {
    /// The link panel reserves space while the link is being prepared or revealed.
    Panel(Option<&'a SharePublication>),
    Library(&'a SharePublication),
}

pub(super) fn link_columns(information: Div, qr: Div) -> Div {
    // Wrap at the actual available width, including dialog insets and the QR
    // focus ring. Stretching both columns keeps their bottom actions aligned.
    div()
        .flex()
        .flex_wrap()
        .justify_center()
        .items_stretch()
        .gap(px(LINK_COLUMN_GAP))
        .child(
            information
                .flex_1()
                .min_w(px(LINK_TEXT_MIN_WIDTH))
                .justify_between()
                .gap(px(20.)),
        )
        .child(qr)
}

pub(super) fn share_title(theme: Theme, share: &Share, size: f32) -> Div {
    let name = SharedString::from(share.display_name());
    let title = StyledText::new(name.clone());
    let layout = title.layout().clone();
    // Truncation depends on the available width, even for the same share.
    // Consult the shaped text only when the pointer actually dwells.
    let title =
        InteractiveText::new(("share-name", share.id), title).tooltip(move |_, window, cx| {
            (layout.text() != name.as_ref()).then(|| text_tooltip(name.clone())(window, cx))
        });
    div()
        .min_w_0()
        .truncate()
        .text_ellipsis_middle()
        .text_size(px(size))
        .font_weight(FontWeight::BOLD)
        .text_color(theme.text())
        .child(title)
}

pub(super) fn share_summary(theme: Theme, share: &Share, tone: Tone, locale: Language) -> Div {
    row()
        .gap(px(12.))
        .child(theme.icon_tile(share.symbol, tone, FILE_ICON_SIZE))
        .child(
            column()
                .flex_1()
                .min_w_0()
                .gap(px(4.))
                .child(share_title(theme, share, FILE_TITLE_SIZE))
                .child(theme.caption(share.description(locale))),
        )
}

impl Desktop {
    pub(super) fn share_control(share: &Share, cx: &Context<Self>) -> Button {
        let (text, _, action) = share.control();
        Button::new(("share-control", share.id), language(cx).text(text))
            .style(ButtonStyle::Quiet)
            .compact()
            .on_press(cx.listener(move |this, (), window, cx| {
                this.dispatch(action, window, cx);
            }))
    }

    pub(super) fn share_copy_button(
        &self,
        id: usize,
        surface: CopySurface<'_>,
        cx: &Context<Self>,
    ) -> Button {
        let locale = language(cx);
        let (publication, diagnostic_label) = match surface {
            CopySurface::Panel(publication) => (publication, Text::CopyDiagnosticLink),
            CopySurface::Library(publication) => (Some(publication), Text::DiagnosticLink),
        };
        let copied = self.copy_feedback.matches(id, LinkKind::Primary);
        let traced = publication.is_some_and(|pub_| pub_.is_traced(self.browser_trace));
        let label = if copied {
            Text::Copied
        } else if traced {
            diagnostic_label
        } else {
            Text::CopyLink
        };
        let style = if traced {
            ButtonStyle::Tinted(Tone::Lavender)
        } else {
            ButtonStyle::Primary
        };
        let button = Self::button(
            ("copy-share-link", id),
            locale.text(label),
            if copied { Icon::Check } else { Icon::Copy },
            style,
            Action::CopyLink(id, LinkKind::Primary),
            cx,
        );
        match surface {
            CopySurface::Panel(publication) => {
                button.large().full_width().disabled(publication.is_none())
            }
            CopySurface::Library(_) => {
                button
                    .compact()
                    .min_width(px(LIBRARY_COPY_WIDTH))
                    .tooltip(locale.text(if traced {
                        Text::CopyDiagnosticLink
                    } else {
                        Text::CopyShareLink
                    }))
            }
        }
    }

    pub(super) fn share_link_disclosure(&self, id: usize, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let expanded = self.link_disclosure.expanded(id);
        let label = locale.text(if expanded {
            Text::HideFullLink
        } else {
            Text::ShowFullLink
        });
        let disclosure = Button::new(("share-link-disclosure", id), label)
            .trailing_icon(if expanded {
                Icon::ChevronUp
            } else {
                Icon::ChevronDown
            })
            .style(ButtonStyle::Quiet)
            .on_press(cx.listener(move |this, (), window, cx| {
                this.dispatch(Action::ToggleLink(id), window, cx);
            }))
            .compact();
        row()
            .justify_center()
            .flex_wrap()
            .gap(px(4.))
            .child(disclosure)
            .children(self.pickup_controls(id, cx))
    }

    pub(super) fn expanded_link(
        &self,
        theme: Theme,
        id: usize,
        publication: Option<&SharePublication>,
        cx: &Context<Self>,
    ) -> Option<Div> {
        let publication = publication.filter(|_| self.link_disclosure.expanded(id))?;
        let link = publication.primary(self.browser_trace);
        let locale = language(cx);
        Some(
            column()
                .w_full()
                .min_w_0()
                .gap(px(8.))
                .child(
                    theme
                        .label(link.url(), 14.)
                        .font_family(FONT)
                        .w_full()
                        .min_w_0()
                        .p(px(12.))
                        .line_height(px(22.))
                        .rounded(px(10.))
                        .bg(theme.inset()),
                )
                .when(publication.has_backup(), |el| {
                    let backup_traced = publication.is_backup_traced(self.browser_trace);
                    let copied = self.copy_feedback.matches(id, LinkKind::Backup);
                    let backup_label = if copied {
                        Text::Copied
                    } else if backup_traced {
                        Text::CopyDiagnosticBackupLink
                    } else {
                        Text::CopyBackupLink
                    };
                    el.child(
                        row().justify_end().child(
                            Self::button(
                                ("copy-backup-link", id),
                                locale.text(backup_label),
                                if copied { Icon::Check } else { Icon::Copy },
                                if backup_traced {
                                    ButtonStyle::Tinted(Tone::Lavender)
                                } else {
                                    ButtonStyle::Secondary
                                },
                                Action::CopyLink(id, LinkKind::Backup),
                                cx,
                            )
                            .compact(),
                        ),
                    )
                }),
        )
    }

    pub(crate) fn toggle_link(&mut self, id: usize) {
        if self.shares.iter().any(|share| share.id == id) {
            self.link_disclosure.toggle(id);
            if self.link_disclosure.expanded(id) {
                self.pickup_panel = None;
            }
            tracing::info!(
                event = "share.link_disclosure",
                session = std::process::id(),
                share_id = id,
                expanded = self.link_disclosure.expanded(id),
            );
        }
    }

    pub(crate) fn enlarge_qr(&mut self, id: usize, window: &mut Window, cx: &mut Context<Self>) {
        let Some(share) = self.shares.iter().find(|share| share.id == id) else {
            return;
        };
        let Some(code) = share
            .usable_link(self.browser_trace)
            .and_then(|link| link.qr().ok())
        else {
            return;
        };
        tracing::info!(
            event = "share.qr_opened",
            session = std::process::id(),
            share_id = id,
            browser_trace = share.is_traced(self.browser_trace),
            modules = code.modules_with_margin(),
        );
        self.open_overlay(Overlay::ShareQr(id), window, cx);
    }
}
