use crate::{
    localization::{Language, OmissionExample},
    model::{Share, ShareState, StartupWait},
};
use gpui::{Div, prelude::*, px, relative};
use windshare_ui::{Theme, Tone, column, row, text_tooltip};

pub(super) fn status_notice(theme: Theme, share: &Share, locale: Language) -> Option<Div> {
    let text = if let Some(error) = share.error_message(locale) {
        theme.label(error, 15.).text_color(Tone::Rose.text(theme))
    } else if let ShareState::Preparing {
        wait: Some(StartupWait::RetryAt(at)),
        ..
    } = &share.state
    {
        theme.caption(locale.relay_retry(*at)?)
    } else if matches!(share.state, ShareState::Stopped { .. }) {
        theme.caption(locale.text(crate::localization::Text::ShareAgainNewLink))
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
    let caption = |text| omission_caption(theme, text);
    // The card can redraw frequently. Format the complete list only on hover.
    let details = omissions.clone();
    let mut card = column()
        .id(("share-omissions", share.id))
        .tooltip(move |window, cx| {
            text_tooltip(locale.source_omissions_details(&details))(window, cx)
        })
        .w_full()
        .min_w_0();

    // Keep a single plain group compact. Otherwise reserve one line per
    // preview so a long name cannot displace the next repair or its hint.
    if let (None, [OmissionExample::Text(text)]) = (summary.path_hint, summary.examples.as_slice())
    {
        card = card.child(
            caption(format!("{} · {text}", summary.heading))
                .line_clamp(3)
                .text_ellipsis(),
        );
    } else {
        // Bounded headings may wrap to keep counts and guidance readable.
        card = card
            .child(caption(summary.heading))
            .children(
                summary
                    .examples
                    .into_iter()
                    .map(|example| example_row(theme, example)),
            )
            .when_some(summary.path_hint, |card, hint| {
                card.child(caption(hint.into()))
            });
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

fn omission_caption(theme: Theme, text: String) -> Div {
    theme
        .caption(text)
        .min_w_0()
        .text_color(Tone::Peach.text(theme))
}

fn example_row(theme: Theme, example: OmissionExample) -> Div {
    let caption = |text| omission_caption(theme, text).truncate();
    match example {
        OmissionExample::Text(text) => caption(text),
        OmissionExample::Path {
            label,
            parent,
            name,
        } => {
            // Keep room for the leaf even with a long directory. Short
            // directories yield their unused width to the filename.
            const MAX_PARENT_SHARE: f32 = 0.55;
            let path = row()
                .flex_1()
                .min_w_0()
                .when(!parent.is_empty(), |path| {
                    path.child(
                        caption(format!("{parent}/"))
                            .flex_shrink_0()
                            .max_w(relative(MAX_PARENT_SHARE))
                            .text_ellipsis_middle(),
                    )
                })
                .child(filename(theme, name));
            row()
                .min_w_0()
                .child(caption(format!("{label} · ")).flex_shrink_0())
                .child(path)
        }
    }
}

fn filename(theme: Theme, name: String) -> Div {
    // GPUI's middle ellipsis can cut into even a short extension in narrow
    // columns. Keep those suffixes in the marker, bounded so that a dotted
    // directory name cannot consume the entire line.
    const MAX_EXTENSION_BYTES: usize = 5;
    let marker = name.rsplit_once('.').and_then(|(stem, extension)| {
        (!stem.is_empty() && !extension.is_empty() && extension.len() <= MAX_EXTENSION_BYTES)
            .then(|| format!("….{extension}"))
    });
    let mut leaf = omission_caption(theme, name)
        .truncate()
        .text_ellipsis_middle();
    if let Some(marker) = marker {
        leaf.text_style().text_overflow = Some(gpui::TextOverflow::Truncate(marker.into()));
    }
    leaf
}
