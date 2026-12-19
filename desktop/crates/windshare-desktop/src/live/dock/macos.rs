use super::{Failure, Queue, Report};
use crate::{
    live::{
        SubmissionError, application::Application, handle_macos_open_urls_result, quit::HostCleanup,
    },
    localization::Language,
};
use gpui::{BackgroundExecutor, ForegroundExecutor, FutureExt};
use std::{
    cell::RefCell,
    rc::Rc,
    time::{Duration, Instant},
};
use windshare_activation::{
    InstanceOwner, Scope, Server,
    macos::{self, DockHandoff, DockRequest},
};

// Listener teardown, launch and every receipt share one absolute deadline.
const HANDOFF_LIMIT: Duration = Duration::from_secs(5);
const BADGE_DELAY: Duration = Duration::from_secs(1);

struct Owner {
    server: Server,
    lock: InstanceOwner,
    scope: Scope,
    compact: bool,
}

impl Owner {
    fn release(self, deadline: Instant) -> Result<DockHandoff, Failure> {
        // A late listener drop could unlink the successor's socket.
        drop(self.server);
        drop(self.lock);
        DockHandoff::new(self.scope, self.compact, deadline).map_err(|error| {
            tracing::error!(event = "activation.macos_handoff_unavailable", session = std::process::id(), %error);
            Failure::NotSubmitted
        })
    }
}

struct Inbox {
    queue: Queue,
    owner: Option<Owner>,
    report: Report,
    notice: Option<Language>,
    badge: Badge,
}

#[derive(Default, PartialEq, Eq)]
enum Badge {
    #[default]
    Idle,
    Waiting,
    Visible,
}

// Keep queue decisions and the final drain on the same foreground turn as
// AppKit callbacks. Only blocking teardown and IPC leave the main thread.
#[derive(Clone)]
pub(in crate::live) struct Dock {
    inbox: Rc<RefCell<Inbox>>,
    foreground: ForegroundExecutor,
    background: BackgroundExecutor,
}

#[expect(
    clippy::future_not_send,
    reason = "Only the AppKit foreground executor owns the queue and Dock tile"
)]
impl Dock {
    pub(in crate::live) fn register(
        app: &gpui::Application,
        application: &Application,
        scope: Scope,
        server: Server,
        lock: InstanceOwner,
        compact: bool,
    ) -> Self {
        let dock = Self {
            foreground: app.foreground_executor(),
            background: app.background_executor(),
            inbox: Rc::new(RefCell::new(Inbox {
                queue: Queue::default(),
                notice: None,
                report: Report::default(),
                badge: Badge::default(),
                owner: Some(Owner {
                    server,
                    lock,
                    scope,
                    compact,
                }),
            })),
        };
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

    pub(in crate::live) fn begin_shutdown(&self, language: Language) {
        self.inbox.borrow_mut().notice = Some(language);
    }

    fn enqueue(&self, request: DockRequest) {
        let mut inbox = self.inbox.borrow_mut();
        if let Err(error) = inbox.queue.submit(request) {
            tracing::warn!(
                event = "activation.macos_handoff_rejected",
                session = std::process::id(),
                reason = error.reason()
            );
            inbox.report.fail(Failure::Submission(error));
            if inbox.queue.closed {
                drop(inbox);
                self.report();
            }
            return;
        }
        if inbox.badge != Badge::Idle {
            return;
        }
        inbox.badge = Badge::Waiting;
        drop(inbox);
        let pending = Rc::downgrade(&self.inbox);
        let delay = self.background.timer(BADGE_DELAY);
        self.foreground
            .spawn(async move {
                delay.await;
                if let Some(inbox) = pending.upgrade() {
                    if inbox.borrow().queue.closed {
                        return;
                    }
                    inbox.borrow_mut().badge = Badge::Visible;
                    macos::set_handoff_badge(true);
                }
            })
            .detach();
    }

    pub(in crate::live) async fn finish(&self, cleanup: HostCleanup) {
        let first = self.inbox.borrow_mut().queue.next();
        let Some(first) = first else { return };
        if !cleanup.release_confirmed() {
            tracing::warn!(
                event = "activation.macos_handoff_host_unreleased",
                session = std::process::id()
            );
            self.inbox.borrow_mut().report.fail(Failure::NotSubmitted);
        } else if let Err(error) = self.deliver(first).await {
            self.inbox.borrow_mut().report.fail(error);
        }
        let mut inbox = self.inbox.borrow_mut();
        inbox.queue.closed = true;
        inbox.report.failed += inbox.queue.pending.len();
        let visible = inbox.badge == Badge::Visible;
        drop(inbox);
        if visible {
            macos::set_handoff_badge(false);
        }
        self.report();
    }

    fn report(&self) {
        let mut inbox = self.inbox.borrow_mut();
        let session = std::process::id();
        let Report {
            accepted,
            failed,
            failure,
        } = std::mem::take(&mut inbox.report);
        tracing::info!(
            event = "activation.macos_handoff_finished",
            session,
            accepted,
            failed
        );
        let Some(failure) = failure else { return };
        let Some(language) = inbox.notice.take() else {
            return;
        };
        drop(inbox);
        let selection_message;
        let message = match failure {
            Failure::Selection(reason) => language.selection_url_error(reason),
            Failure::InvalidSelection { request, error } => {
                let reason = language
                    .admission_error(windshare_host::AdmissionError::InvalidSelection(error));
                if accepted + failed > 1 {
                    selection_message = language.dock_selection_failure(request, reason);
                    &selection_message
                } else {
                    reason
                }
            }
            Failure::TooLarge => language.share_selection_too_large_text(),
            Failure::Submission(reason) => language.submission_error(reason),
            Failure::Rejected(ref message) => message,
            Failure::Startup(ref failure) => language.dock_startup_failure(failure),
            Failure::NotSubmitted => language.dock_handoff_not_submitted(),
            Failure::Unconfirmed => language.dock_handoff_unconfirmed(),
        };
        macos::report_handoff_failure(&language.dock_handoff_notice(accepted, failed, message));
    }

    async fn deliver(&self, first: DockRequest) -> Result<(), Failure> {
        let session = std::process::id();
        let owner = self
            .inbox
            .borrow_mut()
            .owner
            .take()
            .expect("single shutdown");
        let deadline = Instant::now() + HANDOFF_LIMIT;
        let mut delivery = self
            .background
            .spawn(async move { owner.release(deadline) })
            .with_timeout(HANDOFF_LIMIT, &self.background)
            .await
            .map_err(|_| Failure::NotSubmitted)??;
        let mut pending = Some(first);
        while let Some(request) = pending {
            let remaining = deadline.saturating_duration_since(Instant::now());
            if remaining.is_zero() {
                return Err(Failure::NotSubmitted);
            }
            let (next, result) = self
                .background
                .spawn(async move {
                    let result = delivery.deliver(request);
                    (delivery, result)
                })
                .with_timeout(remaining, &self.background)
                .await
                .map_err(|_| {
                    tracing::warn!(event = "activation.macos_handoff_timeout", session);
                    Failure::Unconfirmed
                })?;
            delivery = next;
            let mut inbox = self.inbox.borrow_mut();
            inbox.report.record(result);
            pending = inbox.queue.next();
        }
        Ok(())
    }
}
