use crate::localization::{Text, language};
use gpui::{Context, Div, PromptButton, PromptLevel, Window, prelude::*, px};
use windshare_host::{MountConfirmation, MountRepair, MountRepairKind, PreferenceEdit};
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
    let selection_only = repair.kind == MountRepairKind::Selection;
    let label = if selection_only {
        Text::RelaySelectionPaused
    } else if repair.selected {
        Text::RelayAddressPaused
    } else {
        Text::RelayAddressInactive
    };
    let conflict = match repair.confirmation {
        MountConfirmation::IdentityConflict => Some(Text::RelayAddressInUse),
        MountConfirmation::Unavailable if !selection_only => Some(Text::RelayAddressConflict),
        _ => None,
    };
    let mut actions = row().gap(px(8.)).flex_wrap();
    if let MountConfirmation::Available { previous } = &repair.confirmation {
        let previous = previous.clone();
        let detail = match repair.kind {
            MountRepairKind::Credential => Text::RelayCredentialDetail,
            MountRepairKind::Address => Text::RelayAddressDetail,
            MountRepairKind::Selection => Text::RelaySelectionDetail,
        };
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
                let prompt = format!("{previous}\n\n{}", language(cx).text(detail));
                ask(
                    Text::RelayAddressConfirm,
                    &prompt,
                    edit.clone(),
                    apply,
                    window,
                    cx,
                );
            })),
        );
    }
    if repair.selected && !selection_only {
        let edit = PreferenceEdit::Disable(repair.reference.clone());
        actions = actions.child(
            Button::new(("disable-mount", index), locale.text(Text::DisableRelay))
                .icon(Icon::Pause)
                .compact()
                .style(ButtonStyle::Secondary)
                .disabled(busy)
                .on_press(cx.listener(move |this, (), _, cx| apply(this, edit.clone(), cx))),
        );
    }
    let address = repair.address.clone();
    let edit = PreferenceEdit::Remove(repair.reference.clone());
    let remove = if selection_only {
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
                let detail = if selection_only {
                    Text::RemoveSelectionDetail
                } else {
                    Text::RemoveRelayDetail
                };
                let prompt = format!("{address}\n\n{}", language(cx).text(detail));
                ask(remove, &prompt, edit.clone(), apply, window, cx);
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
        .child(theme.label(repair.address.clone(), 14.).line_clamp(2))
        .when_some(conflict, |row, message| {
            row.child(theme.caption(locale.text(message)))
        })
        .child(actions)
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
