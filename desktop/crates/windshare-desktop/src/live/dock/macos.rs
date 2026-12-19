use super::Queue;
use crate::live::{SubmissionError, application::Application, handle_macos_open_urls_result};
use gpui::{BackgroundExecutor, FutureExt};
use std::{
    sync::{Arc, Mutex},
    time::{Duration, Instant},
};
use windshare_activation::{
    InstanceOwner, Scope, Server,
    macos::{self, DockHandoff, DockRequest},
};

// This budget is shared by listener teardown, successor launch and every receipt.
const HANDOFF_LIMIT: Duration = Duration::from_secs(5);

struct Owner {
    server: Server,
    lock: InstanceOwner,
    scope: Scope,
    compact: bool,
}

struct Inbox {
    queue: Queue,
    owner: Option<Owner>,
    failure_notice: Option<&'static str>,
}

#[derive(Clone)]
pub(in crate::live) struct Dock(Arc<Mutex<Inbox>>);

impl Dock {
    pub(in crate::live) fn register(
        app: &gpui::Application,
        application: &Application,
        scope: Scope,
        server: Server,
        lock: InstanceOwner,
        compact: bool,
    ) -> Self {
        let dock = Self(Arc::new(Mutex::new(Inbox {
            queue: Queue::default(),
            failure_notice: None,
            owner: Some(Owner {
                server,
                lock,
                scope,
                compact,
            }),
        })));
        let open = application.clone();
        let drops = dock.clone();
        app.on_open_urls(move |urls| {
            if open.is_closing() {
                drops.enqueue(DockRequest::OpenUrls(urls));
            } else {
                handle_macos_open_urls_result(&open, macos::parse_open_urls(&urls), urls.len());
            }
        });
        let reopen = application.clone();
        let clicks = dock.clone();
        app.on_reopen(move |_| match reopen.reopen() {
            Ok(()) => {}
            Err(SubmissionError::ApplicationClosing) => clicks.enqueue(DockRequest::Reopen),
            Err(error) => tracing::warn!(
                event = "activation.macos_reopen_rejected",
                session = std::process::id(),
                reason = error.reason()
            ),
        });
        dock
    }

    pub(in crate::live) fn begin_shutdown(&self, notice: &'static str) {
        self.0.lock().expect("Dock inbox").failure_notice = Some(notice);
    }

    // Multiple failures in one burst need only one notice.
    fn report_failure(&self) {
        let message = self.0.lock().expect("Dock inbox").failure_notice.take();
        if let Some(message) = message {
            macos::report_handoff_failure(message);
        }
    }

    fn enqueue(&self, request: DockRequest) {
        let result = self.0.lock().expect("Dock inbox").queue.submit(request);
        if let Err(error) = result {
            tracing::warn!(
                event = "activation.macos_handoff_rejected",
                session = std::process::id(),
                reason = error.reason()
            );
            self.report_failure();
        }
    }

    fn next(&self) -> Option<DockRequest> {
        self.0.lock().expect("Dock inbox").queue.next()
    }

    pub(in crate::live) async fn finish(&self, joined: bool, background: &BackgroundExecutor) {
        let Some(first) = self.next() else {
            return;
        };
        let session = std::process::id();
        if !joined {
            // Do not let a second host take ownership while the first may still write.
            tracing::error!(event = "activation.macos_handoff_host_busy", session);
            self.report_failure();
            return;
        }
        let dock = self.clone();
        let deadline = Instant::now() + HANDOFF_LIMIT;
        let worker = background.spawn(async move { dock.deliver(first, deadline) });
        match worker.with_timeout(HANDOFF_LIMIT, background).await {
            Ok(true) => tracing::info!(event = "activation.macos_handoff_accepted", session),
            Ok(false) => self.report_failure(),
            Err(_) => {
                tracing::warn!(event = "activation.macos_handoff_timeout", session);
                self.report_failure();
            }
        }
    }

    fn deliver(&self, first: DockRequest, deadline: Instant) -> bool {
        let session = std::process::id();
        let owner = self
            .0
            .lock()
            .expect("Dock inbox")
            .owner
            .take()
            .expect("single shutdown");
        // A late listener drop can unlink the successor's socket. Keep the
        // election lock until the old listener has actually joined.
        drop(owner.server);
        drop(owner.lock);
        let mut delivery = match DockHandoff::new(owner.scope, owner.compact, deadline) {
            Ok(delivery) => delivery,
            Err(error) => {
                tracing::error!(event = "activation.macos_handoff_unavailable", session, %error);
                return false;
            }
        };
        let mut pending = Some(first);
        let mut accepted = true;
        while let Some(request) = pending {
            if let Err(error) = delivery.deliver(request) {
                accepted = false;
                tracing::warn!(event = "activation.macos_handoff_failed", session, %error);
            }
            pending = self.next();
        }
        accepted
    }
}
