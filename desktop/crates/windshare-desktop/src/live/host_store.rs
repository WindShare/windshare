use gpui::{Context, Entity, Subscription, Window};
use std::sync::Arc;
use windshare_host::{Connection, Controller, Model, ShareState as HostShareState, StopOutcome};

#[cfg(test)]
#[path = "host_store_tests.rs"]
mod tests;

/// Change delivered to a single `HostStore` subscriber.
///
/// Each observer tracks its own cursor against `HostStore::model()`, so
/// non-model notifications (such as `set_exiting`) emit `StateChanged` rather
/// than replaying a prior `(previous, current)` model edge or leaking transitions
/// that occurred before a dialog subscribed.
pub enum HostChange {
    ModelChanged {
        previous: Arc<Model>,
        current: Arc<Model>,
    },
    StateChanged,
}

struct ModelCursor {
    last: Arc<Model>,
}

impl ModelCursor {
    fn new(initial: &Arc<Model>) -> Self {
        Self {
            last: Arc::clone(initial),
        }
    }

    fn observe(&mut self, current: &Arc<Model>) -> HostChange {
        if Arc::ptr_eq(&self.last, current) {
            return HostChange::StateChanged;
        }
        let previous = std::mem::replace(&mut self.last, Arc::clone(current));
        HostChange::ModelChanged {
            previous,
            current: Arc::clone(current),
        }
    }
}

pub struct HostStore {
    controller: Controller,
    model: Arc<Model>,
    exiting: bool,
    browser_setup: Option<String>,
}

impl HostStore {
    pub fn new(controller: Controller, window: &Window, cx: &Context<Self>) -> Self {
        let model = controller.model();
        let observer = controller.clone();
        // Controller::changed() uses a single-consumer MPMC channel; keep exactly
        // one task consuming it and fan out updates to views through GPUI observe.
        cx.spawn_in(window, async move |store, cx| {
            loop {
                observer.changed().await;
                if store.update(cx, Self::refresh).is_err() {
                    break;
                }
            }
        })
        .detach();
        Self {
            controller,
            model,
            exiting: false,
            browser_setup: None,
        }
    }

    /// Observes host notifications with per-subscriber model edge tracking.
    pub fn observe<T: 'static>(
        host: &Entity<Self>,
        cx: &mut Context<T>,
        mut on_change: impl FnMut(&mut T, &HostChange, &mut Context<T>) + 'static,
    ) -> Subscription {
        let mut cursor = ModelCursor::new(host.read(cx).model());
        cx.observe(host, move |this, host, cx| {
            let change = cursor.observe(host.read(cx).model());
            on_change(this, &change, cx);
        })
    }

    /// Observes host notifications within `window` with per-subscriber model edge tracking.
    pub fn observe_in<T: 'static>(
        host: &Entity<Self>,
        window: &mut Window,
        cx: &mut Context<T>,
        mut on_change: impl FnMut(&mut T, &HostChange, &mut Window, &mut Context<T>) + 'static,
    ) -> Subscription {
        let mut cursor = ModelCursor::new(host.read(cx).model());
        cx.observe_in(host, window, move |this, host, window, cx| {
            let change = cursor.observe(host.read(cx).model());
            on_change(this, &change, window, cx);
        })
    }

    fn refresh(&mut self, cx: &mut Context<Self>) {
        let next = self.controller.model();
        if Arc::ptr_eq(&next, &self.model) {
            return;
        }
        if next.connection != Connection::Connected {
            self.browser_setup = None;
        }
        self.model = next;
        cx.notify();
    }

    pub const fn model(&self) -> &Arc<Model> {
        &self.model
    }

    pub const fn controller(&self) -> &Controller {
        &self.controller
    }

    pub fn set_exiting(&mut self, exiting: bool, cx: &mut Context<Self>) {
        if self.exiting != exiting {
            self.exiting = exiting;
            cx.notify();
        }
    }

    pub fn selection_disabled(&self) -> bool {
        self.exiting
            || matches!(
                self.model.connection,
                Connection::Closing | Connection::Closed(_)
            )
    }

    pub fn redeem_supershare_code(
        &mut self,
        code: String,
        key: String,
        cx: &mut Context<Self>,
    ) -> Option<String> {
        let id = self.controller.redeem_supershare_code(code, key);
        self.refresh(cx);
        id
    }

    pub fn submit_account(
        &mut self,
        command: windshare_host::AccountCommand,
        cx: &mut Context<Self>,
    ) -> Option<String> {
        let _ = self.controller.account(command);
        self.refresh(cx);
        self.model.account_request.id().map(str::to_owned)
    }

    pub fn submit_relay_setup(
        &mut self,
        operation_id: &str,
        relay_operation: windshare_host::RelayOperation,
        relay_url: String,
        access: windshare_host::RelayAccess,
        cx: &mut Context<Self>,
    ) -> String {
        let allow_browser = matches!(
            access,
            windshare_host::RelayAccess::Pair
                | windshare_host::RelayAccess::Installation(
                    windshare_host::InstallationDecision::Restart { .. }
                )
        );
        let id = self
            .controller
            .setup_relay(operation_id, relay_operation, relay_url, access);
        self.browser_setup = allow_browser.then(|| id.clone());
        self.refresh(cx);
        id
    }

    pub fn submit_preference(
        &mut self,
        operation_id: &str,
        edit: windshare_host::PreferenceEdit,
        cx: &mut Context<Self>,
    ) -> String {
        let id = self.controller.edit_preference(operation_id, edit);
        self.refresh(cx);
        id
    }

    pub fn confirm_console(&mut self, setup_id: &str, cx: &mut Context<Self>) {
        if self.selection_disabled()
            || !matches!(&self.model.setup, windshare_host::Setup::Running {
                context, step: windshare_host::SetupStep::ConfirmConsole { .. }
            } if context.id == setup_id)
        {
            return;
        }
        if self.controller.confirm_console(setup_id) {
            self.browser_setup = Some(setup_id.to_owned());
        }
        self.refresh(cx);
    }

    // The intent lives only in the window that initiated this setup. A host
    // snapshot can supply the destination but cannot grant permission to open it.
    pub fn take_browser_request(&mut self, setup_id: &str) -> bool {
        if self.browser_setup.as_deref() != Some(setup_id) {
            return false;
        }
        self.browser_setup = None;
        !self.exiting && self.model.connection == Connection::Connected
    }

    pub fn cancel_setup(&mut self, setup_id: &str, cx: &mut Context<Self>) -> bool {
        self.browser_setup = None;
        let accepted = self.controller.cancel_setup(setup_id);
        self.refresh(cx);
        accepted
    }

    pub fn guest_setup(&mut self, setup_id: &str, cx: &mut Context<Self>) -> bool {
        self.browser_setup = None;
        let accepted = self.controller.guest_setup(setup_id);
        self.refresh(cx);
        accepted
    }

    pub fn stop_operation(&mut self, operation_id: &str, cx: &mut Context<Self>) -> StopOutcome {
        let outcome = self.controller.stop_operation(operation_id);
        self.refresh(cx);
        outcome
    }

    pub fn receive_open(
        &mut self,
        input: windshare_host::ReceiveOpenInput,
        cx: &mut Context<Self>,
    ) -> bool {
        let queued = self.controller.receive_open(input);
        self.refresh(cx);
        queued
    }

    pub fn clear_receive_open_error(&mut self, cx: &mut Context<Self>) {
        self.controller.clear_receive_open_error();
        self.refresh(cx);
    }

    pub fn receive_browse(
        &mut self,
        input: windshare_host::ReceiveBrowseInput,
        cx: &mut Context<Self>,
    ) -> bool {
        let queued = self.controller.receive_browse(input);
        self.refresh(cx);
        queued
    }

    pub fn receive_dismiss_page_error(
        &mut self,
        session_id: String,
        cx: &mut Context<Self>,
    ) -> bool {
        let queued = self.controller.receive_dismiss_page_error(session_id);
        self.refresh(cx);
        queued
    }

    pub fn receive_close_session(&mut self, cx: &mut Context<Self>) -> bool {
        let queued = self.controller.receive_close_session();
        self.refresh(cx);
        queued
    }

    pub fn receive_download(
        &mut self,
        input: windshare_host::ReceiveDownloadInput,
        cx: &mut Context<Self>,
    ) -> Option<String> {
        let op = self.controller.receive_download(input);
        self.refresh(cx);
        op
    }

    pub fn receive_pause(&mut self, operation_id: &str, cx: &mut Context<Self>) -> bool {
        let queued = self.controller.receive_pause(operation_id);
        self.refresh(cx);
        queued
    }

    pub fn receive_resume(
        &mut self,
        launch: windshare_host::TransferLaunch,
        connectivity: Option<windshare_host::ReceiveConnectivity>,
        cx: &mut Context<Self>,
    ) -> bool {
        let queued = self.controller.receive_resume(launch, connectivity);
        self.refresh(cx);
        queued
    }

    pub fn restart_checkpoint(
        &mut self,
        operation_id: &str,
        checkpoint: String,
        connectivity: windshare_host::ReceiveConnectivity,
        cx: &mut Context<Self>,
    ) -> bool {
        let queued = self.controller.resume_with_checkpoint(
            windshare_host::TransferLaunch::from_transfers(operation_id),
            Some(checkpoint),
            Some(connectivity),
        );
        self.refresh(cx);
        queued
    }

    pub fn receive_redownload(
        &mut self,
        launch: windshare_host::TransferLaunch,
        discard: windshare_host::DiscardIntent,
        connectivity: Option<windshare_host::ReceiveConnectivity>,
        cx: &mut Context<Self>,
    ) -> bool {
        let queued = self
            .controller
            .receive_redownload(launch, discard, connectivity);
        self.refresh(cx);
        queued
    }

    pub fn receive_discard(
        &mut self,
        operation_id: &str,
        discard: windshare_host::DiscardIntent,
        cx: &mut Context<Self>,
    ) -> bool {
        let queued = self.controller.receive_discard(operation_id, discard);
        self.refresh(cx);
        queued
    }

    pub fn receive_dismiss(&mut self, operation_id: &str, cx: &mut Context<Self>) -> bool {
        let queued = self.controller.receive_dismiss(operation_id);
        self.refresh(cx);
        queued
    }

    pub fn receive_clear_completed(&mut self, cx: &mut Context<Self>) -> bool {
        let queued = self.controller.receive_clear_completed();
        self.refresh(cx);
        queued
    }

    pub fn receive_refresh_retained(
        &mut self,
        destination: String,
        cx: &mut Context<Self>,
    ) -> bool {
        let queued = self.controller.receive_refresh_retained(destination);
        self.refresh(cx);
        queued
    }
}

pub fn host_share_state<'a>(model: &'a Model, operation_id: &str) -> Option<&'a HostShareState> {
    model
        .operations
        .iter()
        .find(|op| op.id == operation_id)
        .and_then(windshare_host::Operation::share)
        .map(|share| &share.state)
}

pub const fn host_share_running(state: &HostShareState) -> bool {
    matches!(
        state,
        HostShareState::Preparing { .. } | HostShareState::Sharing { .. }
    )
}
