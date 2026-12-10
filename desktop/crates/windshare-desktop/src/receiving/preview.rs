use crate::localization::{Language, Text, format_bytes, language};
use crate::{
    desktop::Desktop,
    flow_state::{LinkFeedback, RECEIVE_SAVE_MS, RECEIVED_FILES, ReceiveFlow, SampleBundle},
    layout::FlowLayout,
    model::Action,
    motion::{SpiritMood, lerp, reveal, scaled_spirit},
};
use gpui::{Animation, AnimationExt, Div, Window, div, prelude::*, px, relative};
use std::time::Duration;
use windshare_ui::{ButtonStyle, Icon, StatefulHover, Theme, Tone, column, icon, row};

const PREVIEW_LINK_BAR_MAX_WIDTH: f32 = 680.;
const PREVIEW_FILES_CARD_MAX_WIDTH: f32 = 720.;
const PREVIEW_TITLE_HEIGHT: f32 = 36.;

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
        window: &Window,
        cx: &Context<Self>,
    ) -> Div {
        match self.receive_flow {
            ReceiveFlow::Link { feedback } => {
                self.preview_receive_link(theme, feedback, layout, cx)
            }
            ReceiveFlow::Opening { .. } => self.preview_opening_link(theme, layout, cx),
            ReceiveFlow::Files => self.preview_receive_files(theme, layout, window, cx),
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
        layout: FlowLayout,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let link_empty = self.link_input.read(cx).value().trim().is_empty();
        column()
            .w_full()
            .items_center()
            .child(scaled_spirit(
                "receive-link-spirit",
                SpiritMood::Idle,
                Tone::Lavender,
                layout.scene_scale(),
                cx.reduce_motion(),
            ))
            .child(
                theme
                    .heading(locale.text(Text::StartWithLink), 26.)
                    .line_height(px(PREVIEW_TITLE_HEIGHT))
                    .mb(px(24.)),
            )
            .child(
                column()
                    .w_full()
                    .max_w(px(PREVIEW_LINK_BAR_MAX_WIDTH))
                    .gap(px(12.))
                    .child(self.receive_link_action_row(true, link_empty, cx))
                    .children(preview_link_feedback(theme, feedback, locale)),
            )
            .child(
                row()
                    .justify_center()
                    .gap(px(10.))
                    .pt(px(20.))
                    .child(theme.caption(locale.text(Text::NoLink)))
                    .child(
                        Self::button(
                            "demo-link",
                            locale.text(Text::TrySample),
                            Icon::Spark,
                            ButtonStyle::Quiet,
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
            .gap(px(18.))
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

    fn preview_receive_files(
        &self,
        theme: Theme,
        layout: FlowLayout,
        window: &Window,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        theme
            .card()
            .w_full()
            .max_w(px(PREVIEW_FILES_CARD_MAX_WIDTH))
            .mx_auto()
            .rounded(px(22.))
            .p(px(layout.panel_padding()))
            .gap(px(16.))
            .child(reveal(
                row()
                    .gap(px(16.))
                    .child(theme.icon_tile(Icon::Folder, Tone::Peach, 52.))
                    .child(
                        column()
                            .gap(px(4.))
                            .flex_1()
                            .child(theme.heading(SampleBundle::Photos.name(), 22.))
                            .child(theme.caption(locale.received_from(
                                "Alex",
                                &format!(
                                    "{} · {}",
                                    locale.files(RECEIVED_FILES.len()),
                                    format_bytes(SampleBundle::Photos.size_bytes())
                                ),
                            ))),
                    )
                    .child(theme.badge(locale.text(Text::SenderOnline), Tone::Mint)),
                "receive-files",
                cx.reduce_motion(),
            ))
            .child(
                column()
                    .gap(px(2.))
                    .pt(px(8.))
                    .border_t_1()
                    .border_color(theme.border())
                    .children(RECEIVED_FILES.into_iter().enumerate().map(
                        |(index, (name, size_bytes, symbol))| {
                            row()
                                .id(("preview-rx-row", index))
                                .gap(px(12.))
                                .px(px(10.))
                                .py(px(8.))
                                .rounded(px(10.))
                                .hover_tracked(window, move |style| style.bg(theme.inset()))
                                .child(theme.icon_tile(
                                    symbol,
                                    if index == 2 {
                                        Tone::Lavender
                                    } else {
                                        Tone::Peach
                                    },
                                    34.,
                                ))
                                .child(theme.label(name, 15.).flex_1())
                                .child(theme.caption(format_bytes(size_bytes)))
                        },
                    )),
            )
            .child(
                row()
                    .justify_between()
                    .flex_wrap()
                    .gap(px(12.))
                    .pt(px(14.))
                    .border_t_1()
                    .border_color(theme.border())
                    .child(
                        row()
                            .gap(px(8.))
                            .child(icon(Icon::Folder, 17.).text_color(theme.muted_text()))
                            .child(
                                theme
                                    .caption(locale.save_to_downloads(SampleBundle::Photos.name())),
                            ),
                    )
                    .child(
                        row()
                            .gap(px(8.))
                            .child(
                                Self::button(
                                    "receive-other",
                                    locale.text(Text::AnotherLink),
                                    Icon::Link,
                                    ButtonStyle::Ghost,
                                    Action::ResetReceive,
                                    cx,
                                )
                                .compact(),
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
                            ),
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
                                    format_bytes(SampleBundle::Photos.size_bytes())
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
