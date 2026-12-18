use crate::{
    Command, Controller, Failure, PendingReceiveStart, PendingReceiveTarget, ReceiveBrowseInput,
    ReceiveDownloadInput, ReceiveOpenInput, ReceiveSelection, model::ReceiveWireInput,
};

#[cfg(test)]
#[path = "receive_tests.rs"]
mod tests;

/// Local lifecycle of the latest `ReceiveOpen` submission.
///
/// The monotonically assigned local `id` correlates host replies so a stale
/// open acknowledgement or error cannot clobber a newer submission or resurrect
/// an error after `receive_close_session` resets the form.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub enum ReceiveOpenRequest {
    #[default]
    Idle,
    Pending {
        id: u64,
    },
    Failed(Failure),
}

impl ReceiveOpenRequest {
    pub const fn is_pending(&self) -> bool {
        matches!(self, Self::Pending { .. })
    }

    pub const fn error(&self) -> Option<&Failure> {
        match self {
            Self::Failed(error) => Some(error),
            Self::Idle | Self::Pending { .. } => None,
        }
    }

    pub(crate) const fn pending_id(&self) -> Option<u64> {
        match self {
            Self::Pending { id } => Some(*id),
            Self::Idle | Self::Failed(_) => None,
        }
    }

    pub(crate) const fn matches_pending(&self, id: u64) -> bool {
        matches!(self, Self::Pending { id: current } if *current == id)
    }

    pub(crate) fn settle_success(&mut self, id: u64) {
        if self.matches_pending(id) {
            *self = Self::Idle;
        }
    }

    pub(crate) fn settle_failure(&mut self, id: u64, error: Failure) {
        if self.matches_pending(id) {
            *self = Self::Failed(error);
        }
    }

    pub(crate) fn clear_error(&mut self) {
        if matches!(self, Self::Failed(_)) {
            *self = Self::Idle;
        }
    }

    /// Clears an in-flight pending state when the host closes permanently.
    ///
    /// Transient `Connection::Reconnecting` states deliberately do not call
    /// this because `connection::pump` replays unacknowledged commands once the
    /// loopback control socket reconnects. Any already-surfaced `Failed` error
    /// is preserved.
    pub(crate) fn close(&mut self) -> bool {
        if matches!(self, Self::Pending { .. }) {
            *self = Self::Idle;
            return true;
        }
        false
    }
}

impl Controller {
    pub fn receive_open(&self, input: ReceiveOpenInput) -> bool {
        let wire = ReceiveWireInput {
            url: input.url,
            separate_key: input.separate_key.unwrap_or_default(),
            connectivity: Some(input.connectivity),
            ..Default::default()
        };
        let mut queued = false;
        self.shared.update(|draft| {
            let pending_id = self.next_sequence();
            // Hold the model lock across enqueue and state installation so a fast
            // loopback reply cannot settle before `ReceiveOpenRequest::Pending` is recorded.
            let next = match self.enqueue_command(Command::ReceiveOpen {
                receive: wire,
                pending_id,
            }) {
                Ok(()) => {
                    queued = true;
                    ReceiveOpenRequest::Pending { id: pending_id }
                }
                Err(error) => ReceiveOpenRequest::Failed(error.into_failure()),
            };
            if draft.read().receive_open_request != next {
                draft.write().receive_open_request = next;
            }
        });
        if queued {
            let _ = self.shared.wake.notify();
        }
        queued
    }

    pub fn clear_receive_open_error(&self) {
        self.shared.update(|draft| {
            if draft.read().receive_open_request.error().is_some() {
                draft.write().receive_open_request.clear_error();
            }
        });
    }

    pub fn receive_browse(&self, input: ReceiveBrowseInput) -> bool {
        let wire = ReceiveWireInput {
            session_id: input.session_id,
            directory_id: input.directory_id.unwrap_or_default(),
            name: input.name.unwrap_or_default(),
            breadcrumb_index: input.breadcrumb_index,
            page_index: input.page_index,
            force_refresh: input.force_refresh,
            retry: input.retry,
            ..Default::default()
        };
        self.command(Command::ReceiveBrowse { receive: wire })
    }

    /// A drawer read has no effect on the shared model or transfer command errors.
    /// Closing the reply channel signals rejection or a disconnected controller.
    pub async fn receive_conflict_page(
        &self,
        operation_id: &str,
        conflict_page: crate::ConflictPageRequest,
    ) -> Option<Vec<crate::ReceiveItemFailure>> {
        let (reply, response) = async_channel::bounded(1);
        self.enqueue_command(Command::ReceiveConflictPage {
            operation_id: operation_id.into(),
            conflict_page,
            reply,
        })
        .ok()?;
        let _ = self.shared.wake.notify();
        response.recv().await.ok()
    }

    pub fn receive_dismiss_page_error(&self, session_id: String) -> bool {
        let wire = ReceiveWireInput {
            session_id,
            ..Default::default()
        };
        self.command(Command::ReceiveDismissPageError { receive: wire })
    }

    pub fn receive_close_session(&self) -> bool {
        self.shared.update(|draft| {
            if draft.read().receive_open_request != ReceiveOpenRequest::Idle {
                draft.write().receive_open_request = ReceiveOpenRequest::Idle;
            }
        });
        self.command(Command::ReceiveCloseSession)
    }

    pub fn receive_download(&self, input: ReceiveDownloadInput) -> Option<String> {
        let operation_id = self.operation_id("receive");
        let selection_mode = input.selection.mode_name().to_owned();
        let single_path = match &input.selection {
            ReceiveSelection::Paths(paths) if paths.len() == 1 && !paths[0].is_empty() => {
                Some(paths[0].clone())
            }
            _ => None,
        };
        let (
            default_selected,
            paths,
            include_directory_ids,
            include_file_ids,
            exclude_directory_ids,
            exclude_file_ids,
        ) = match input.selection {
            ReceiveSelection::All => (
                false,
                Vec::new(),
                Vec::new(),
                Vec::new(),
                Vec::new(),
                Vec::new(),
            ),
            ReceiveSelection::Paths(paths) => {
                (false, paths, Vec::new(), Vec::new(), Vec::new(), Vec::new())
            }
            ReceiveSelection::Nodes {
                default_selected,
                include_directory_ids,
                include_file_ids,
                exclude_directory_ids,
                exclude_file_ids,
            } => (
                default_selected,
                Vec::new(),
                include_directory_ids,
                include_file_ids,
                exclude_directory_ids,
                exclude_file_ids,
            ),
        };
        let session_id = input.session_id.clone();
        let wire = ReceiveWireInput {
            session_id: input.session_id,
            destination: input.destination,
            selection_mode,
            default_selected,
            paths,
            include_directory_ids,
            include_file_ids,
            exclude_directory_ids,
            exclude_file_ids,
            display_name: input.display_name.unwrap_or_default(),
            display_kind: input.display_kind,
            connectivity: input.connectivity,
            ..Default::default()
        };
        let mut queued = false;
        self.shared.update(|draft| {
            let pending = single_path
                .and_then(|target_path| {
                    let session = draft.read().receive_session.as_ref()?;
                    (!session.share_instance.is_empty() && session.session_id == session_id).then(
                        || PendingReceiveTarget {
                            share_instance: session.share_instance.clone(),
                            target_path,
                        },
                    )
                })
                .map_or(PendingReceiveStart::Unscoped, PendingReceiveStart::Entry);
            let pending_id = self.next_sequence();
            // Hold the model lock across enqueue and fence installation so a fast
            // loopback reply (accepted snapshot or rejection) can never outrun it.
            match self.enqueue_command(Command::ReceiveDownload {
                operation_id: operation_id.clone(),
                receive: wire,
                pending_id,
            }) {
                Ok(()) => {
                    queued = true;
                    draft.set_command_error(None);
                    draft
                        .write()
                        .pending_receive_starts
                        .insert(pending_id, pending);
                }
                Err(error) => {
                    let reason = error.reason();
                    let failure = error.into_failure();
                    tracing::warn!(
                        event = "desktop.receive_download_enqueue_failed",
                        session_id = ?draft.read().session_id,
                        operation_id = %operation_id,
                        reason,
                        error_code = %failure.code,
                    );
                    draft.set_command_error(Some(failure));
                }
            }
        });
        if queued {
            let _ = self.shared.wake.notify();
        }
        queued.then_some(operation_id)
    }

    pub fn receive_pause(&self, operation_id: &str) -> bool {
        self.command(Command::ReceivePause {
            operation_id: operation_id.into(),
        })
    }

    pub fn receive_resume(
        &self,
        operation_id: &str,
        connectivity: Option<crate::ReceiveConnectivity>,
    ) -> bool {
        self.resume_with_checkpoint(operation_id, None, connectivity)
    }

    pub fn resume_with_checkpoint(
        &self,
        operation_id: &str,
        restart_checkpoint: Option<String>,
        connectivity: Option<crate::ReceiveConnectivity>,
    ) -> bool {
        self.enqueue_receive_restart(operation_id, connectivity, |op, receive, pending_id| {
            Command::ReceiveResume {
                restart_checkpoint,
                operation_id: op,
                receive,
                pending_id,
            }
        })
    }

    pub fn receive_redownload(
        &self,
        operation_id: &str,
        discard: crate::DiscardIntent,
        connectivity: Option<crate::ReceiveConnectivity>,
    ) -> bool {
        self.enqueue_receive_restart(operation_id, connectivity, |op, receive, pending_id| {
            Command::ReceiveRedownload {
                operation_id: op,
                discard,
                receive,
                pending_id,
            }
        })
    }

    fn enqueue_receive_restart(
        &self,
        operation_id: &str,
        connectivity: Option<crate::ReceiveConnectivity>,
        make_command: impl FnOnce(String, Option<ReceiveWireInput>, u64) -> Command,
    ) -> bool {
        let receive = connectivity.map(|choice| ReceiveWireInput {
            connectivity: Some(choice),
            ..Default::default()
        });
        let mut queued = false;
        self.shared.update(|draft| {
            let pending = draft
                .read()
                .receives
                .iter()
                .find(|transfer| {
                    transfer.operation_id == operation_id
                        && !transfer.share_instance.is_empty()
                        && !transfer.target_path.is_empty()
                })
                .map(|transfer| PendingReceiveTarget {
                    share_instance: transfer.share_instance.clone(),
                    target_path: transfer.target_path.clone(),
                })
                .map_or(PendingReceiveStart::Unscoped, PendingReceiveStart::Entry);
            let pending_id = self.next_sequence();
            match self.enqueue_command(make_command(operation_id.into(), receive, pending_id)) {
                Ok(()) => {
                    queued = true;
                    draft.set_command_error(None);
                    draft
                        .write()
                        .pending_receive_starts
                        .insert(pending_id, pending);
                }
                Err(error) => draft.set_command_error(Some(error.into_failure())),
            }
        });
        if queued {
            let _ = self.shared.wake.notify();
        }
        queued
    }

    pub fn receive_discard(&self, operation_id: &str, discard: crate::DiscardIntent) -> bool {
        self.command(Command::ReceiveDiscard {
            discard,
            operation_id: operation_id.into(),
        })
    }

    pub fn receive_dismiss(&self, operation_id: &str) -> bool {
        self.command(Command::ReceiveDismiss {
            operation_id: operation_id.into(),
        })
    }

    pub fn receive_clear_completed(&self) -> bool {
        self.command(Command::ReceiveClearCompleted)
    }

    pub fn receive_refresh_retained(&self, destination: String) -> bool {
        let wire = ReceiveWireInput {
            destination,
            ..Default::default()
        };
        self.command(Command::ReceiveRefreshRetained { receive: wire })
    }
}
