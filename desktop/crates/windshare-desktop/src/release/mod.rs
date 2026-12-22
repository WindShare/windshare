mod cache;
mod github;
mod history;
mod version;
mod view;

use crate::{
    desktop::Desktop,
    model::Overlay,
    preferences::{Persistence, Preference, PreferenceChoice},
};
use gpui::{Context, Task};
use history::{History, Status, Wake};
use std::time::{Duration, SystemTime, UNIX_EPOCH};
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

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Trigger {
    Automatic,
    Manual,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Activity {
    Restoring,
    ManualQueued,
    Idle,
    Checking,
    ManualFailure,
}

impl Activity {
    const fn checking(self) -> bool {
        matches!(self, Self::ManualQueued | Self::Checking)
    }

    const fn begin(&mut self, trigger: Trigger) -> bool {
        match *self {
            Self::Restoring => {
                // A fast click must not discard the last success while disk I/O is pending.
                if matches!(trigger, Trigger::Manual) {
                    *self = Self::ManualQueued;
                }
                false
            }
            Self::Checking | Self::ManualQueued => false,
            Self::Idle | Self::ManualFailure => {
                *self = Self::Checking;
                true
            }
        }
    }

    const fn restored(&mut self) -> Option<Trigger> {
        let queued = matches!(self, Self::ManualQueued);
        *self = Self::Idle;
        if queued { Some(Trigger::Manual) } else { None }
    }

    const fn finished(trigger: Trigger, success: bool) -> Self {
        match (trigger, success) {
            (Trigger::Manual, false) => Self::ManualFailure,
            _ => Self::Idle,
        }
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
    status: Status,
    activity: Activity,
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
        // The preference controls network requests, not local knowledge from a manual check.
        cx.spawn(async move |view, cx| {
            let history = blocking::unblock(cache::load).await;
            let _ = view.update(cx, |desktop, cx| desktop.restore_updates(history, cx));
        })
        .detach();
        Self::Active(Monitor {
            current,
            automatic,
            history: History::Empty,
            status: Status::Unknown,
            activity: Activity::Restoring,
            wakeup: None,
        })
    }

    pub const fn available(&self) -> Option<ReleaseVersion> {
        match self {
            Self::Inactive(_) => None,
            Self::Active(monitor) => monitor.status.available(),
        }
    }

    pub fn set_automatic(&mut self, choice: Automatic, cx: &Context<Desktop>) {
        let Self::Active(monitor) = self else { return };
        monitor.automatic.select(choice);
        if matches!(monitor.activity, Activity::Idle | Activity::ManualFailure) {
            monitor.schedule(STARTUP_DELAY, cx);
        }
    }
}

fn now() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs()
}

impl Monitor {
    fn schedule(&mut self, minimum_delay: Duration, cx: &Context<Desktop>) {
        let review = self.history.review(self.current, now());
        self.status = review.status;
        let next = review.next_wake(self.automatic.choice, minimum_delay);
        tracing::debug!(
            event = "desktop.update_scheduled",
            session = std::process::id(),
            status = ?self.status,
            ?next
        );
        self.wakeup = next.map(|(delay, wake)| {
            cx.spawn(async move |view, cx| {
                cx.background_executor().timer(delay).await;
                let _ = view.update(cx, |desktop, cx| match wake {
                    Wake::Check => desktop.check_updates(Trigger::Automatic, cx),
                    Wake::Expire => {
                        let Updates::Active(monitor) = &mut desktop.updates else {
                            return;
                        };
                        let previous = monitor.status.available();
                        monitor.schedule(minimum_delay.saturating_sub(delay), cx);
                        desktop.notify_update_change(previous, cx);
                    }
                });
            })
        });
    }
}

impl Desktop {
    fn notify_update_change(&self, previous: Option<ReleaseVersion>, cx: &mut Context<Self>) {
        if self.updates.available() != previous
            || self
                .overlays
                .iter()
                .any(|frame| matches!(frame.content, Overlay::About))
        {
            cx.notify();
        }
    }

    fn restore_updates(&mut self, history: History, cx: &mut Context<Self>) {
        let Updates::Active(monitor) = &mut self.updates else {
            return;
        };
        monitor.history = history;
        tracing::debug!(
            event = "desktop.update_cache_restored",
            session = std::process::id(),
            ?history,
            automatic = ?monitor.automatic.choice,
            manual_queued = monitor.activity == Activity::ManualQueued,
        );
        if let Some(trigger) = monitor.activity.restored() {
            self.check_updates(trigger, cx);
            return;
        }
        monitor.schedule(STARTUP_DELAY, cx);
        self.notify_update_change(None, cx);
    }

    fn check_updates(&mut self, trigger: Trigger, cx: &mut Context<Self>) {
        let Updates::Active(monitor) = &mut self.updates else {
            return;
        };
        if !monitor.activity.begin(trigger) {
            if monitor.activity == Activity::ManualQueued {
                cx.notify();
            }
            return;
        }
        monitor.wakeup = None;
        let current = monitor.current;
        let history = monitor.history;
        let previous = monitor.status.available();
        monitor.status = history.review(current, now()).status;
        let operation = self.next_operation();
        tracing::info!(
            event = "desktop.update_check_started",
            session = std::process::id(),
            operation, ?trigger, %current
        );
        self.notify_update_change(previous, cx);
        cx.spawn(async move |view, cx| {
            let (result, history) = blocking::unblock(move || {
                let result = github::latest();
                let history = history.recorded(result.as_ref().ok().copied(), now());
                cache::save(history);
                (result, history)
            })
            .await;
            let _ = view.update(cx, |desktop, cx| {
                let Updates::Active(monitor) = &mut desktop.updates else {
                    return;
                };
                let previous = monitor.status.available();
                monitor.history = history;
                monitor.activity = Activity::finished(trigger, result.is_ok());
                monitor.schedule(Duration::ZERO, cx);
                tracing::info!(
                    event = "desktop.update_check_finished",
                    session = std::process::id(),
                    operation, ?trigger, %current, ?result,
                    status = ?monitor.status,
                    automatic = ?monitor.automatic.choice,
                );
                desktop.notify_update_change(previous, cx);
            });
        })
        .detach();
    }
}

#[cfg(test)]
#[path = "release_tests.rs"]
mod tests;
