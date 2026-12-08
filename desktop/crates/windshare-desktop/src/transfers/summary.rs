use super::state::transfer_status_presentation;
use crate::{
    desktop::Desktop,
    localization::{Language, Text},
    receiving::content_path_text,
};
use gpui::{Div, prelude::*, px};
use std::fmt::Write as _;
use windshare_host::{Failure, ReceiveContinuation, ReceiveTransfer, ReceiveTransferState};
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
            .when_some(status.continuation_badge, |el, (text, tone)| {
                el.child(theme.badge(locale.text(text), tone))
            })
    }

    pub(crate) fn transfer_progress_facts(transfer: &ReceiveTransfer, locale: Language) -> String {
        if transfer.continuation.cannot_continue_on_link()
            && transfer.state != ReceiveTransferState::Completed
            && transfer.published_files == 0
            && transfer.completed_bytes == 0
        {
            return String::new();
        }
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
        let mut primary_parts = Vec::new();
        if let Some((primary, _)) = Self::transfer_primary_notice(transfer, locale) {
            primary_parts.push(primary);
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
            primary_parts.push(summary);
        }
        let secondary = Self::transfer_secondary_notice(transfer, locale);
        match (primary_parts.is_empty(), secondary) {
            (true, None) => None,
            (false, None) => Some(
                theme
                    .caption(primary_parts.join(" · "))
                    .text_color(Tone::Rose.text(theme)),
            ),
            (true, Some((text, tone))) => Some(theme.caption(text).text_color(tone.text(theme))),
            (false, Some((text, tone))) => Some(
                column()
                    .gap(px(2.))
                    .child(
                        theme
                            .caption(primary_parts.join(" · "))
                            .text_color(Tone::Rose.text(theme)),
                    )
                    .child(theme.caption(text).text_color(tone.text(theme))),
            ),
        }
    }

    // Explicit host/action errors outrank static status fallbacks, except when
    // persistent attention (e.g. cleanup_pending) would be masked by a
    // link-exhaustion error already surfaced via the continuation badge.
    pub(crate) fn transfer_primary_notice(
        transfer: &ReceiveTransfer,
        locale: Language,
    ) -> Option<(String, Tone)> {
        if let Some(error) = effective_primary_error(transfer) {
            return Some((locale.failure_message(error), Tone::Rose));
        }
        if let Some(cleanup_error) = transfer.cleanup_error.as_ref() {
            return Some((locale.cleanup_failure_message(cleanup_error), Tone::Rose));
        }
        if !transfer.attention.is_empty() {
            return Some((
                locale
                    .retained_attention_detail(&transfer.attention)
                    .to_owned(),
                Tone::Rose,
            ));
        }
        if transfer.continuation == ReceiveContinuation::SourceChanged {
            return Some((
                locale.text(Text::SourceChangedNeedsNewLink).to_owned(),
                Tone::Rose,
            ));
        }
        if transfer.has_source_drift {
            return Some((locale.text(Text::SourceDriftHint).to_owned(), Tone::Peach));
        }
        None
    }

    /// Surfaces a secondary cleanup or persistent attention notice alongside a
    /// primary error so surfaces without a details drawer (single-file inline
    /// view, Explorer dock, and collapsed Transfers rows) never hide why
    /// resume or retry actions were disabled.
    pub(crate) fn transfer_secondary_notice(
        transfer: &ReceiveTransfer,
        locale: Language,
    ) -> Option<(String, Tone)> {
        let primary_error = effective_primary_error(transfer)?;
        if let Some(cleanup_error) = transfer.cleanup_error.as_ref() {
            return Some((
                locale.secondary_cleanup_failure_message(cleanup_error),
                Tone::Rose,
            ));
        }
        if !transfer.attention.is_empty() && !error_covers_attention(transfer, primary_error) {
            return Some((
                locale
                    .retained_attention_detail(&transfer.attention)
                    .to_owned(),
                Tone::Rose,
            ));
        }
        None
    }

    // Expanded details preserve primary failure, secondary cleanup/attention
    // guidance, and link-exhaustion notes without duplicating equivalent copy.
    pub(crate) fn transfer_details_notices(
        transfer: &ReceiveTransfer,
        locale: Language,
    ) -> Vec<(String, Tone)> {
        let mut notices = Vec::new();
        if let Some(primary) = Self::transfer_primary_notice(transfer, locale) {
            notices.push(primary);
        }
        if let Some(secondary) = Self::transfer_secondary_notice(transfer, locale)
            && notices.iter().all(|(text, _)| text != &secondary.0)
        {
            notices.push(secondary);
        }
        if !transfer.attention.is_empty()
            && !transfer.is_cleanup_pending()
            && !transfer
                .error
                .as_ref()
                .is_some_and(|err| error_covers_attention(transfer, err))
        {
            let detail = locale.retained_attention_detail(&transfer.attention);
            if notices.iter().all(|(text, _)| text != detail) {
                notices.push((detail.to_owned(), Tone::Rose));
            }
        }
        if transfer.continuation == ReceiveContinuation::SourceChanged {
            let new_link = locale.text(Text::SourceChangedNeedsNewLink);
            if notices.iter().all(|(text, _)| text != new_link) {
                notices.push((new_link.to_owned(), Tone::Peach));
            }
        }
        notices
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
        for (notice, tone) in Self::transfer_details_notices(transfer, locale) {
            panel = panel.child(theme.caption(notice).text_color(tone.text(theme)));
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

fn is_link_exhaustion_error(transfer: &ReceiveTransfer, error: &Failure) -> bool {
    let code = error.code.as_str();
    let engine_code = error.engine_code.as_deref();
    (transfer.continuation == ReceiveContinuation::ShareStopped
        && (code == "share_stopped" || engine_code == Some("share_stopped")))
        || (transfer.continuation == ReceiveContinuation::SourceChanged
            && (code == "receive_needs_new_link" || engine_code == Some("source_changed")))
}

fn effective_primary_error(transfer: &ReceiveTransfer) -> Option<&Failure> {
    transfer
        .error
        .as_ref()
        .filter(|err| transfer.attention.is_empty() || !is_link_exhaustion_error(transfer, err))
}

fn error_covers_attention(transfer: &ReceiveTransfer, error: &Failure) -> bool {
    match error.code.as_str() {
        "discard_cleanup_pending" | "discard_failed" => transfer.is_cleanup_pending(),
        "discard_needs_attention" => !transfer.attention.is_empty(),
        _ => false,
    }
}
