use crate::localization::{Text, language};
use gpui::{Context, Div, PromptButton, PromptLevel, Window, prelude::*, px};
use windshare_host::{MountRepair, PreferenceEdit};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, column, row};

type Apply<V> = fn(&mut V, PreferenceEdit, &mut Context<V>);

pub(super) fn repair_row<V: 'static>(
    theme: Theme,
    repair: &MountRepair,
    index: usize,
    busy: bool,
    apply: Apply<V>,
    cx: &Context<V>,
) -> Div {
    let locale = language(cx);
    let label = if repair.selection_only {
        Text::RelaySelectionPaused
    } else if repair.previous.is_none() {
        Text::RelayAddressConflict
    } else if repair.selected {
        Text::RelayAddressPaused
    } else {
        Text::RelayAddressInactive
    };
    let mut actions = row().gap(px(8.)).flex_wrap();
    if let Some(previous) = repair.previous.clone() {
        let edit = PreferenceEdit::ConfirmPrevious(repair.reference.clone());
        actions = actions.child(
            Button::new(
                ("confirm-mount", index),
                locale.text(Text::RelayAddressConfirm),
            )
            .icon(Icon::Shield)
            .compact()
            .style(ButtonStyle::Secondary)
            .disabled(busy)
            .on_press(cx.listener(move |_, (), window, cx| {
                confirm(&previous, edit.clone(), apply, window, cx);
            })),
        );
    }
    let repair = repair.clone();
    let address = repair.address.clone();
    let remove = if repair.selection_only {
        Text::RemoveRelaySelection
    } else {
        Text::Remove
    };
    actions = actions.child(
        Button::new(("remove-mount", index), locale.text(remove))
            .compact()
            .style(ButtonStyle::Quiet)
            .disabled(busy)
            .on_press(cx.listener(move |_, (), window, cx| {
                let detail = if repair.selection_only {
                    Text::RemoveSelectionDetail
                } else {
                    Text::RemoveRelayDetail
                };
                let prompt = format!("{}\n\n{}", repair.address, language(cx).text(detail));
                ask(
                    remove,
                    &prompt,
                    PreferenceEdit::Remove(repair.reference.clone()),
                    apply,
                    window,
                    cx,
                );
            })),
    );
    column()
        .gap(px(8.))
        .pt(px(12.))
        .border_t_1()
        .border_color(theme.border())
        .child(
            theme
                .caption(locale.text(label))
                .text_color(Tone::Peach.text(theme)),
        )
        .child(theme.label(address, 14.).line_clamp(2))
        .child(actions)
}

fn confirm<V: 'static>(
    previous: &str,
    edit: PreferenceEdit,
    apply: Apply<V>,
    window: &mut Window,
    cx: &mut Context<V>,
) {
    let prompt = format!(
        "{previous}\n\n{}",
        language(cx).text(Text::RelayAddressDetail)
    );
    ask(Text::RelayAddressConfirm, &prompt, edit, apply, window, cx);
}

fn ask<V: 'static>(
    label: Text,
    prompt: &str,
    edit: PreferenceEdit,
    apply: Apply<V>,
    window: &mut Window,
    cx: &mut Context<V>,
) {
    let locale = language(cx);
    let answer = window.prompt(
        PromptLevel::Warning,
        locale.text(label),
        Some(prompt),
        &[
            PromptButton::Cancel(locale.text(Text::Cancel).into()),
            PromptButton::Other(locale.text(label).into()),
        ],
        cx,
    );
    cx.spawn_in(window, async move |view, cx| {
        if answer.await == Ok(super::relay_preferences::CONFIRM_RELAY_ACTION) {
            let _ = view.update_in(cx, |this, _, cx| apply(this, edit, cx));
        }
    })
    .detach();
}
