use crate::{
    desktop::Desktop,
    localization::{Text, language},
    model::Action,
};
use gpui::{Context, Div, div, prelude::*, px};
use windshare_host::{Model, PickupEntry};
use windshare_ui::{ButtonStyle, Icon, Theme, Tone, row};

impl Desktop {
    pub(super) fn receive_link_action_row(
        &self,
        include_submit: bool,
        submit_disabled: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        row()
            .w_full()
            .gap(px(10.))
            .child(div().flex_1().min_w_0().child(self.link_input.clone()))
            .child(
                Self::button(
                    "paste-link",
                    locale.text(Text::Paste),
                    Icon::Copy,
                    ButtonStyle::Secondary,
                    Action::PasteLink,
                    cx,
                )
                .large(),
            )
            .when(include_submit, |el| {
                el.child(
                    Self::button(
                        "open-link",
                        locale.text(if self.receive_ui.has_pickup_code {
                            Text::PickUp
                        } else {
                            Text::OpenShare
                        }),
                        Icon::Arrow,
                        ButtonStyle::Tinted(Tone::Lavender),
                        Action::OpenPreview,
                        cx,
                    )
                    .large()
                    .disabled(submit_disabled)
                    .focus_handle(&self.primary_focus),
                )
            })
    }

    pub(super) fn pickup_entry_switch(
        &self,
        theme: Theme,
        model: &Model,
        cx: &Context<Self>,
    ) -> Option<Div> {
        if !model.preferences.custom_frontend || !self.receive_ui.has_pickup_code {
            return None;
        }
        let locale = language(cx);
        let (site, action) = match self.receive_ui.pickup_entry {
            PickupEntry::Configured => {
                (model.preferences.frontend.clone(), Text::UseOfficialPickup)
            }
            PickupEntry::Official => (
                locale.text(Text::OfficialPickup).to_owned(),
                Text::UseCustomPickup,
            ),
        };
        Some(
            row()
                .w_full()
                .justify_between()
                .gap(px(12.))
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .child(theme.caption(site).truncate()),
                )
                .child(
                    Self::button(
                        "switch-pickup-entry",
                        locale.text(action),
                        Icon::Refresh,
                        ButtonStyle::Quiet,
                        Action::SwitchPickupEntry,
                        cx,
                    )
                    .compact()
                    .disabled(model.receive_open_request.is_pending()),
                ),
        )
    }
}
