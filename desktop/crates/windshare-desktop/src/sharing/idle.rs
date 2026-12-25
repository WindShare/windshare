use crate::{
    desktop::Desktop,
    live::Runtime,
    localization::{Text, language},
    model::{Action, Share, ShareSource, ShareState},
};
use gpui::{Context, Div, prelude::*, px};
use windshare_host::ShareIdle;
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, icon, row};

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

    pub(super) fn idle_policy(
        &self,
        theme: Theme,
        share: &Share,
        cx: &Context<Self>,
    ) -> Option<Div> {
        let ShareState::Live {
            idle: Some(idle), ..
        } = share.state
        else {
            return None;
        };
        let locale = language(cx);
        let id = share.id;
        let toggle = Action::ToggleIdleChoices(id);
        if idle.can_extend && self.idle_choices_for == Some(id) {
            let choices = EXTENSIONS
                .into_iter()
                .filter(|&hours| hours > idle.hours)
                .map(|hours| {
                    Button::new(
                        ("idle-choice", usize::from(hours)),
                        locale.idle_duration(hours),
                    )
                    .compact()
                    .on_press(cx.listener(move |this, (), window, cx| {
                        this.dispatch(Action::ExtendIdle(id, hours), window, cx);
                    }))
                });
            return Some(
                row()
                    .gap(px(4.))
                    .child(
                        theme
                            .caption(locale.text(Text::ExtendIdleTo))
                            .text_size(px(13.))
                            .mr(px(4.)),
                    )
                    .children(choices)
                    .child(
                        Self::button(
                            ("idle-toggle", id),
                            "",
                            Icon::Close,
                            ButtonStyle::Quiet,
                            toggle,
                            cx,
                        )
                        .tooltip(locale.text(Text::Cancel))
                        .compact(),
                    ),
            );
        }

        Some(
            row()
                .gap(px(6.))
                .child(icon(Icon::Clock, 16.).text_color(theme.muted_text()))
                .child(
                    theme
                        .caption(locale.share_idle(idle.hours))
                        .text_size(px(13.)),
                )
                .when(idle.can_extend, |el| {
                    el.child(
                        Button::new(("idle-toggle", id), locale.text(Text::ExtendIdle))
                            .style(ButtonStyle::Tinted(Tone::Neutral))
                            .compact()
                            .on_press(cx.listener(move |this, (), window, cx| {
                                this.dispatch(toggle, window, cx);
                            })),
                    )
                }),
        )
    }
}
