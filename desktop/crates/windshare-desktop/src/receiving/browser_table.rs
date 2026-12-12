use super::{browser::ExplorerScope, state::EntrySelectionState};
use crate::{
    desktop::Desktop,
    localization::{Text, language},
};
use gpui::{
    App, ClickEvent, Div, ElementId, SharedString, Stateful, Toggled, Window, div, prelude::*, px,
};
use std::sync::Arc;
use windshare_host::Model;
use windshare_ui::{Icon, StatefulHover, Theme, Tone, icon, row};

pub(super) const GUTTER: f32 = 22.;
pub(super) const ICON_TILE_SIZE: f32 = 34.;
pub(super) const SELECTION_TONE: Tone = Tone::Lavender;
pub(super) const NAME_GAP: f32 = 12.;
pub(super) const FILENAME_SIZE: f32 = 15.;
pub(super) const ROW_HEIGHT: f32 = 48.;
pub(super) const ROW_GAP: f32 = 2.;
const CHECK_SIZE: f32 = 20.;
const CHECK_COLUMN: f32 = 40.;
const SIZE_COLUMN: f32 = 88.;
const ACTION_COLUMN: f32 = 40.;
const HEADER_HEIGHT: f32 = 40.;
// Align the visible check with the title and footer while giving it a larger hit target.
pub(super) const LIST_INSET: f32 = GUTTER - (CHECK_COLUMN - CHECK_SIZE) / 2.;

pub(super) fn list_toast(toast: impl IntoElement) -> Div {
    const FOOTER_GAP: f32 = 16.;
    row()
        .absolute()
        .bottom(px(FOOTER_GAP))
        .left(px(LIST_INSET + CHECK_COLUMN))
        .right(px(LIST_INSET + ACTION_COLUMN))
        .justify_center()
        .child(toast)
}

pub(super) fn columns(check: Stateful<Div>, name: Div, size: Div, action: impl IntoElement) -> Div {
    row()
        .flex_shrink_0()
        .child(check)
        .child(name.flex_1().min_w_0())
        .child(
            row()
                .w(px(SIZE_COLUMN))
                .flex_shrink_0()
                .justify_end()
                .child(size),
        )
        .child(
            row()
                .w(px(ACTION_COLUMN))
                .ml(px(NAME_GAP))
                .flex_shrink_0()
                .justify_center()
                .child(action),
        )
}

pub(super) fn selection_control(
    theme: Theme,
    id: impl Into<ElementId>,
    label: impl Into<SharedString>,
    state: EntrySelectionState,
    window: &Window,
    toggle: Option<impl Fn(&ClickEvent, &mut Window, &mut App) + 'static>,
) -> Stateful<Div> {
    let active = state != EntrySelectionState::Unselected;
    let surface = theme.surface();
    let accent = SELECTION_TONE.text(theme);
    let mark = row()
        .justify_center()
        .size(px(CHECK_SIZE))
        .rounded(px(6.))
        .border_1()
        .border_color(if active {
            accent
        } else {
            theme.muted_text().opacity(0.78)
        })
        .bg(if active { accent } else { surface })
        .when(state == EntrySelectionState::Selected, |el| {
            el.child(icon(Icon::Check, 14.).text_color(surface))
        })
        .when(state == EntrySelectionState::Mixed, |el| {
            el.child(
                div()
                    .w(px(CHECK_SIZE / 2.))
                    .h(px(2.))
                    .rounded_full()
                    .bg(surface),
            )
        });

    row()
        .id(id)
        .role(gpui::Role::CheckBox)
        .aria_label(label)
        .aria_toggled(match state {
            EntrySelectionState::Unselected => Toggled::False,
            EntrySelectionState::Mixed => Toggled::Mixed,
            EntrySelectionState::Selected => Toggled::True,
        })
        .w(px(CHECK_COLUMN))
        .h_full()
        .flex_shrink_0()
        .justify_center()
        .rounded(px(6.))
        .when(toggle.is_none(), |el| el.opacity(0.45))
        .when_some(toggle, |el, toggle| {
            el.cursor_pointer()
                .focusable()
                .tab_index(0)
                .hover_tracked(window, |s| s.bg(SELECTION_TONE.accent(theme).opacity(0.22)))
                .focus_visible(|s| s.bg(SELECTION_TONE.accent(theme).opacity(0.5)))
                .on_click(toggle)
        })
        .child(mark)
}

impl Desktop {
    pub(super) fn explorer_list_header(
        theme: Theme,
        scope: &ExplorerScope<'_>,
        window: &Window,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let session = scope.session;
        let page_state = scope.page_selection.page_state();
        let check = selection_control(
            theme,
            "rx-select-page",
            locale.text(Text::SelectPage),
            page_state,
            window,
            session.can_download().then(|| {
                let snapshot = Arc::clone(scope.model);
                cx.listener(move |this, _, _, cx| {
                    this.toggle_native_receive_page(&snapshot, cx);
                })
            }),
        );
        let summary = scope.selection_summary;
        let (detail, color) = match (scope.inline_loading, summary.is_empty()) {
            (Some(loading), _) => (
                locale.browse_loading_label(loading),
                SELECTION_TONE.text(theme),
            ),
            (None, true) => (
                locale.directory_item_count(session.entries.len(), session.has_pagination()),
                theme.muted_text(),
            ),
            (None, false) => (
                locale.selection_summary(
                    summary.folders,
                    summary.files,
                    summary.excluded,
                    summary.selected_file_bytes,
                ),
                SELECTION_TONE.text(theme),
            ),
        };
        let has_pagination = session.has_pagination();
        let name = row()
            .gap(px(10.))
            .child(theme.caption(locale.text(Text::ColumnName)).flex_shrink_0())
            .child(theme.caption(detail).text_color(color).min_w_0().truncate())
            .when(has_pagination, |el| {
                el.child(div().flex_1())
                    .child(Self::explorer_pagination_inline(theme, session, cx))
            });
        columns(
            check,
            name,
            theme.caption(locale.text(Text::ColumnSize)),
            div(),
        )
        .px(px(LIST_INSET))
        .h(px(HEADER_HEIGHT))
        .bg(theme.inset().opacity(0.45))
        .border_b_1()
        .border_color(theme.border())
    }

    fn toggle_native_receive_page(&mut self, snapshot: &Model, cx: &mut Context<Self>) {
        let Some((rendered, caps)) = self.resolve_live_rendered_page(snapshot, "toggle_page", cx)
        else {
            return;
        };
        if !caps.can_download {
            return;
        }
        let ancestry = rendered.ancestry_ids();
        self.receive_ui.toggle_page(&rendered.entries, &ancestry);
        cx.notify();
    }
}
