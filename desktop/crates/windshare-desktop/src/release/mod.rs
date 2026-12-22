mod cache;
mod github;
mod version;
mod view;

use crate::{
    desktop::Desktop,
    preferences::{Persistence, Preference, PreferenceChoice},
};
use gpui::{Context, Task};
use std::time::Duration;
pub use version::ReleaseVersion;
use windshare_activation::InstallChannel;

// Explorer activations and the user's first share should not compete with a version lookup.
const STARTUP_DELAY: Duration = Duration::from_secs(15);

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum DesktopBuild {
    Development,
    UnstampedRelease,
    Release(ReleaseVersion),
}

impl DesktopBuild {
    fn detect(channel: InstallChannel, stamp: Option<&str>) -> Self {
        match channel {
            InstallChannel::Development => Self::Development,
            InstallChannel::Release => stamp
                .and_then(|tag| ReleaseVersion::parse(tag.trim()))
                .map_or(Self::UnstampedRelease, Self::Release),
        }
    }

    const fn comparable(self, preview: bool) -> Option<ReleaseVersion> {
        match self {
            Self::Release(version) if !preview => Some(version),
            _ => None,
        }
    }
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Automatic {
    #[default]
    Enabled,
    Disabled,
}

impl PreferenceChoice for Automatic {
    const KEY: &'static str = "automatic-update-checks";

    fn code(self) -> &'static str {
        match self {
            Self::Enabled => "enabled",
            Self::Disabled => "disabled",
        }
    }

    fn parse(value: &str) -> Option<Self> {
        match value {
            "enabled" => Some(Self::Enabled),
            "disabled" => Some(Self::Disabled),
            _ => None,
        }
    }
}

#[derive(Debug, Clone, Copy)]
enum Trigger {
    Automatic,
    Manual,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
enum Activity {
    #[default]
    Idle,
    Checking,
    Failed,
}

#[derive(Default)]
struct History {
    latest: Option<ReleaseVersion>,
    activity: Activity,
}

impl History {
    fn begin(&mut self) -> bool {
        if self.activity == Activity::Checking {
            return false;
        }
        self.activity = Activity::Checking;
        true
    }

    const fn finish(&mut self, latest: Option<ReleaseVersion>) -> Duration {
        if let Some(version) = latest {
            self.latest = Some(version);
            self.activity = Activity::Idle;
            cache::CHECK_INTERVAL
        } else {
            // An offline retry should not take away the link to an already discovered update.
            self.activity = Activity::Failed;
            cache::RETRY_INTERVAL
        }
    }

    fn available(&self, current: ReleaseVersion) -> Option<ReleaseVersion> {
        self.latest.filter(|latest| *latest > current)
    }
}

pub enum Updates {
    Inactive(DesktopBuild),
    Active(Monitor),
}

pub struct Monitor {
    current: ReleaseVersion,
    automatic: Preference<Automatic>,
    history: History,
    wakeup: Option<Task<()>>,
}

impl Updates {
    pub fn new(preview: bool, cx: &Context<Desktop>) -> Self {
        let build = DesktopBuild::detect(
            InstallChannel::current(),
            option_env!("WINDSHARE_RELEASE_VERSION"),
        );
        let Some(current) = build.comparable(preview) else {
            return Self::Inactive(build);
        };
        let mut automatic = Preference::load();
        if automatic.persistence == Persistence::LoadFailed {
            // Do not override an unreadable opt-out with the default.
            automatic.choice = Automatic::Disabled;
        }
        let mut monitor = Monitor {
            current,
            automatic,
            history: History::default(),
            wakeup: None,
        };
        if monitor.automatic.choice == Automatic::Enabled {
            monitor.restore(cx);
        }
        Self::Active(monitor)
    }

    pub fn available(&self) -> Option<ReleaseVersion> {
        match self {
            Self::Inactive(_) => None,
            Self::Active(monitor) => monitor.history.available(monitor.current),
        }
    }

    pub fn set_automatic(&mut self, choice: Automatic, cx: &Context<Desktop>) {
        let Self::Active(monitor) = self else { return };
        monitor.automatic.select(choice);
        monitor.wakeup = None;
        if choice == Automatic::Enabled && monitor.history.activity != Activity::Checking {
            monitor.restore(cx);
        }
    }
}

impl Monitor {
    fn restore(&mut self, cx: &Context<Desktop>) {
        self.wakeup = Some(cx.spawn(async move |view, cx| {
            let recent = blocking::unblock(cache::load).await;
            let _ = view.update(cx, |desktop, cx| {
                let Updates::Active(monitor) = &mut desktop.updates else {
                    return;
                };
                let mut delay = STARTUP_DELAY;
                if let Some(recent) = recent {
                    delay = delay.max(recent.remaining);
                    if let Some(latest) = recent.latest {
                        monitor.history.latest = Some(latest);
                        cx.notify();
                    }
                    tracing::debug!(
                        event = "desktop.update_cache_used",
                        session = std::process::id(),
                        latest = ?recent.latest,
                        next_check_seconds = delay.as_secs(),
                    );
                }
                monitor.schedule(delay, cx);
            });
        }));
    }

    fn schedule(&mut self, delay: Duration, cx: &Context<Desktop>) {
        if self.automatic.choice == Automatic::Disabled {
            return;
        }
        self.wakeup = Some(cx.spawn(async move |view, cx| {
            cx.background_executor().timer(delay).await;
            let _ = view.update(cx, |desktop, cx| {
                desktop.check_updates(Trigger::Automatic, cx);
            });
        }));
    }
}

impl Desktop {
    fn check_updates(&mut self, trigger: Trigger, cx: &mut Context<Self>) {
        let Updates::Active(monitor) = &mut self.updates else {
            return;
        };
        if !monitor.history.begin() {
            return;
        }
        // A manual check supersedes a pending cache restore or automatic timer.
        monitor.wakeup = None;
        let current = monitor.current;
        let operation = self.next_operation();
        tracing::info!(
            event = "desktop.update_check_started",
            session = std::process::id(),
            operation, ?trigger, %current
        );
        cx.notify();
        cx.spawn(async move |view, cx| {
            let result = blocking::unblock(|| {
                let result = github::latest();
                cache::save(result.as_ref().ok().copied());
                result
            })
            .await;
            let _ = view.update(cx, |desktop, cx| {
                let Updates::Active(monitor) = &mut desktop.updates else {
                    return;
                };
                let delay = monitor.history.finish(result.as_ref().ok().copied());
                tracing::info!(
                    event = "desktop.update_check_finished",
                    session = std::process::id(),
                    operation, ?trigger, %current, ?result,
                    available = monitor.history.available(current).is_some(),
                    automatic = ?monitor.automatic.choice,
                    delay_seconds = delay.as_secs(),
                );
                monitor.schedule(delay, cx);
                cx.notify();
            });
        })
        .detach();
    }
}

#[cfg(test)]
#[path = "release_tests.rs"]
mod tests;
