use crate::{
    localization::format_bytes,
    model::{Share, ShareAge, ShareContents, ShareError, ShareState, StartupWait},
    sharing::SharePublication,
};
use std::time::{Duration, SystemTime};
use windshare_host::{
    Model, Operation, OperationState, Outcome, SelectedRoot, ShareState as HostState,
};
use windshare_ui::Icon;

pub fn has_official_account(model: &Model) -> bool {
    model
        .account
        .as_ref()
        .is_some_and(|view| view.status.selected().is_some())
}

const fn stopping_cancelled(state: &ShareState) -> bool {
    match state {
        ShareState::Stopping { cancelled } => *cancelled,
        ShareState::Live { .. } => false,
        _ => true,
    }
}

pub(super) fn selection_name(operation: &Operation, count: usize) -> String {
    let Some(path) = operation.paths.first() else {
        return String::new();
    };
    let name = path
        .file_name()
        .unwrap_or(path.as_os_str())
        .to_string_lossy();
    if count > 1 {
        format!("{name} + {}", count - 1)
    } else {
        name.into_owned()
    }
}

pub fn update_share(
    share: &mut Share,
    operation: &Operation,
    has_account: bool,
    locally_stopping: bool,
) {
    // Freeze the account presence recorded when RelayAnonymousDisallowed was
    // first observed so later sign-ins or sign-outs never rewrite past failures.
    let frozen_has_account = match share.error() {
        Some(ShareError::RelayAnonymousDisallowed { has_account }) => Some(*has_account),
        _ => None,
    };
    let error = operation
        .failure()
        .map(|failure| ShareError::from_failure(failure, frozen_has_account.unwrap_or(has_account)))
        .or_else(|| {
            operation
                .error()
                .map(|msg| ShareError::Message(msg.to_owned()))
        });
    match &operation.state {
        OperationState::Submitting => {
            share.omissions = None;
            share.state = if locally_stopping {
                ShareState::Stopping {
                    cancelled: stopping_cancelled(&share.state),
                }
            } else {
                ShareState::Preparing {
                    error: None,
                    wait: None,
                }
            };
        }
        OperationState::Rejected(_) => {
            share.omissions = None;
            share.state = ShareState::Failed {
                error,
                authorization: None,
            };
        }
        OperationState::Accepted(task) => {
            share.omissions = task
                .omissions
                .clone()
                .filter(|omissions| omissions.count > 0);
            if let Some(created) =
                SystemTime::UNIX_EPOCH.checked_add(Duration::from_millis(task.created_at_ms))
            {
                share.age = ShareAge::CreatedAt(created);
            }
            if let Some(selection) = &task.selection {
                let count = usize::try_from(selection.count).unwrap_or(usize::MAX);
                match &selection.root {
                    Some(SelectedRoot::File { name, file_size }) => {
                        share.name.clone_from(name);
                        share.symbol = Icon::File;
                        share.size = Some(format_bytes(*file_size));
                    }
                    Some(SelectedRoot::Directory { name }) => {
                        share.name.clone_from(name);
                        share.symbol = Icon::Folder;
                        share.size = None;
                    }
                    // The host keeps the first path but may collapse repeated arguments.
                    None if !matches!(share.contents, ShareContents::Selected(old) if old == count) =>
                    {
                        share.name = selection_name(operation, count);
                    }
                    None => {}
                }
                share.contents = ShareContents::Selected(count);
            }
            if locally_stopping && !matches!(task.state, HostState::Finished { .. }) {
                share.state = ShareState::Stopping {
                    cancelled: stopping_cancelled(&share.state),
                };
                return;
            }
            match &task.state {
                HostState::AwaitingAuthorization {
                    authorization,
                    relay_alternatives,
                } => {
                    share.state = ShareState::AwaitingAuthorization {
                        authorization: authorization.clone(),
                        relay_alternatives: relay_alternatives.clone(),
                    };
                }
                HostState::AwaitingConfiguration { blocking, .. } => {
                    share.state = ShareState::AwaitingConfiguration {
                        blocking: *blocking,
                        error,
                    };
                }
                HostState::AwaitingNetwork { blocking, .. } => {
                    share.state = ShareState::AwaitingNetwork {
                        blocking: *blocking,
                        error,
                    };
                }
                HostState::Admitting => {
                    share.state = ShareState::Preparing { error, wait: None };
                }
                HostState::Preparing {
                    startup_retry_at_ms,
                    relay,
                    ..
                } => {
                    let wait = startup_retry_at_ms
                        .map(StartupWait::RetryAt)
                        .or_else(|| relay.as_ref()?.proxy_problem.map(StartupWait::Proxy));
                    share.state = ShareState::Preparing { error, wait };
                }
                HostState::Sharing {
                    url,
                    backup_url,
                    idle,
                    relay,
                    ..
                } => {
                    let relay_status = relay
                        .as_ref()
                        .map(windshare_host::RelayAvailability::status);
                    // Preserve the existing SharePublication so steady-state snapshots
                    // do not re-encode the cached QR image.
                    if let ShareState::Live {
                        publication,
                        relay_status: current,
                        idle: current_idle,
                    } = &mut share.state
                        && publication.matches(url, backup_url.as_deref())
                    {
                        *current = relay_status;
                        *current_idle = *idle;
                    } else {
                        share.state = ShareState::Live {
                            publication: SharePublication::new(
                                url.clone(),
                                backup_url.clone().map(Into::into),
                            ),
                            idle: *idle,
                            relay_status,
                        };
                    }
                }
                HostState::Stopping { .. } => {
                    share.state = ShareState::Stopping {
                        cancelled: stopping_cancelled(&share.state),
                    };
                }
                HostState::Finished {
                    result,
                    authorization,
                    ..
                } => {
                    share.state = match result.outcome {
                        Outcome::Stopped => ShareState::Stopped {
                            error,
                            reason: result.stop_reason,
                        },
                        Outcome::Cancelled => ShareState::Cancelled { error },
                        Outcome::Failed => ShareState::Failed {
                            error,
                            authorization: authorization.clone(),
                        },
                    };
                }
            }
        }
    }
}

#[cfg(test)]
#[path = "projection_tests.rs"]
mod tests;
