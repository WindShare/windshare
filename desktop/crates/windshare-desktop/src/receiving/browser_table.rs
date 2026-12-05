use super::{browser::ExplorerScope, state::EntrySelectionState};
use crate::{
    desktop::Desktop,
    localization::{Text, language},
};
use gpui::{
    App, ClickEvent, Div, ElementId, SharedString, Stateful, Toggled, Window, div, prelude::*, px,
};
use windshare_ui::{Icon, StatefulHover, Theme, icon, row};

pub(super) const GUTTER: f32 = 24.;
pub(super) const ICON_SIZE: f32 = 20.;
pub(super) const NAME_GAP: f32 = 10.;
pub(super) const ROW_HEIGHT: f32 = 44.;
pub(super) const META_SIZE: f32 = 13.;
const CHECK_SIZE: f32 = 16.;
const CHECK_COLUMN: f32 = 36.;
const SIZE_COLUMN: f32 = 80.;
const ACTION_COLUMN: f32 = 40.;
const HEADER_HEIGHT: f32 = 36.;
// Align the visible check with the title and footer while giving it a larger hit target.
pub(super) const LIST_INSET: f32 = GUTTER - (CHECK_COLUMN - CHECK_SIZE) / 2.;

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
    let ink = theme.surface();
    let mark = row()
        .justify_center()
        .size(px(CHECK_SIZE))
        .rounded(px(4.))
        .border_1()
        .border_color(if active {
            theme.accent_text()
        } else {
            theme.muted_text().opacity(0.78)
        })
        .bg(if active { theme.accent_text() } else { ink })
        .when(state == EntrySelectionState::Selected, |el| {
            el.child(icon(Icon::Check, 12.).text_color(ink))
        })
        .when(state == EntrySelectionState::Mixed, |el| {
            el.child(div().w(px(8.)).h(px(2.)).rounded_full().bg(ink))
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
                .hover_tracked(window, |s| s.bg(theme.accent_text().opacity(0.06)))
                .focus_visible(|s| s.bg(theme.selection()))
                .on_click(toggle)
        })
        .child(mark)
}

impl Desktop {
    pub(super) fn explorer_list_header(
        &self,
        theme: Theme,
        scope: &ExplorerScope<'_>,
        window: &Window,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let session = scope.session;
        let page_state = self
            .receive_ui
            .page_selection_state(&session.entries, scope.ancestry);
        let check = selection_control(
            theme,
            "rx-select-page",
            locale.text(Text::SelectPage),
            page_state,
            window,
            session.can_download().then(|| {
                let entries = session.entries.clone();
                let ancestry = scope.ancestry.to_vec();
                cx.listener(move |this, _, _, cx| {
                    this.receive_ui.toggle_page(&entries, &ancestry);
                    cx.notify();
                })
            }),
        );
        let summary = scope.selection_summary;
        let detail = scope
            .inline_loading
            .map(|loading| locale.browse_loading_label(loading))
            .or_else(|| {
                (!summary.is_empty()).then(|| {
                    locale.selection_summary(
                        summary.folders,
                        summary.files,
                        summary.excluded,
                        summary.selected_file_bytes,
                    )
                })
            });
        let name = row()
            .pl(px(ICON_SIZE + NAME_GAP))
            .gap(px(NAME_GAP))
            .child(
                theme
                    .label(locale.text(Text::ColumnName), META_SIZE)
                    .text_color(theme.muted_text())
                    .flex_shrink_0(),
            )
            .when_some(detail, |el, detail| {
                el.child(
                    theme
                        .label(detail, META_SIZE)
                        .text_color(theme.accent_text())
                        .truncate(),
                )
            });
        columns(
            check,
            name,
            theme
                .label(locale.text(Text::ColumnSize), META_SIZE)
                .text_color(theme.muted_text()),
            div(),
        )
        .mx(px(LIST_INSET))
        .h(px(HEADER_HEIGHT))
        .border_b_1()
        .border_color(theme.border())
    }
}
