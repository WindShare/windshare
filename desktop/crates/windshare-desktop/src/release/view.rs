use super::{Activity, Automatic, DesktopBuild, Monitor, Status, Trigger, Updates, github};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
    model::Action,
    preferences::Persistence,
};
use gpui::{Context, Div, Role, SharedString, prelude::*, px};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, column, icon, row};

const STATUS_HEIGHT: f32 = 50.;
const CHECK_MIN_WIDTH: f32 = 112.;
const SECTION_GAP: f32 = 18.;

impl Updates {
    pub fn about_section(&self, theme: Theme, cx: &Context<Desktop>) -> Div {
        let locale = language(cx);
        let section = column()
            .w_full()
            .border_t_1()
            .border_color(theme.border())
            .pt(px(SECTION_GAP))
            .gap(px(SECTION_GAP));
        match self {
            Self::Active(monitor) => section
                .child(monitor.version_row(theme, cx))
                .child(monitor.automatic_setting(theme, cx))
                .child(theme.separator())
                .child(monitor.release_row(theme, locale)),
            Self::Inactive(build) => {
                let label: SharedString = match build {
                    DesktopBuild::Development => locale.text(Text::DevelopmentBuild).into(),
                    DesktopBuild::UnstampedRelease => locale.text(Text::UnstampedRelease).into(),
                    DesktopBuild::Release(version) => version.to_string().into(),
                };
                section.child(
                    row()
                        .justify_between()
                        .gap(px(12.))
                        .child(
                            theme
                                .caption(label.clone())
                                .id("desktop-build")
                                .role(Role::Label)
                                .aria_value(label)
                                .min_w_0()
                                .truncate(),
                        )
                        .child(releases_link(locale, false)),
                )
            }
        }
    }
}

impl Monitor {
    fn version_row(&self, theme: Theme, cx: &Context<Desktop>) -> Div {
        let locale = language(cx);
        let check_label = if self.activity == Activity::ManualFailure {
            Text::RetryUpdateCheck
        } else {
            Text::CheckForUpdates
        };
        let check = Button::new("check-updates", locale.text(check_label))
            .style(if self.status.available().is_some() {
                ButtonStyle::Secondary
            } else {
                ButtonStyle::Primary
            })
            .compact()
            .min_width(px(CHECK_MIN_WIDTH))
            .disabled(self.activity.checking())
            .on_press(cx.listener(|desktop, (), _, cx| desktop.check_updates(Trigger::Manual, cx)));

        // Reserve both lines so a result can't move a different target under a second click.
        row()
            .min_h(px(STATUS_HEIGHT))
            .gap(px(12.))
            .child(self.version_status(theme, locale))
            .child(check)
    }

    fn version_status(&self, theme: Theme, locale: Language) -> Div {
        let title: SharedString =
            format!("{} {}", locale.text(Text::CurrentVersion), self.current).into();
        let result = match (self.status, self.activity) {
            (_, Activity::ManualQueued | Activity::Checking) => Some((
                Text::CheckingUpdates,
                Icon::Refresh,
                Tone::Neutral,
                Role::Status,
            )),
            (_, Activity::ManualFailure) => Some((
                Text::UpdateCheckFailed,
                Icon::Alert,
                Tone::Rose,
                Role::Alert,
            )),
            (Status::UpToDate, Activity::Idle) => {
                Some((Text::UpToDate, Icon::Check, Tone::Mint, Role::Status))
            }
            _ => None,
        };
        column()
            .flex_1()
            .min_w_0()
            .gap(px(4.))
            .child(
                theme
                    .truncated_heading("installed-version", title.clone(), 16.)
                    .role(Role::Label)
                    .aria_value(title)
                    .line_height(px(24.)),
            )
            .when_some(result, |el, (text, symbol, tone, role)| {
                let label = locale.text(text);
                let color = tone.text(theme);
                el.child(
                    row()
                        .id("update-result")
                        .role(role)
                        .aria_label(label)
                        .gap(px(6.))
                        .child(icon(symbol, 16.).text_color(color))
                        .child(theme.caption(label).line_height(px(22.)).text_color(color)),
                )
            })
    }

    // A known upgrade stays actionable even when the latest manual check failed.
    fn release_row(&self, theme: Theme, locale: Language) -> Div {
        let available = self.status.available();
        row()
            .justify_center()
            .gap(px(12.))
            .when_some(available, |el, version| {
                let label: SharedString = locale.update_available(version).into();
                el.justify_between().child(
                    theme
                        .truncated_heading("available-version", label.clone(), 15.)
                        .role(Role::Status)
                        .aria_label(label)
                        .text_color(Tone::Mint.text(theme)),
                )
            })
            .child(releases_link(locale, available.is_some()))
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
                        .gap(px(12.))
                        .child(
                            theme
                                .caption(locale.text(message))
                                .id("update-preference-warning")
                                .role(Role::Alert)
                                .aria_label(locale.text(message))
                                .min_w_0()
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
