use crate::{
    desktop::Desktop,
    live::Runtime,
    localization::{Language, Text, language},
    model::Page,
    preferences::ReceiveConnectivitySettings,
    transfers::TransferFilter,
};
use gpui::{Context, Div, PromptButton, PromptLevel, Window, prelude::*, px};
use std::path::{Component, Path, PathBuf};
use windshare_host::{ReceiveItemFailure, ReceiveReviewTarget, ReceiveTransfer};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, row};

fn review_location(root: &Path, target: &ReceiveReviewTarget) -> Option<(Text, PathBuf)> {
    if !root.is_absolute() {
        return None;
    }
    let (label, relative) = match target {
        ReceiveReviewTarget::TemporaryFile(path) => (Text::RevealCheckpoint, path),
        ReceiveReviewTarget::DestinationFile(path) => (Text::RevealDestinationFile, path),
        ReceiveReviewTarget::Directory(path) if path == "." => {
            return Some((Text::OpenFolder, root.to_owned()));
        }
        ReceiveReviewTarget::Directory(path) => (Text::OpenFolder, path),
    };
    let relative = Path::new(relative);
    (relative.file_name().is_some()
        && relative
            .components()
            .all(|c| matches!(c, Component::Normal(_))))
    .then(|| (label, root.join(relative)))
}

impl Desktop {
    pub(crate) fn review_files_button(operation_id: &str, cx: &Context<Self>) -> Button {
        let id = operation_id.to_owned();
        Button::new("review-files", language(cx).text(Text::ReviewFiles))
            .style(ButtonStyle::Secondary)
            .compact()
            .on_press(cx.listener(move |this, (), window, cx| {
                this.review_transfer_files(&id, window, cx);
            }))
    }

    pub(crate) fn review_transfer_files(
        &mut self,
        id: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if let Runtime::Native(session) = &self.runtime {
            let receives = &session.model(cx).receives;
            if receives
                .iter()
                .any(|tr| tr.operation_id == id && !self.expanded_transfer.is_expanded(tr))
            {
                self.expanded_transfer.toggle(id, receives);
            }
        }
        self.transfer_filter = TransferFilter::Pending;
        self.navigate(Page::Transfers, window, cx);
    }

    pub(super) fn restart_task_button(transfer: &ReceiveTransfer, cx: &Context<Self>) -> Button {
        let id = transfer.operation_id.clone();
        Button::new("restart-entire-task", language(cx).text(Text::RestartTask))
            .style(ButtonStyle::Ghost)
            .compact()
            .on_press(cx.listener(move |this, (), window, cx| {
                this.confirm_redownload(
                    windshare_host::TransferLaunch::from_transfers(&id),
                    window,
                    cx,
                );
            }))
    }

    pub(super) fn file_failure_row(
        theme: Theme,
        locale: Language,
        transfer: &ReceiveTransfer,
        item: &ReceiveItemFailure,
        index: usize,
        cx: &Context<Self>,
    ) -> Div {
        let name = if item.path.is_empty() {
            locale.text(Text::UnfinishedDownloadFallback).to_owned()
        } else {
            Language::safe_display_name(&item.path)
        };
        let reason = locale.item_failure_kind_label(&item.kind);
        let mut caption = format!("{name} · {reason}");
        if item.concurrent_destination.is_some() {
            caption.push_str(" · ");
            caption.push_str(locale.item_failure_kind_label("collision"));
        }
        let mut line = row()
            .flex_wrap()
            .gap(px(6.))
            .items_center()
            .child(theme.caption(caption).text_color(Tone::Rose.text(theme)));
        if transfer.external_running || transfer.is_active() || !transfer.attention.is_empty() {
            return line;
        }
        for (id, target) in [
            ("review-location", item.review_target.as_ref()),
            ("review-destination", item.concurrent_destination.as_ref()),
        ] {
            let Some(target) = target else { continue };
            let Some((mut label, path)) =
                review_location(Path::new(&transfer.destination_root), target)
            else {
                continue;
            };
            let directory = matches!(target, ReceiveReviewTarget::Directory(_));
            if directory && item.concurrent_destination.as_ref() == Some(target) {
                label = Text::OpenDestinationFolder;
            }
            line = line.child(
                Button::new((id, index), locale.text(label))
                    .icon(Icon::Folder)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .on_press(cx.listener(move |this, (), _, cx| {
                        // The entry may have changed since inspection. Never launch a disputed file.
                        if directory
                            || path
                                .symlink_metadata()
                                .is_err_and(|e| e.kind() == std::io::ErrorKind::NotFound)
                        {
                            this.reveal_received_path(&path.to_string_lossy(), cx);
                        } else {
                            cx.reveal_path(&path);
                        }
                    })),
            );
        }
        if transfer.can_resume
            && transfer.can_discard
            && let Some(token) = item.restart_id.clone()
        {
            let op = transfer.operation_id.clone();
            line = line.child(
                Button::new(("restart-file", index), locale.text(Text::RestartFile))
                    .style(ButtonStyle::Secondary)
                    .compact()
                    .on_press(cx.listener(move |_, (), window, cx| {
                        Self::confirm_file_restart(&op, &name, &token, window, cx);
                    })),
            );
        }
        line
    }

    fn confirm_file_restart(
        op: &str,
        name: &str,
        token: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let locale = language(cx);
        let detail = format!("{name}\n{}", locale.text(Text::RestartFileDetail));
        let answer = window.prompt(
            PromptLevel::Warning,
            locale.text(Text::RestartFileTitle),
            Some(&detail),
            &[
                PromptButton::Cancel(locale.text(Text::Cancel).into()),
                PromptButton::Other(locale.text(Text::RestartFile).into()),
            ],
            cx,
        );
        let op = op.to_owned();
        let token = token.to_owned();
        cx.spawn_in(window, async move |view, cx| {
            if answer.await != Ok(1) {
                return;
            }
            let _ = view.update_in(cx, |this, _, cx| {
                let Runtime::Native(session) = &this.runtime else {
                    return;
                };
                // Only the host can validate this revision against all pages.
                let current = session
                    .model(cx)
                    .receives
                    .iter()
                    .any(|tr| tr.operation_id == op && tr.can_resume && tr.can_discard);
                if current {
                    let connectivity = cx.global::<ReceiveConnectivitySettings>().choice.to_host();
                    session.host.clone().update(cx, |store, cx| {
                        store.restart_checkpoint(&op, token, connectivity, cx)
                    });
                }
            });
        })
        .detach();
    }
}
