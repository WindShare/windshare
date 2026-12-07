use crate::{
    Command, Controller, Failure, PendingReceiveTarget, ReceiveBrowseInput, ReceiveDownloadInput,
    ReceiveOpenInput, ReceiveSelection, model::ReceiveWireInput,
};

#[cfg(test)]
#[path = "receive_tests.rs"]
mod tests;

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
            let result = self.enqueue(Command::ReceiveOpen { receive: wire });
            let model = draft.write();
            match result {
                Ok(()) => {
                    queued = true;
                    model.receive_open_pending = true;
                    model.receive_open_error = None;
                }
                Err(message) => {
                    model.receive_open_pending = false;
                    model.receive_open_error = Some(Failure::from(message));
                }
            }
        });
        if queued {
            let _ = self.shared.wake.notify();
        }
        queued
    }

    pub fn clear_receive_open_error(&self) {
        self.shared.update(|draft| {
            if draft.read().receive_open_error.is_some() {
                draft.write().receive_open_error = None;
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

    pub fn receive_dismiss_page_error(&self, session_id: String) -> bool {
        let wire = ReceiveWireInput {
            session_id,
            ..Default::default()
        };
        self.command(Command::ReceiveDismissPageError { receive: wire })
    }

    pub fn receive_close_session(&self) -> bool {
        self.shared.update(|draft| {
            let model = draft.write();
            model.receive_open_pending = false;
            model.receive_open_error = None;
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
            let target = single_path.and_then(|target_path| {
                let session = draft.read().receive_session.as_ref()?;
                (!session.share_instance.is_empty() && session.session_id == session_id).then(
                    || PendingReceiveTarget {
                        share_instance: session.share_instance.clone(),
                        target_path,
                    },
                )
            });
            let pending_id = target.as_ref().map(|_| self.next_sequence());
            // Hold the model lock across enqueue and fence installation so a fast
            // loopback reply (accepted snapshot or rejection) can never outrun it.
            match self.enqueue(Command::ReceiveDownload {
                operation_id: operation_id.clone(),
                receive: wire,
                pending_id,
            }) {
                Ok(()) => {
                    queued = true;
                    draft.set_command_error(None);
                    if let (Some(id), Some(target)) = (pending_id, target) {
                        draft.write().pending_receive_starts.insert(id, target);
                    }
                }
                Err(message) => draft.set_command_error(Some(Failure::from(message))),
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
        self.enqueue_receive_restart(operation_id, connectivity, |op, receive, pending_id| {
            Command::ReceiveResume {
                operation_id: op,
                receive,
                pending_id,
            }
        })
    }

    pub fn receive_redownload(
        &self,
        operation_id: &str,
        connectivity: Option<crate::ReceiveConnectivity>,
    ) -> bool {
        self.enqueue_receive_restart(operation_id, connectivity, |op, receive, pending_id| {
            Command::ReceiveRedownload {
                operation_id: op,
                receive,
                pending_id,
            }
        })
    }

    fn enqueue_receive_restart(
        &self,
        operation_id: &str,
        connectivity: Option<crate::ReceiveConnectivity>,
        make_command: impl FnOnce(String, Option<ReceiveWireInput>, Option<u64>) -> Command,
    ) -> bool {
        let receive = connectivity.map(|choice| ReceiveWireInput {
            connectivity: Some(choice),
            ..Default::default()
        });
        let mut queued = false;
        self.shared.update(|draft| {
            let target = draft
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
                });
            let pending_id = target.as_ref().map(|_| self.next_sequence());
            match self.enqueue(make_command(operation_id.into(), receive, pending_id)) {
                Ok(()) => {
                    queued = true;
                    draft.set_command_error(None);
                    if let (Some(id), Some(target)) = (pending_id, target) {
                        draft.write().pending_receive_starts.insert(id, target);
                    }
                }
                Err(message) => draft.set_command_error(Some(Failure::from(message))),
            }
        });
        if queued {
            let _ = self.shared.wake.notify();
        }
        queued
    }

    pub fn receive_discard(&self, operation_id: &str) -> bool {
        self.command(Command::ReceiveDiscard {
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
