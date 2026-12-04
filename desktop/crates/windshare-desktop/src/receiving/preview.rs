use crate::localization::{Language, Text, language};
use crate::{
    desktop::Desktop,
    flow_state::{LinkFeedback, RECEIVE_SAVE_MS, RECEIVED_FILES, ReceiveFlow, SampleBundle},
    layout::FlowLayout,
    model::Action,
    motion::{SpiritMood, lerp, reveal, scaled_spirit},
};
use gpui::{Animation, AnimationExt, Div, FontWeight, div, prelude::*, px, relative};
use std::time::Duration;
use windshare_ui::{ButtonStyle, Icon, Theme, Tone, column, icon, row};

fn preview_link_feedback(theme: Theme, feedback: LinkFeedback, locale: Language) -> Option<Div> {
    let message = match feedback {
        LinkFeedback::None => return None,
        LinkFeedback::Invalid => locale.text(Text::InvalidLink),
    };
    Some(
        theme
            .label(message, 14.)
            .line_height(px(22.))
            .text_color(Tone::Rose.text(theme)),
    )
}

impl Desktop {
    pub(super) fn preview_receiving_content(
        &self,
        theme: Theme,
        layout: FlowLayout,
        cx: &Context<Self>,
    ) -> Div {
        match self.receive_flow {
            ReceiveFlow::Link { feedback } => self.preview_receive_link(theme, feedback, cx),
            ReceiveFlow::Opening { .. } => self.preview_opening_link(theme, layout, cx),
            ReceiveFlow::Files => self.preview_receive_files(theme, cx),
            ReceiveFlow::Saving { operation } => {
                self.preview_receiving_files(theme, operation, layout, cx)
            }
            ReceiveFlow::Saved => self.preview_receive_complete(theme, layout, cx),
        }
    }

    fn preview_receive_link(
        &self,
        theme: Theme,
        feedback: LinkFeedback,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        column()
            .gap(px(24.))
            .w_full()
            .max_w(px(700.))
            .mx_auto()
            .child(Self::receive_link_hero(theme, cx))
            .child(
                column()
                    .gap(px(12.))
                    .child(
                        theme
                            .label(locale.text(Text::ShareLink), 16.)
                            .font_weight(FontWeight::SEMIBOLD),
                    )
                    .child(self.receive_link_input_row(cx))
                    .children(preview_link_feedback(theme, feedback, locale))
                    .child(
                        Self::button(
                            "open-link",
                            locale.text(Text::OpenShare),
                            Icon::Arrow,
                            ButtonStyle::Tinted(Tone::Lavender),
                            Action::OpenPreview,
                            cx,
                        )
                        .large()
                        .focus_handle(&self.primary_focus),
                    ),
            )
            .child(
                row()
                    .justify_between()
                    .gap(px(16.))
                    .pt(px(4.))
                    .child(theme.caption(locale.text(Text::NoLink)))
                    .child(
                        Self::button(
                            "demo-link",
                            locale.text(Text::TrySample),
                            Icon::Spark,
                            ButtonStyle::Ghost,
                            Action::DemoLink,
                            cx,
                        )
                        .compact(),
                    ),
            )
    }

    fn preview_opening_link(&self, theme: Theme, layout: FlowLayout, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        column()
            .items_center()
            .gap(px(20.))
            .child(scaled_spirit(
                "receive-opening-spirit",
                SpiritMood::Receiving,
                Tone::Lavender,
                layout.scene_scale(),
                cx.reduce_motion(),
            ))
            .child(theme.heading(locale.text(Text::OpeningShare), 26.))
            .child(
                theme
                    .label(locale.text(Text::ConnectingSecurely), 16.)
                    .text_color(theme.muted_text()),
            )
            .child(
                Self::button(
                    "cancel-open",
                    locale.text(Text::Cancel),
                    Icon::Close,
                    ButtonStyle::Ghost,
                    Action::ResetReceive,
                    cx,
                )
                .compact()
                .focus_handle(&self.primary_focus),
            )
    }

    fn preview_receive_files(&self, theme: Theme, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        column()
            .gap(px(16.))
            .child(reveal(
                row()
                    .gap(px(16.))
                    .child(theme.icon_tile(Icon::Folder, Tone::Peach, 56.))
                    .child(
                        column()
                            .gap(px(6.))
                            .flex_1()
                            .child(theme.heading(SampleBundle::Photos.name(), 24.))
                            .child(theme.caption(locale.received_from(
                                "Alex",
                                &format!(
                                    "{} · {}",
                                    locale.files(RECEIVED_FILES.len()),
                                    SampleBundle::Photos.size()
                                ),
                            ))),
                    )
                    .child(theme.badge(locale.text(Text::SenderOnline), Tone::Mint)),
                "receive-files",
                cx.reduce_motion(),
            ))
            .child(
                column().children(RECEIVED_FILES.into_iter().enumerate().map(
                    |(index, (name, size, symbol))| {
                        row()
                            .gap(px(14.))
                            .py(px(12.))
                            .border_t_1()
                            .border_color(theme.border())
                            .child(theme.icon_tile(
                                symbol,
                                if index == 2 {
                                    Tone::Lavender
                                } else {
                                    Tone::Peach
                                },
                                38.,
                            ))
                            .child(theme.label(name, 16.).flex_1())
                            .child(theme.caption(size))
                    },
                )),
            )
            .child(
                row()
                    .gap(px(8.))
                    .child(icon(Icon::Folder, 17.).text_color(theme.muted_text()))
                    .child(theme.caption(locale.save_to_downloads(SampleBundle::Photos.name()))),
            )
            .child(
                Self::button(
                    "save-files",
                    locale.receive_files(RECEIVED_FILES.len()),
                    Icon::Download,
                    ButtonStyle::Primary,
                    Action::SavePreview,
                    cx,
                )
                .large()
                .focus_handle(&self.primary_focus),
            )
            .child(
                row().justify_center().child(
                    Self::button(
                        "receive-other",
                        locale.text(Text::AnotherLink),
                        Icon::Link,
                        ButtonStyle::Ghost,
                        Action::ResetReceive,
                        cx,
                    )
                    .compact(),
                ),
            )
    }

    fn preview_receiving_files(
        &self,
        theme: Theme,
        operation: usize,
        layout: FlowLayout,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let progress_bar = div()
            .h(px(7.))
            .w(relative(0.05))
            .rounded_full()
            .bg(Tone::Lavender.accent(theme));
        let progress_bar = if cx.reduce_motion() {
            progress_bar.w(relative(0.65)).into_any_element()
        } else {
            progress_bar
                .with_animation(
                    ("receive-progress", operation),
                    Animation::new(Duration::from_millis(RECEIVE_SAVE_MS)),
                    |el, delta| el.w(relative(lerp(0.05, 1., delta))),
                )
                .into_any_element()
        };
        column()
            .items_center()
            .gap(px(18.))
            .child(scaled_spirit(
                "receive-saving-spirit",
                SpiritMood::Receiving,
                Tone::Lavender,
                layout.scene_scale(),
                cx.reduce_motion(),
            ))
            .child(theme.heading(locale.text(Text::ReceivingFiles), 26.))
            .child(
                theme
                    .label(
                        format!(
                            "{} · {}",
                            SampleBundle::Photos.name(),
                            locale.files(RECEIVED_FILES.len())
                        ),
                        16.,
                    )
                    .text_color(theme.muted_text()),
            )
            .child(
                column()
                    .w_full()
                    .max_w(px(460.))
                    .gap(px(12.))
                    .child(
                        div()
                            .h(px(7.))
                            .w_full()
                            .rounded_full()
                            .bg(Tone::Lavender.surface(theme))
                            .overflow_hidden()
                            .child(progress_bar),
                    )
                    .child(
                        theme
                            .caption(locale.text(Text::ReceiveSimulation))
                            .text_center(),
                    ),
            )
            .child(
                Self::button(
                    "cancel-receive",
                    locale.text(Text::CancelReceive),
                    Icon::Close,
                    ButtonStyle::Ghost,
                    Action::ResetReceive,
                    cx,
                )
                .compact()
                .focus_handle(&self.primary_focus),
            )
    }

    fn preview_receive_complete(
        &self,
        theme: Theme,
        layout: FlowLayout,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        column()
            .items_center()
            .gap(px(18.))
            .child(reveal(
                column()
                    .items_center()
                    .gap(px(16.))
                    .child(scaled_spirit(
                        "receive-complete-spirit",
                        SpiritMood::Happy,
                        Tone::Lavender,
                        layout.scene_scale(),
                        cx.reduce_motion(),
                    ))
                    .child(theme.heading(locale.text(Text::ReceiveComplete), 26.))
                    .child(
                        theme
                            .label(
                                format!(
                                    "{} · {} · {}",
                                    SampleBundle::Photos.name(),
                                    locale.files(RECEIVED_FILES.len()),
                                    SampleBundle::Photos.size()
                                ),
                                16.,
                            )
                            .text_color(theme.muted_text()),
                    ),
                "receive-complete",
                cx.reduce_motion(),
            ))
            .child(theme.badge(locale.text(Text::PreviewComplete), Tone::Lavender))
            .child(
                Self::button(
                    "receive-again",
                    locale.text(Text::ReceiveAnother),
                    Icon::Link,
                    ButtonStyle::Primary,
                    Action::ResetReceive,
                    cx,
                )
                .large()
                .focus_handle(&self.primary_focus),
            )
    }
}
