use super::{DockRequest, Scope, parse_open_urls, scope::OwnerHandle};
use crate::{
    Activation, ConfigRequirement, EntrySource, OwnerLaunch, ShareIntent,
    delivery::{DeliveryError, DeliverySession, RETRY_INTERVAL},
    protocol::SelectionFeedback,
};
use std::{path::PathBuf, time::Instant};

/// One retiring desktop can have several independent Dock requests. Launch
/// Services only starts the successor. Its IPC receipts settle the requests.
pub struct DockHandoff {
    scope: Scope,
    executable: PathBuf,
    compact: bool,
    config: ConfigRequirement,
    session: DeliverySession<OwnerHandle>,
}

impl DockHandoff {
    /// # Errors
    /// Returns any error locating the current executable or configuration.
    pub fn new(scope: Scope, compact: bool, deadline: Instant) -> anyhow::Result<Self> {
        Self::for_executable(scope, std::env::current_exe()?, compact, deadline)
    }

    pub(super) fn for_executable(
        scope: Scope,
        executable: PathBuf,
        compact: bool,
        deadline: Instant,
    ) -> anyhow::Result<Self> {
        Ok(Self {
            scope,
            executable,
            compact,
            config: ConfigRequirement::current()?,
            session: DeliverySession::new(deadline, RETRY_INTERVAL, SelectionFeedback::Sender),
        })
    }

    /// # Errors
    /// Fails for an invalid selection or if acceptance cannot be confirmed.
    pub fn deliver(&mut self, request: DockRequest) -> Result<(), DeliveryError> {
        let activation = match request {
            DockRequest::Reopen => Activation::ShowWindow,
            DockRequest::OpenUrls(urls) => {
                let paths = objc2::rc::autoreleasepool(|_| parse_open_urls(&urls))
                    .map_err(|cause| DeliveryError::NotSubmitted(cause.into()))?;
                Activation::ShareSelection(ShareIntent::new(EntrySource::FileManager, paths))
            }
        };
        self.session.deliver(
            &self.scope,
            &activation,
            None,
            OwnerLaunch::dock_handoff(&self.executable).with_compact(self.compact),
            &self.config,
        )
    }
}
