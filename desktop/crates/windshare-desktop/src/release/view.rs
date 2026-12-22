use super::{Activity, Automatic, DesktopBuild, Monitor, Trigger, Updates, github};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
    model::Action,
    preferences::Persistence,
};
use gpui::{Context, Div, prelude::*, px};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, column, row};

const STATUS_HEIGHT: f32 = 50.;
const RELEASES_BUTTON_WIDTH: f32 = 172.;

impl Updates {
    pub fn about_section(&self, theme: Theme, cx: &Context<Desktop>) -> Div {
        let locale = language(cx);
        match self {
            Self::Active(monitor) => monitor.controls(theme, cx),
            Self::Inactive(build) => {
                let label = match build {
                    DesktopBuild::Development => locale.text(Text::DevelopmentBuild).to_owned(),
                    DesktopBuild::UnstampedRelease => {
                        locale.text(Text::UnstampedRelease).to_owned()
                    }
                    DesktopBuild::Release(version) => version.to_string(),
                };
                row()
                    .w_full()
                    .justify_between()
                    .child(theme.caption(label))
                    .child(releases_link(locale, false))
            }
        }
    }
}

impl Monitor {
    fn controls(&self, theme: Theme, cx: &Context<Desktop>) -> Div {
        let locale = language(cx);
        let available = self.history.available(self.current);
        let check_label = match self.history.activity {
            Activity::Checking => Text::CheckingUpdates,
            Activity::Failed => Text::Retry,
            Activity::Idle => Text::CheckForUpdates,
        };
        let check = Button::new("check-updates", locale.text(check_label))
            .style(if available.is_some() {
                ButtonStyle::Ghost
            } else {
                ButtonStyle::Secondary
            })
            .compact()
            .disabled(self.history.activity == Activity::Checking)
            .on_press(cx.listener(|desktop, (), _, cx| desktop.check_updates(Trigger::Manual, cx)));

        // Keep the external link in its own slot even when the request finishes
        // between two clicks on Check. The second click must not launch a browser.
        column()
            .w_full()
            .gap(px(12.))
            .child(
                row()
                    .w_full()
                    .min_h(px(STATUS_HEIGHT))
                    .gap(px(8.))
                    .child(self.version_status(theme, locale))
                    .child(check)
                    .child(releases_link(locale, available.is_some())),
            )
            .child(self.automatic_setting(theme, cx))
    }

    fn version_status(&self, theme: Theme, locale: Language) -> Div {
        let title = format!("{} {}", locale.text(Text::CurrentVersion), self.current);
        let available = self.history.available(self.current);
        let caption = match (self.history.activity, available) {
            (Activity::Failed, _) => Some(
                theme
                    .caption(locale.text(Text::UpdateCheckFailed))
                    .text_color(Tone::Rose.text(theme)),
            ),
            (_, Some(version)) => Some(
                theme
                    .caption(locale.update_available(version))
                    .text_color(Tone::Mint.text(theme)),
            ),
            (Activity::Idle, None) if self.history.latest.is_some() => {
                Some(theme.caption(locale.text(Text::UpToDate)))
            }
            _ => None,
        };
        column()
            .flex_1()
            .min_w_0()
            .gap(px(4.))
            .child(theme.heading(title, 16.).line_height(px(24.)))
            .when_some(caption, |el, caption| {
                el.child(caption.line_height(px(22.)))
            })
    }

    fn automatic_setting(&self, theme: Theme, cx: &Context<Desktop>) -> Div {
        let locale = language(cx);
        let title = locale.text(Text::AutomaticUpdates);
        let enabled = self.automatic.choice == Automatic::Enabled;
        let next = if enabled {
            Automatic::Disabled
        } else {
            Automatic::Enabled
        };
        let warning = match self.automatic.persistence {
            Persistence::Saved => None,
            Persistence::LoadFailed => Some(Text::AutomaticUpdatesLoadFailed),
            Persistence::SaveFailed => Some(Text::AutomaticUpdatesSaveFailed),
        };
        column()
            .gap(px(6.))
            .child(
                row()
                    .w_full()
                    .justify_between()
                    .child(theme.caption(title))
                    .child(Desktop::setting_switch(
                        theme,
                        "automatic-updates",
                        title,
                        enabled,
                        Some(Action::SetAutomaticChecks(next)),
                        cx,
                    )),
            )
            .when_some(warning, |el, message| {
                el.child(
                    row()
                        .justify_between()
                        .child(
                            theme
                                .caption(locale.text(message))
                                .text_color(Tone::Rose.text(theme)),
                        )
                        .child(
                            Desktop::button(
                                "retry-update-preference",
                                locale.text(Text::RetrySave),
                                Icon::Refresh,
                                ButtonStyle::Ghost,
                                Action::SetAutomaticChecks(self.automatic.choice),
                                cx,
                            )
                            .compact(),
                        ),
                )
            })
    }
}

fn releases_link(locale: Language, download: bool) -> Button {
    let (label, style) = if download {
        (Text::DownloadOnGitHub, ButtonStyle::Primary)
    } else {
        (Text::GitHubReleases, ButtonStyle::Ghost)
    };
    Button::new("github-releases", locale.text(label))
        .style(style)
        .min_width(px(RELEASES_BUTTON_WIDTH))
        .tooltip(github::RELEASES_URL)
        .compact()
        .trailing_icon(Icon::ArrowUpRight)
        .on_press(move |(), _, cx| {
            tracing::info!(
                event = "desktop.releases_open_requested",
                session = std::process::id(),
                download
            );
            cx.open_url(github::RELEASES_URL);
        })
}
