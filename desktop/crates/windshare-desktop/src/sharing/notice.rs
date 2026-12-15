use crate::{localization::Language, model::Share};
use gpui::{Div, prelude::*, px};
use windshare_ui::{Theme, Tone, column, row, text_tooltip};

pub(super) fn status_notice(theme: Theme, share: &Share, locale: Language) -> Option<Div> {
    let text = if let Some(error) = share.error_message(locale) {
        theme.label(error, 15.).text_color(Tone::Rose.text(theme))
    } else {
        theme
            .caption(locale.text(share.relay_notice()?))
            .text_color(Tone::Peach.text(theme))
    };
    Some(text.w_full().min_w_0())
}

pub(super) fn omission_details(theme: Theme, share: &Share, locale: Language) -> Option<Div> {
    let omissions = share.reported_omissions()?;
    Some(
        theme
            .caption(locale.source_omissions_details(omissions))
            .w_full()
            .min_w_0()
            .flex_shrink_0()
            .text_color(Tone::Peach.text(theme)),
    )
}

pub(super) fn result_notice(theme: Theme, share: &Share, locale: Language) -> Option<Div> {
    let status = status_notice(theme, share, locale);
    let Some(omissions) = share.reported_omissions() else {
        return status;
    };
    let summary = locale.source_omissions_summary(omissions);
    let caption = |text: String| {
        theme
            .caption(text)
            .min_w_0()
            .text_color(Tone::Peach.text(theme))
    };
    // The card can redraw frequently. Format the complete list only on hover.
    let details = omissions.clone();
    let mut card = column()
        .id(("share-omissions", share.id))
        .tooltip(move |window, cx| {
            text_tooltip(locale.source_omissions_details(&details))(window, cx)
        })
        .w_full()
        .min_w_0();

    // The total and path repair must survive even a filename wider than
    // the card. Only the examples share the remaining space.
    if let Some(hint) = summary.path_hint {
        card = card
            .child(caption(summary.heading).truncate())
            .child(
                row().min_w_0().gap(px(8.)).children(
                    summary
                        .examples
                        .into_iter()
                        .map(|text| caption(text).flex_1().truncate()),
                ),
            )
            .child(caption(hint.into()));
    } else if summary.examples.len() == 1 {
        card = card.child(
            caption(format!("{} · {}", summary.heading, summary.examples[0]))
                .line_clamp(3)
                .text_ellipsis(),
        );
    } else {
        card = card.child(caption(summary.heading).truncate()).children(
            summary
                .examples
                .into_iter()
                .map(|text| caption(text).truncate()),
        );
    }
    Some(
        column()
            .w_full()
            .min_w_0()
            .gap(px(8.))
            .children(status)
            .child(card),
    )
}
