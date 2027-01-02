use super::{AccountPage, PickupPanel, RepeatControl, Reveal, now_ms};
use crate::localization::{Language, Text, language};
use chrono::{DateTime, Local};
use gpui::{Div, Window, prelude::*, px};
use std::{fmt::Write as _, time::Duration};
use windshare_host::{Delivery, Pickup, PickupMode, PickupPhase, PickupProblem};
use windshare_ui::{Button, ButtonStyle, Icon, MONO_FONT, Theme, column, row, text_tooltip};

fn problem_label(problem: PickupProblem) -> Text {
    match problem {
        PickupProblem::Unsupported => Text::PickupUnsupported,
        PickupProblem::Busy => Text::PickupBusy,
        PickupProblem::Denied => Text::PickupDenied,
        PickupProblem::Unavailable => Text::PickupUnavailable,
    }
}

fn phase_label(offer: &Pickup) -> Text {
    if offer.suspended {
        return Text::Reconnecting;
    }
    match offer.phase {
        PickupPhase::Registering => Text::PickupStarting,
        PickupPhase::Active { .. } if offer.readable(now_ms()) => Text::PickupStarting,
        PickupPhase::Active { .. } | PickupPhase::Expired => Text::PickupExpired,
        PickupPhase::Consumed => Text::PickupConfirming,
        PickupPhase::Confirmed => Text::PickupConfirmed,
        PickupPhase::Unconfirmed => Text::PickupUnconfirmed,
        PickupPhase::Exhausted => Text::PickupExhausted,
        PickupPhase::LeaseLost => Text::PickupLost,
        PickupPhase::Closed => Text::PickupCode,
        PickupPhase::RegistrationFailed { problem } => problem_label(problem),
    }
}

fn delivery_summary(locale: Language, offer: &Pickup) -> String {
    let count = offer.confirmed;
    let mut summary = match locale {
        Language::English => format!("Confirmed pickups · {count}"),
        Language::SimplifiedChinese => format!("已确认取件 {count} 次"),
    };
    if let Some(last) = offer
        .last_delivery_at_ms
        .and_then(DateTime::from_timestamp_millis)
    {
        let time = last.with_timezone(&Local).format("%H:%M");
        let label = match offer.last_delivery {
            Some(Delivery::Unconfirmed) => locale.text(Text::PickupUnconfirmed),
            _ => locale.text(Text::PickupConfirmed),
        };
        let _ = write!(summary, "   ·   {time} {label}");
    }
    summary
}

fn remaining_seconds(deadline: i64) -> u64 {
    u64::try_from(deadline.saturating_sub(now_ms()))
        .unwrap_or_default()
        .div_ceil(1000)
}

fn online_hint(locale: Language, idle_deadline: Option<i64>) -> String {
    let hint = locale.text(Text::PickupOnline);
    let Some(seconds) = idle_deadline.map(remaining_seconds).filter(|s| *s > 0) else {
        return hint.to_owned();
    };
    let remaining = locale.priority_time(seconds.div_ceil(60) * 60);
    match locale {
        Language::English => format!("{hint} · Ends in {remaining} if idle"),
        Language::SimplifiedChinese => format!("{hint} · 继续闲置 {remaining} 后结束分享"),
    }
}

impl PickupPanel {
    fn tick(&mut self, window: &Window, cx: &Context<Self>) {
        if !window.is_visible() || !window.is_window_active() || !self.connected {
            self.clock = None;
            return;
        }
        let delay = match self.offer.as_deref().map(|offer| offer.phase) {
            Some(PickupPhase::Active {
                expires_at_ms: Some(at),
                ..
            }) if at > now_ms() => Duration::from_secs(1),
            Some(PickupPhase::Active {
                idle_expires_at_ms: Some(at),
                ..
            }) if at > now_ms() => Duration::from_secs(60),
            _ => {
                self.clock = None;
                return;
            }
        };
        if self.clock.is_none() {
            self.clock = Some(cx.spawn(async move |view, cx| {
                cx.background_executor().timer(delay).await;
                let _ = view.update(cx, |this, cx| {
                    this.clock = None;
                    cx.notify();
                });
            }));
        }
    }

    fn code_row(&self, theme: Theme, locale: Language, offer: &Pickup, cx: &Context<Self>) -> Div {
        let copied = self.copied.is_some();
        let copy = Button::new(
            "pickup-copy",
            locale.text(if copied {
                Text::Copied
            } else {
                Text::PickupCopy
            }),
        )
        .compact()
        .icon(if copied { Icon::Check } else { Icon::Copy })
        .style(ButtonStyle::Secondary)
        .on_press(cx.listener(|this, (), _, cx| this.copy(cx)));
        let mut line = row().flex_wrap().gap(px(12.));
        if let Reveal::Visible(code) = &self.reveal {
            line = line
                .child(theme.heading(code.grouped(), 28.).font_family(MONO_FONT))
                .child(copy);
        }
        if let PickupPhase::Active {
            expires_at_ms: Some(deadline),
            ..
        } = offer.phase
        {
            let seconds = remaining_seconds(deadline);
            line = line.child(
                theme
                    .label(format!("{}:{:02}", seconds / 60, seconds % 60), 15.)
                    .font_family(MONO_FONT)
                    .text_color(theme.muted_text()),
            );
        }
        column()
            .gap(px(4.))
            .child(theme.label(offer.page_url.clone(), 15.).min_w_0())
            .child(line)
    }

    fn message(&self, offer: Option<&Pickup>) -> Option<Text> {
        if !self.connected {
            return Some(Text::ControlsReconnecting);
        }
        match self.reveal {
            Reveal::Failed(problem) => Some(problem_label(problem)),
            Reveal::Opening | Reveal::Reading => Some(Text::PickupStarting),
            Reveal::Visible(_) if offer.is_some_and(|p| p.readable(now_ms())) => None,
            _ => Some(offer.map_or(Text::PickupUnavailable, phase_label)),
        }
    }

    fn actions(
        &self,
        theme: Theme,
        locale: Language,
        offer: Option<&Pickup>,
        cx: &Context<Self>,
    ) -> Div {
        let mode = offer.map_or(PickupMode::Single, |p| p.mode);
        let reusable = mode == PickupMode::Reusable;
        let account = self.account_button(locale, reusable, cx);
        let failed = matches!(self.reveal, Reveal::Failed(_));
        let reread = failed && offer.is_some_and(|p| p.readable(now_ms()));
        let retry = failed
            || offer.is_none_or(|p| {
                matches!(
                    p.phase,
                    PickupPhase::RegistrationFailed { .. } | PickupPhase::Closed
                )
            });
        let replace = Button::new(
            "pickup-replace",
            locale.text(if retry {
                Text::Retry
            } else {
                Text::PickupReplace
            }),
        )
        .icon(Icon::Refresh)
        .style(ButtonStyle::Quiet)
        .compact()
        .on_press(cx.listener(move |this, (), _, cx| {
            if reread {
                this.read(cx);
            } else {
                this.open(mode, cx);
            }
        }));
        // A failed reusable registration must still allow going back to single.
        let switchable = reusable || self.repeat == RepeatControl::Toggle;
        let paired = switchable || account.is_some();
        row()
            .when(paired, Styled::justify_between)
            .when(!paired, Styled::justify_end)
            .flex_wrap()
            .gap(px(8.))
            .when(switchable, |el| {
                let next = if reusable {
                    PickupMode::Single
                } else {
                    PickupMode::Reusable
                };
                let label = locale.text(Text::PickupRepeat);
                el.child(
                    row()
                        .id("pickup-repeat")
                        .gap(px(9.))
                        .min_w_0()
                        .cursor_pointer()
                        .child(
                            theme
                                .toggle("pickup-mode", reusable, true)
                                .aria_label(label)
                                .on_click(cx.listener(move |this, _, _, cx| {
                                    cx.stop_propagation();
                                    this.open(next, cx);
                                })),
                        )
                        .child(theme.label(label, 14.))
                        .tooltip(text_tooltip(locale.text(Text::PickupModeChange)))
                        .on_click(cx.listener(move |this, _, _, cx| this.open(next, cx))),
                )
            })
            .children(account)
            .when(!reusable || self.repeat == RepeatControl::Toggle, |el| {
                el.child(replace)
            })
    }

    fn account_button(
        &self,
        locale: Language,
        reusable: bool,
        cx: &Context<Self>,
    ) -> Option<Button> {
        let action = self.repeat;
        let label = match action {
            RepeatControl::Manage(entry) => entry.label(),
            RepeatControl::SignIn if reusable => Text::AccountLogin,
            RepeatControl::SignIn => Text::PickupSignIn,
            _ => return None,
        };
        Some(
            Button::new("pickup-account", locale.text(label))
                .style(ButtonStyle::Quiet)
                .compact()
                .on_press(cx.listener(move |this, (), window, cx| {
                    let _ = this.desktop.update(cx, |desktop, cx| {
                        match action {
                            RepeatControl::Manage(entry) => desktop.open_account(entry, window, cx),
                            RepeatControl::SignIn => {
                                desktop.open_account_modal(AccountPage::Login, window, cx);
                            }
                            _ => return,
                        }
                        cx.notify();
                    });
                })),
        )
    }
}

impl Render for PickupPanel {
    fn render(&mut self, window: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        self.tick(window, cx);
        let theme = Theme::current(window, cx);
        let locale = language(cx);
        let offer = self.offer.as_deref();
        let mut panel = column()
            .w_full()
            .min_w_0()
            .gap(px(10.))
            .p(px(16.))
            .rounded(px(14.))
            .bg(theme.inset());
        if let Some(message) = self.message(offer) {
            panel = panel.child(theme.label(locale.text(message), 15.));
        } else if let Some(p) = offer {
            panel = panel.child(self.code_row(theme, locale, p, cx));
        }
        if let Some(p) = offer.filter(|p| p.mode == PickupMode::Reusable) {
            if let PickupPhase::Active {
                idle_expires_at_ms, ..
            } = p.phase
            {
                panel = panel.child(theme.caption(online_hint(locale, idle_expires_at_ms)));
            }
            if p.running() || p.last_delivery.is_some() {
                panel = panel.child(theme.caption(delivery_summary(locale, p)));
            }
        }
        let busy = matches!(self.reveal, Reveal::Opening | Reveal::Reading)
            || offer.is_some_and(|p| {
                matches!(p.phase, PickupPhase::Registering | PickupPhase::Consumed)
            });
        panel.when(self.connected && !busy, |el| {
            el.child(self.actions(theme, locale, offer, cx))
        })
    }
}
