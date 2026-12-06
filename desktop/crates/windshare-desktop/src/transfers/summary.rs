use super::state::transfer_status_presentation;
use crate::{
    desktop::Desktop,
    localization::{Language, Text},
    receiving::content_path_text,
};
use gpui::{Div, prelude::*, px};
use std::fmt::Write as _;
use windshare_host::{ReceiveTransfer, ReceiveTransferState};
use windshare_ui::{Theme, Tone, column, row};

const MAX_ITEM_FAILURE_HINTS: usize = 2;

impl Desktop {
    pub(crate) fn transfer_status_and_route(
        theme: Theme,
        transfer: &ReceiveTransfer,
        locale: Language,
    ) -> Div {
        let status = transfer_status_presentation(transfer);
        row()
            .gap(px(8.))
            .flex_wrap()
            .when_some(status.caption, |el, text| {
                el.child(theme.caption(locale.text(text)))
            })
            .when_some(status.status_badge, |el, (text, tone)| {
                el.child(theme.badge(locale.text(text), tone))
            })
            .when_some(status.route, |el, path| {
                let (label, tone) = content_path_text(path);
                el.child(theme.badge(locale.text(label), tone))
            })
            .when(status.share_ended, |el| {
                el.child(theme.badge(locale.text(Text::ShareEnded), Tone::Neutral))
            })
            .when(status.needs_new_link, |el| {
                el.child(theme.badge(locale.text(Text::NewLinkNeeded), Tone::Peach))
            })
    }

    pub(crate) fn transfer_progress_facts(transfer: &ReceiveTransfer, locale: Language) -> String {
        let mut parts = Vec::new();
        if transfer.retained && transfer.state != ReceiveTransferState::Completed {
            if transfer.published_files > 0 {
                parts.push(
                    locale.files(usize::try_from(transfer.published_files).unwrap_or(usize::MAX)),
                );
            }
            if transfer.discovery_complete && transfer.discovered_bytes > 0 {
                parts.push(format!(
                    "{} / {}",
                    Language::format_bytes(transfer.completed_bytes),
                    Language::format_bytes(transfer.discovered_bytes)
                ));
            } else if transfer.completed_bytes > 0 {
                parts.push(locale.saved_bytes_label(transfer.completed_bytes));
            }
            return parts.join(" · ");
        }

        if transfer.state == ReceiveTransferState::Completed {
            let file_count = transfer.published_files.max(transfer.discovered_files);
            if file_count > 1 {
                parts.push(locale.files(usize::try_from(file_count).unwrap_or(usize::MAX)));
            }
            let total = transfer.discovered_bytes.max(transfer.completed_bytes);
            if total > 0 {
                parts.push(Language::format_bytes(total));
            }
            return parts.join(" · ");
        }

        if transfer.discovery_complete {
            if transfer.discovered_files > 1 {
                parts.push(
                    locale.files_progress(transfer.published_files, transfer.discovered_files),
                );
            }
            if transfer.discovered_bytes > 0 {
                parts.push(format!(
                    "{} / {}",
                    Language::format_bytes(transfer.completed_bytes),
                    Language::format_bytes(transfer.discovered_bytes)
                ));
            } else if transfer.completed_bytes > 0 {
                parts.push(Language::format_bytes(transfer.completed_bytes));
            }
        } else {
            // While directory discovery is still streaming, report only monotonically
            // completed counts instead of exposing a rapidly shifting denominator (`N+`).
            if transfer.published_files > 0 {
                parts.push(
                    locale.files(usize::try_from(transfer.published_files).unwrap_or(usize::MAX)),
                );
            }
            if transfer.completed_bytes > 0 {
                parts.push(Language::format_bytes(transfer.completed_bytes));
            }
        }
        parts.join(" · ")
    }

    pub(crate) fn transfer_live_rate(
        transfer: &ReceiveTransfer,
        locale: Language,
        show_eta: bool,
    ) -> Option<String> {
        if transfer.state != ReceiveTransferState::Downloading
            || transfer.external_running
            || transfer.bytes_per_second == 0
        {
            return None;
        }
        let mut parts = vec![Language::format_speed(transfer.bytes_per_second)];
        if show_eta && transfer.discovery_complete && transfer.discovered_bytes > 0 {
            let remaining = transfer
                .discovered_bytes
                .saturating_sub(transfer.completed_bytes);
            if let Some(eta) = locale.format_eta(remaining, transfer.bytes_per_second) {
                parts.push(eta);
            }
        }
        Some(parts.join(" · "))
    }

    pub(crate) fn transfer_metrics_summary(
        transfer: &ReceiveTransfer,
        locale: Language,
        show_eta: bool,
    ) -> String {
        let facts = Self::transfer_progress_facts(transfer, locale);
        let rate = Self::transfer_live_rate(transfer, locale, show_eta);
        match (facts.is_empty(), rate) {
            (true, None) => String::new(),
            (true, Some(live)) => live,
            (false, None) => facts,
            (false, Some(live)) => format!("{facts} · {live}"),
        }
    }

    pub(crate) fn transfer_error_caption(
        theme: Theme,
        transfer: &ReceiveTransfer,
        locale: Language,
    ) -> Option<Div> {
        let mut lines = Vec::new();
        if let Some(primary) = Self::transfer_primary_error_text(transfer, locale) {
            lines.push(primary);
        }
        if !transfer.item_failures.is_empty() {
            let names: Vec<String> = transfer
                .item_failures
                .iter()
                .take(MAX_ITEM_FAILURE_HINTS)
                .map(|item| Language::safe_display_name(&item.path))
                .collect();
            let mut summary = names.join(", ");
            let extra = transfer
                .item_failures
                .len()
                .saturating_sub(MAX_ITEM_FAILURE_HINTS) as u64
                + transfer.omitted_item_failures;
            if extra > 0 {
                let _ = write!(summary, " (+{extra})");
            }
            lines.push(summary);
        }
        if lines.is_empty() {
            return None;
        }
        Some(
            theme
                .caption(lines.join(" · "))
                .text_color(Tone::Rose.text(theme)),
        )
    }

    fn transfer_primary_error_text(transfer: &ReceiveTransfer, locale: Language) -> Option<String> {
        if transfer.needs_new_link && !transfer.share_stopped && transfer.has_source_drift {
            return Some(locale.text(Text::SourceChangedNeedsNewLink).to_owned());
        }
        if let Some(error) = transfer.error.as_ref() {
            return Some(locale.failure_message(error));
        }
        if !transfer.attention.is_empty() {
            return Some(
                locale
                    .retained_attention_detail(&transfer.attention)
                    .to_owned(),
            );
        }
        if transfer.has_source_drift {
            return Some(locale.text(Text::SourceDriftHint).to_owned());
        }
        None
    }

    pub(super) fn transfer_details_panel(
        theme: Theme,
        transfer: &ReceiveTransfer,
        locale: Language,
    ) -> Div {
        let mut panel = column()
            .gap(px(6.))
            .p(px(12.))
            .rounded(px(12.))
            .bg(theme.inset());
        if transfer.needs_new_link && !transfer.share_stopped && transfer.has_source_drift {
            panel = panel.child(
                theme
                    .caption(locale.text(Text::SourceChangedNeedsNewLink))
                    .text_color(Tone::Rose.text(theme)),
            );
        } else if let Some(error) = transfer.error.as_ref() {
            panel = panel.child(
                theme
                    .caption(locale.failure_message(error))
                    .text_color(Tone::Rose.text(theme)),
            );
        } else if !transfer.attention.is_empty() {
            panel = panel.child(
                theme
                    .caption(locale.retained_attention_detail(&transfer.attention))
                    .text_color(Tone::Rose.text(theme)),
            );
        } else if transfer.has_source_drift {
            panel = panel.child(
                theme
                    .caption(locale.text(Text::SourceDriftHint))
                    .text_color(Tone::Peach.text(theme)),
            );
        }
        if transfer.destination_adjusted {
            panel = panel.child(theme.caption(locale.text(Text::DestinationAdjustedNote)));
        }
        if transfer.name_adjustments_count > 0 {
            panel = panel.child(
                theme.caption(locale.name_adjustments_note(transfer.name_adjustments_count)),
            );
        }
        if transfer.source_omitted_entries > 0 {
            panel = panel
                .child(theme.caption(locale.omitted_entries_note(transfer.source_omitted_entries)));
        }
        for item in &transfer.item_failures {
            let path = if item.path.is_empty() {
                locale.text(Text::UnfinishedDownloadFallback).to_owned()
            } else {
                Language::safe_display_name(&item.path)
            };
            let reason = locale.item_failure_kind_label(&item.kind);
            panel = panel.child(
                theme
                    .caption(format!("{path} · {reason}"))
                    .text_color(Tone::Rose.text(theme)),
            );
        }
        if transfer.omitted_item_failures > 0 {
            panel = panel.child(
                theme
                    .caption(format!("+{}", transfer.omitted_item_failures))
                    .text_color(Tone::Rose.text(theme)),
            );
        }
        let target = transfer.reveal_target();
        if !target.is_empty() {
            panel = panel.child(
                theme
                    .caption(Language::safe_display_name(target))
                    .truncate(),
            );
        }
        panel
    }
}
