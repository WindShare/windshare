use crate::{
    desktop::Desktop,
    live::Runtime,
    localization::{Text, language},
    model::{Action, Share, ShareSource, ShareState},
};
use gpui::{Context, Div, prelude::*, px};
use windshare_host::ShareIdle;
use windshare_ui::{Button, ButtonStyle, COMPACT_BUTTON_HEIGHT, Icon, Theme, column, icon, row};

const EXTENSIONS: [u8; 2] = [24, 72];
pub const PREVIEW_IDLE: ShareIdle = ShareIdle {
    hours: 6,
    can_extend: true,
};

impl Desktop {
    pub(crate) fn extend_idle(&mut self, id: usize, hours: u8, cx: &Context<Self>) {
        let Some(share) = self.shares.iter_mut().find(|s| s.id == id) else {
            return;
        };
        match (&self.runtime, &share.source) {
            (Runtime::Native(session), ShareSource::Native { operation_id }) => {
                session
                    .controller(cx)
                    .extend_idle_timeout(operation_id, hours);
            }
            (Runtime::Preview(_), ShareSource::Preview) => {
                if let ShareState::Live {
                    idle: Some(idle), ..
                } = &mut share.state
                {
                    idle.hours = hours;
                    idle.can_extend = EXTENSIONS.iter().any(|limit| *limit > hours);
                }
            }
            _ => {}
        }
    }

    pub(super) fn share_lifetime(
        &self,
        theme: Theme,
        share: &Share,
        ready: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let id = share.id;
        // Reuse the two lines so choosing a timeout never pushes the
        // neighboring share controls onto a new row.
        let mut hint = row()
            .gap(px(7.))
            .child(icon(Icon::Monitor, 16.).text_color(theme.muted_text()))
            .child(theme.caption(locale.text(Text::KeepOpenToReceive)));
        let mut policy = row()
            .min_h(px(COMPACT_BUTTON_HEIGHT))
            .flex_wrap()
            .gap(px(4.));
        if ready
            && let ShareState::Live {
                idle: Some(idle), ..
            } = share.state
        {
            let choosing = idle.can_extend && self.idle_choices_for == Some(id);
            let timeout = theme.caption(locale.share_idle(idle.hours));
            if choosing {
                hint = timeout;
                for hours in EXTENSIONS.into_iter().filter(|hours| *hours > idle.hours) {
                    policy = policy.child(
                        Button::new(
                            ("idle-choice", usize::from(hours)),
                            locale.idle_choice(hours),
                        )
                        .style(ButtonStyle::Secondary)
                        .compact()
                        .on_press(cx.listener(
                            move |this, (), window, cx| {
                                this.dispatch(Action::ExtendIdle(id, hours), window, cx);
                            },
                        )),
                    );
                }
            } else {
                policy = policy.child(timeout);
            }
            if idle.can_extend {
                let label = if choosing {
                    Text::Cancel
                } else {
                    Text::ExtendIdle
                };
                policy = policy.child(
                    Button::new(("idle-toggle", id), locale.text(label))
                        .style(ButtonStyle::Quiet)
                        .compact()
                        .on_press(cx.listener(move |this, (), window, cx| {
                            this.dispatch(Action::ToggleIdleChoices(id), window, cx);
                        })),
                );
            }
        }
        column()
            .min_w_0()
            .gap(px(4.))
            .opacity(if ready { 1. } else { 0. })
            .child(hint)
            .child(policy)
    }
}
