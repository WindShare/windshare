use super::{
    bundle::LaunchServicesRequest,
    exit_watch::ExitWatch,
    startup::{FailureEndpoint, FailureInbox},
};
use crate::{
    launch::LaunchOrigin,
    transport::{ExitOutcome, OwnerProcess},
};
use anyhow::Context as _;
use block2::RcBlock;
use objc2::rc::{Retained, autoreleasepool};
use objc2_app_kit::{NSRunningApplication, NSWorkspace, NSWorkspaceOpenConfiguration};
use objc2_foundation::{NSArray, NSDate, NSError, NSMutableDictionary, NSString, NSURL};
use std::sync::mpsc::{self, Receiver, TryRecvError};

#[cfg(test)]
#[path = "launch_services_tests.rs"]
mod tests;

pub struct BundleLaunch {
    state: LaunchState,
    failures: Option<FailureInbox>,
}

enum LaunchState {
    Pending(Receiver<anyhow::Result<LaunchObservation>>),
    Completed(LaunchObservation),
}

enum LaunchObservation {
    Instance { watch: ExitWatch, preexisting: bool },
    Unobserved,
}

impl BundleLaunch {
    pub(super) fn open(request: &LaunchServicesRequest) -> anyhow::Result<Self> {
        autoreleasepool(|_| {
            let url = NSURL::from_directory_path(&request.bundle)
                .context("Invalid WindShare bundle URL")?;
            let (config, failures) = configuration(request)?;
            let workspace = NSWorkspace::sharedWorkspace();
            let (tx, rx) = mpsc::channel();
            let requested = NSDate::timeIntervalSinceReferenceDate_class();
            let completion =
                RcBlock::new(move |app: *mut NSRunningApplication, error: *mut NSError| {
                    // SAFETY: AppKit lends both nullable objects for this callback only.
                    // Only owned Rust data crosses back to the delivery loop.
                    let (app, error) = unsafe { (app.as_ref(), error.as_ref()) };
                    let result = launch_result(app, error, requested);
                    // IPC can accept the request before Launch Services calls back.
                    let _ = tx.send(result);
                });
            tracing::info!(
                event = "activation.macos_spawning_bundle_via_launch_services",
                session = std::process::id(),
                bundle = %request.bundle.display(),
                origin = ?request.origin,
                prompts_user_if_needed = config.promptsUserIfNeeded(),
                compact = request.compact
            );
            workspace.openApplicationAtURL_configuration_completionHandler(
                &url,
                &config,
                Some(&completion),
            );
            Ok(Self {
                state: LaunchState::Pending(rx),
                failures,
            })
        })
    }
}

impl OwnerProcess for BundleLaunch {
    fn poll_exit(&mut self) -> anyhow::Result<Option<ExitOutcome>> {
        // Read after observing exit: an app can send its cause and exit between
        // polls, or report before Launch Services has even returned a PID.
        let observation = self.poll_launch();
        if let Some(message) = self.failures.as_ref().and_then(FailureInbox::receive) {
            tracing::warn!(
                event = "activation.macos_startup_failure_received",
                session = std::process::id()
            );
            anyhow::bail!("{message}");
        }
        observation
    }
}

impl BundleLaunch {
    fn poll_launch(&mut self) -> anyhow::Result<Option<ExitOutcome>> {
        if let LaunchState::Pending(rx) = &self.state {
            self.state = LaunchState::Completed(match rx.try_recv() {
                Ok(result) => result?,
                Err(TryRecvError::Empty) => return Ok(None),
                Err(TryRecvError::Disconnected) => {
                    tracing::warn!(event = "activation.macos_launch_callback_lost");
                    LaunchObservation::Unobserved
                }
            });
        }
        if let LaunchState::Completed(LaunchObservation::Instance { watch, preexisting }) =
            &mut self.state
            && watch.exited()
        {
            return Ok(Some(ExitOutcome::StatusUnavailable {
                preexisting: *preexisting,
            }));
        }
        Ok(None)
    }
}

fn launch_result(
    app: Option<&NSRunningApplication>,
    error: Option<&NSError>,
    requested: f64,
) -> anyhow::Result<LaunchObservation> {
    if let Some(error) = error {
        let description = error.localizedDescription();
        tracing::warn!(
            event = "activation.macos_launch_services_failed",
            domain = %error.domain(),
            code = error.code(),
            message = %description
        );
        anyhow::bail!(
            "macOS could not open WindShare: {description} ({} {})",
            error.domain(),
            error.code()
        );
    }
    let Some(app) = app else {
        tracing::warn!(event = "activation.macos_launch_result_missing");
        return Ok(LaunchObservation::Unobserved);
    };
    let pid = app.processIdentifier();
    // The launch date controls eligibility for a bounded retry only. Elapsed
    // startup time never constitutes evidence that the process has exited.
    let preexisting = app
        .launchDate()
        .is_some_and(|date| date.timeIntervalSinceReferenceDate() < requested);
    tracing::info!(
        event = "activation.macos_launch_services_accepted",
        pid,
        preexisting
    );
    let watch = if app.isTerminated() {
        ExitWatch::Exited
    } else {
        ExitWatch::attach(pid)
    };
    Ok(LaunchObservation::Instance { watch, preexisting })
}

fn configuration(
    request: &LaunchServicesRequest,
) -> anyhow::Result<(Retained<NSWorkspaceOpenConfiguration>, Option<FailureInbox>)> {
    let config = NSWorkspaceOpenConfiguration::configuration();
    let mut arguments = Vec::new();
    let failures = if matches!(request.origin, LaunchOrigin::InstalledCli(_)) {
        // Neither AppKit nor the new owner should wait for an alert dismissal.
        // Keep the launcher's reporting role even if only exit tracking works.
        config.setPromptsUserIfNeeded(false);
        let launcher = FailureEndpoint::new();
        arguments.push(NSString::from_str(&launcher.argument()));
        FailureInbox::open(launcher)
            .inspect_err(|error| {
                tracing::warn!(
                    event = "activation.macos_startup_inbox_unavailable",
                    session = std::process::id(),
                    %error
                );
            })
            .ok()
    } else {
        // A forwarding or retiring desktop cannot be its own successor.
        config.setCreatesNewApplicationInstance(true);
        None
    };
    // Reuse the selected bundle, never an identically named installation elsewhere.
    config.setAllowsRunningApplicationSubstitution(false);
    if request.compact {
        arguments.push(NSString::from_str(crate::launch::COMPACT_FLAG));
    }
    config.setArguments(&NSArray::from_retained_slice(&arguments));
    let variables = NSMutableDictionary::<NSString, NSString>::new();
    for (key, value) in &request.environment {
        let value = value
            .to_str()
            .with_context(|| format!("{key} must be UTF-8 for macOS Launch Services"))?;
        variables.insert(&*NSString::from_str(key), &NSString::from_str(value));
    }
    config.setEnvironment(&variables);
    Ok((config, failures))
}
