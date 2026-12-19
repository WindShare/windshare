use crate::{
    desktop::Desktop,
    live::Runtime,
    localization::{Language, Text, language},
};
use gpui::{Context, Div, prelude::*, px};
use windshare_host::{ConflictPageRequest, ConflictPages, ReceiveItemFailure, ReceiveTransfer};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, row};

// The first page already lives in the snapshot. Only the expanded drawer owns
// an extra page, so unrelated progress updates never copy its paths or tokens.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct ConflictPage {
    request: ConflictPageRequest,
    content: PageContent,
}

#[derive(Clone, Debug, PartialEq, Eq)]
enum PageContent {
    Loading,
    Ready(Vec<ReceiveItemFailure>),
    Failed,
}

impl ConflictPage {
    pub(super) fn matches(&self, transfer: &ReceiveTransfer) -> bool {
        transfer
            .conflict_pages
            .is_some_and(|pages| pages.revision == self.request.revision)
    }
}

impl Desktop {
    pub(super) fn append_file_failures(
        &self,
        mut panel: Div,
        theme: Theme,
        transfer: &ReceiveTransfer,
        locale: Language,
        cx: &Context<Self>,
    ) -> Div {
        let page = self
            .expanded_transfer
            .conflict_page
            .as_ref()
            .filter(|page| page.matches(transfer));
        let offset = page.map_or(0, |page| page.request.offset);
        let items: &[ReceiveItemFailure] = match page.map(|page| &page.content) {
            None => &transfer.item_failures,
            Some(PageContent::Ready(items)) => items,
            Some(PageContent::Loading) => {
                return panel.child(theme.caption(locale.text(Text::LoadingConflicts)));
            }
            Some(PageContent::Failed) => {
                panel = panel.child(
                    theme
                        .caption(locale.text(Text::ConflictPageFailed))
                        .text_color(Tone::Rose.text(theme)),
                );
                &[]
            }
        };
        for (index, item) in items.iter().enumerate() {
            panel = panel.child(Self::file_failure_row(
                theme,
                locale,
                transfer,
                item,
                offset + index,
                cx,
            ));
        }
        let mut omitted = transfer.omitted_item_failures;
        if let Some(pages) = transfer.conflict_pages {
            let hidden = pages.total.saturating_sub(transfer.item_failures.len());
            omitted = omitted.saturating_sub(hidden as u64);
            panel = panel.child(Self::conflict_navigation(theme, transfer, pages, page, cx));
        }
        if omitted > 0 {
            panel = panel.child(
                theme
                    .caption(format!("+{omitted}"))
                    .text_color(Tone::Rose.text(theme)),
            );
        }
        panel
    }

    fn conflict_navigation(
        theme: Theme,
        transfer: &ReceiveTransfer,
        pages: ConflictPages,
        page: Option<&ConflictPage>,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let ConflictPages { total, revision } = pages;
        let size = transfer.item_failures.len();
        let offset = page.map_or(0, |page| page.request.offset);
        let button = |id, label, target| {
            let op = transfer.operation_id.clone();
            let next = ConflictPageRequest {
                offset: target,
                revision,
            };
            Button::new(id, locale.text(label))
                .style(ButtonStyle::Ghost)
                .compact()
                .on_press(
                    cx.listener(move |this, (), _, cx| this.load_conflict_page(&op, next, cx)),
                )
        };
        let mut controls = row().items_center().flex_wrap().gap(px(4.));
        if offset > 0 {
            controls = controls.child(
                button(
                    "conflicts-previous",
                    Text::PreviousPage,
                    offset.saturating_sub(size),
                )
                .icon(Icon::ArrowLeft),
            );
        }
        if page.is_some_and(|page| matches!(page.content, PageContent::Failed)) {
            return controls.child(button("conflicts-retry", Text::Retry, offset));
        }
        let end = (offset + size).min(total);
        controls = controls.child(theme.caption(format!("{}–{end} / {total}", offset + 1)));
        if end < total {
            let label = if offset == 0 {
                Text::MoreConflicts
            } else {
                Text::NextPage
            };
            controls = controls.child(button("conflicts-next", label, end).icon(Icon::Arrow));
        }
        controls
    }

    fn load_conflict_page(
        &mut self,
        op: &str,
        request: ConflictPageRequest,
        cx: &mut Context<Self>,
    ) {
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        if !session.model(cx).receives.iter().any(|transfer| {
            transfer.operation_id == op
                && self.expanded_transfer.is_expanded(transfer)
                && transfer
                    .conflict_pages
                    .is_some_and(|pages| pages.revision == request.revision)
        }) {
            return;
        }
        if request.offset == 0 {
            self.expanded_transfer.conflict_page = None;
            cx.notify();
            return;
        }
        let controller = session.controller(cx).clone();
        let op = op.to_owned();
        self.expanded_transfer.conflict_page = Some(ConflictPage {
            request,
            content: PageContent::Loading,
        });
        cx.notify();
        cx.spawn(async move |view, cx| {
            let items = controller.receive_conflict_page(&op, request).await;
            let _ = view.update(cx, |this, cx| {
                let Some(page) = &mut this.expanded_transfer.conflict_page else {
                    return;
                };
                if page.request == request {
                    page.content = items.map_or(PageContent::Failed, PageContent::Ready);
                    cx.notify();
                }
            });
        })
        .detach();
    }
}
