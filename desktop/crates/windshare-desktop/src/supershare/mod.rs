mod backdrop;
mod checkout;
mod emblem;
mod layout;
mod offer;
mod payments;
mod redeem;
mod redeem_flow;
mod redemption;
mod state;
mod storage;
mod visuals;

use crate::live::HostStore;
use crate::localization::{LanguageSettings, Text, language};
use gpui::{
    AppContext, ClipboardItem, Context, Entity, EventEmitter, FocusHandle, Focusable, Subscription,
    Task, Window, prelude::*,
};
use offer::EnabledMode;
use payments::{Coin, Payment};
use redeem_flow::{RateLimitPoll, RedeemFlow};
use state::{
    Action, Attempt, CONFIRM_DELAY, Confirmation, ENABLE_DELAY, ExpirationCheck, FocusTarget, Page,
    Plan, State,
};
use std::time::{Duration, Instant, SystemTime};
use storage::Storage;
use windshare_ui::{Button, Input, InputEvent};

pub use backdrop::backdrop;
pub use redeem::RedeemMode;
pub use visuals::brand_mark;

// Wake hourly while a 1-month activation is active so system sleep or wall-clock
// adjustments cannot defer local expiration for weeks.
const EXPIRATION_POLL_CAP: Duration = Duration::from_hours(1);
const COPY_FEEDBACK: Duration = Duration::from_secs(2);

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Copied {
    Address(Coin),
    SupportEmail,
}

pub struct SuperShare {
    mode: RedeemMode,
    redemption: RedeemFlow,
    storage: Storage,
    state: State,
    code: Entity<Input>,
    primary_focus: FocusHandle,
    container_focus: FocusHandle,
    visible: bool,
    sequence: usize,
    copied: Option<Copied>,
    copy_reset: Option<Task<()>>,
    expiration_task: Option<Task<()>>,
    rate_limit_task: Option<Task<()>>,
    _subscriptions: Vec<Subscription>,
}

impl Focusable for SuperShare {
    fn focus_handle(&self, cx: &gpui::App) -> FocusHandle {
        match self.focus_target() {
            FocusTarget::Primary => self.primary_focus.clone(),
            FocusTarget::CodeInput => self.code.read(cx).focus_handle(cx),
            FocusTarget::Container => self.container_focus.clone(),
        }
    }
}

pub enum SuperShareEvent {
    StartSharing,
    FocusChanged,
}
impl EventEmitter<SuperShareEvent> for SuperShare {}

impl SuperShare {
    pub fn new(window: &Window, mode: RedeemMode, cx: &mut Context<Self>) -> Self {
        let storage = if mode.is_preview() {
            Storage::ephemeral()
        } else {
            Storage::local_install()
        };
        let state = State::with_activation(storage.load(SystemTime::now()));
        let label = language(cx).text(Text::SuperCode);
        let code = cx.new(|cx| Input::new(label, cx).placeholder(label));
        let mut subscriptions = vec![
            cx.observe_global_in::<LanguageSettings>(window, |this, _, cx| {
                let label = language(cx).text(Text::SuperCode);
                this.code
                    .update(cx, |input, cx| input.set_labels(label, label, cx));
                cx.notify();
            }),
            cx.subscribe_in(&code, window, |this, _, event, window, cx| match event {
                InputEvent::Submit if this.redemption.can_edit(this.state) => {
                    this.dispatch(Action::SubmitCode, window, cx);
                }
                InputEvent::ValueChanged if this.redemption.can_edit(this.state) => {
                    this.redemption.changed(this.state);
                    this.sync_rate_limit_timer(cx);
                    cx.notify();
                }
                _ => {}
            }),
        ];
        if let RedeemMode::Native(host) = &mode {
            subscriptions.push(HostStore::observe(host, cx, Self::host_changed));
        }
        let mut this = Self {
            mode,
            redemption: RedeemFlow::default(),
            storage,
            state,
            code,
            primary_focus: cx.focus_handle(),
            container_focus: cx.focus_handle(),
            visible: false,
            sequence: 0,
            copied: None,
            copy_reset: None,
            expiration_task: None,
            rate_limit_task: None,
            _subscriptions: subscriptions,
        };
        this.schedule_expiration(cx);
        this.sync_code_input(cx);
        this
    }

    pub const fn enabled(&self) -> bool {
        self.state.enabled()
    }

    pub(super) fn focus_target(&self) -> FocusTarget {
        self.state
            .page
            .focus_target(self.redemption.can_edit(self.state))
    }

    fn focus_current(&self, window: &mut Window, cx: &mut Context<Self>) {
        let focus = self.focus_handle(cx);
        window.focus(&focus, cx);
    }

    pub(super) fn sync_code_input(&self, cx: &mut Context<Self>) {
        let disabled = !self.redemption.can_edit(self.state);
        self.code
            .update(cx, |input, cx| input.set_disabled(disabled, cx));
    }

    pub(super) fn sync_rate_limit_timer(&mut self, cx: &Context<Self>) {
        let poll = self.redemption.poll_rate_limit(self.state, Instant::now());
        if matches!(poll, RateLimitPoll::Expired) {
            self.rate_limit_task = None;
            self.trace_rate_limit_expired();
            return;
        }
        if !self.visible || !matches!(self.state.page, Page::Redeem { .. }) {
            self.rate_limit_task = None;
            return;
        }
        let RateLimitPoll::Pending { next_tick } = poll else {
            self.rate_limit_task = None;
            return;
        };
        self.rate_limit_task = Some(cx.spawn(async move |view, cx| {
            let mut delay = next_tick;
            loop {
                cx.background_executor().timer(delay).await;
                let Some(next) = view.update(cx, Self::poll_rate_limit).ok().flatten() else {
                    break;
                };
                delay = next;
            }
        }));
    }

    fn poll_rate_limit(&mut self, cx: &mut Context<Self>) -> Option<Duration> {
        if !self.visible || !matches!(self.state.page, Page::Redeem { .. }) {
            self.rate_limit_task = None;
            return None;
        }
        match self.redemption.poll_rate_limit(self.state, Instant::now()) {
            RateLimitPoll::Inactive => {
                self.rate_limit_task = None;
                None
            }
            RateLimitPoll::Pending { next_tick } => {
                cx.notify();
                Some(next_tick)
            }
            RateLimitPoll::Expired => {
                self.rate_limit_task = None;
                self.trace_rate_limit_expired();
                cx.notify();
                None
            }
        }
    }

    fn trace_rate_limit_expired(&self) {
        tracing::info!(
            event = "supershare.rate_limit_expired",
            session = std::process::id(),
            preview = self.mode.is_preview(),
        );
    }

    fn open_checkout(
        &mut self,
        plan: Plan,
        payment: Payment,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.state.open_checkout(plan, payment);
        self.focus_current(window, cx);
    }

    fn return_to_checkout(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if self
            .state
            .return_to_checkout(Payment::default_for(language(cx)))
        {
            self.focus_current(window, cx);
        }
    }

    pub fn enter(&mut self, cx: &mut Context<Self>) {
        self.visible = true;
        self.check_expiration(cx);
        let before = self.state;
        let redemption_checking = self.redemption.is_checking(self.state);
        if self.redemption.enter(&mut self.state, Instant::now()) {
            self.trace_rate_limit_expired();
        }
        self.sync_code_input(cx);
        self.sync_rate_limit_timer(cx);
        self.clear_copied();
        tracing::info!(
            event = "supershare.entered", session = std::process::id(),
            enabled = self.state.enabled(), preview = self.mode.is_preview(),
            redemption_checking, ?before, after = ?self.state,
        );
        cx.notify();
    }

    pub fn leave(&mut self, cx: &mut Context<Self>) {
        self.visible = false;
        self.rate_limit_task = None;
        self.clear_copied();
        if let Some(operation) = self.state.page.operation() {
            tracing::info!(
                event = "supershare.operation_canceled",
                session = std::process::id(),
                operation,
                reason = "navigation",
            );
            self.state.page.cancel_pending();
        }
        cx.notify();
    }

    fn copy_text(&mut self, text: &str, copied: Copied, cx: &mut Context<Self>) {
        cx.write_to_clipboard(ClipboardItem::new_string(text.to_owned()));
        self.copied = Some(copied);
        self.copy_reset = Some(cx.spawn(async move |view, cx| {
            cx.background_executor().timer(COPY_FEEDBACK).await;
            let _ = view.update(cx, |this, cx| {
                if this.copied == Some(copied) {
                    this.clear_copied();
                    cx.notify();
                }
            });
        }));
        cx.notify();
    }

    fn clear_copied(&mut self) {
        self.copied = None;
        self.copy_reset = None;
    }

    fn button(id: &'static str, label: &'static str, action: Action, cx: &Context<Self>) -> Button {
        Button::new(id, label)
            .on_press(cx.listener(move |this, (), window, cx| this.dispatch(action, window, cx)))
    }

    fn activate(&mut self, plan: Plan, payment: Payment, cx: &mut Context<Self>) {
        let previous = self.state.activation();
        let activation = self.state.enable(plan, payment, SystemTime::now());
        tracing::info!(
            event = "supershare.activated",
            session = std::process::id(),
            requested_plan = plan.code(),
            effective_plan = activation.plan().code(),
            ?previous,
            ?activation,
            preview = self.mode.is_preview(),
        );
        self.storage.save(activation);
        self.schedule_expiration(cx);
        self.sync_code_input(cx);
        self.sync_rate_limit_timer(cx);
    }

    fn check_expiration(&mut self, cx: &mut Context<Self>) {
        let _ = self.poll_expiration(cx);
    }

    fn poll_expiration(&mut self, cx: &mut Context<Self>) -> Option<Duration> {
        let before_page = self.state.page;
        let before_focus = self.focus_target();
        match self.state.check_expiration(SystemTime::now()) {
            ExpirationCheck::NoDeadline => None,
            ExpirationCheck::Pending { remaining } => Some(remaining.min(EXPIRATION_POLL_CAP)),
            ExpirationCheck::Expired => {
                self.expiration_task = None;
                self.storage.clear();
                self.sync_code_input(cx);
                self.sync_rate_limit_timer(cx);
                tracing::info!(
                    event = "supershare.expired",
                    session = std::process::id(),
                    preview = self.mode.is_preview(),
                );
                if self.state.page != before_page || self.focus_target() != before_focus {
                    cx.emit(SuperShareEvent::FocusChanged);
                }
                cx.notify();
                None
            }
        }
    }

    fn schedule_expiration(&mut self, cx: &Context<Self>) {
        self.expiration_task = self.state.has_deadline().then(|| {
            cx.spawn(async move |view, cx| {
                // Evaluate the wall clock and current activation together on each wake so
                // a backward clock jump near the deadline reschedules instead of abandoning expiry.
                while let Some(delay) = view.update(cx, Self::poll_expiration).ok().flatten() {
                    cx.background_executor().timer(delay).await;
                }
            })
        });
    }

    fn dispatch(&mut self, action: Action, window: &mut Window, cx: &mut Context<Self>) {
        let before = self.state;
        self.clear_copied();
        match action {
            Action::SelectPlan(plan) if matches!(self.state.page, Page::Offer(_)) => {
                self.state.page = Page::Offer(plan);
            }
            Action::Checkout if matches!(self.state.page, Page::Offer(_)) => {
                self.open_checkout(
                    self.state.page.plan(),
                    Payment::default_for(language(cx)),
                    window,
                    cx,
                );
            }
            Action::SelectPayment(payment) => {
                if let Page::Checkout {
                    plan,
                    payment: current,
                    confirmation,
                } = self.state.page
                    && payment != current
                    && !confirmation.busy()
                {
                    self.state.page = Page::Checkout {
                        plan,
                        payment,
                        confirmation: Confirmation::Ready,
                    };
                }
            }
            Action::Confirm => {
                let before_focus = self.focus_target();
                self.confirm(cx);
                if self.focus_target() != before_focus {
                    self.focus_current(window, cx);
                }
            }
            Action::Back
                if matches!(self.state.page, Page::Checkout { .. })
                    || (matches!(self.state.page, Page::Redeem { .. })
                        && !self.redemption.is_checking(self.state)) =>
            {
                self.state.page = Page::Offer(self.state.page.plan());
                self.sync_rate_limit_timer(cx);
                self.focus_current(window, cx);
            }
            Action::Redeem
                if matches!(
                    self.state.page,
                    Page::Offer(_)
                        | Page::Enabled {
                            plan: Plan::Month,
                            ..
                        }
                ) =>
            {
                self.state.page = Page::Redeem {
                    plan: self.state.page.plan(),
                };
                self.sync_code_input(cx);
                self.sync_rate_limit_timer(cx);
                self.focus_current(window, cx);
            }
            Action::SubmitCode => {
                let before_focus = self.focus_target();
                self.redeem(cx);
                if self.focus_target() != before_focus {
                    self.focus_current(window, cx);
                }
            }
            Action::StartSharing if self.state.can_start_sharing() => {
                cx.emit(SuperShareEvent::StartSharing);
            }
            Action::ReturnToCheckout => self.return_to_checkout(window, cx),
            _ => {}
        }
        tracing::info!(
            event = "supershare.action", session = std::process::id(),
            ?action, ?before, after = ?self.state, preview = self.mode.is_preview(),
        );
        cx.notify();
    }

    fn confirm(&mut self, cx: &Context<Self>) {
        let Page::Checkout {
            plan,
            payment,
            confirmation,
        } = self.state.page
        else {
            return;
        };
        let (attempt, delay) = match confirmation {
            Confirmation::Ready => (Attempt::Initial, CONFIRM_DELAY),
            Confirmation::Unconfirmed => (Attempt::Retry, ENABLE_DELAY),
            Confirmation::Checking { .. } => return,
        };
        self.sequence += 1;
        let operation = self.sequence;
        self.state.page = Page::Checkout {
            plan,
            payment,
            confirmation: Confirmation::Checking { operation, attempt },
        };
        cx.spawn(async move |view, cx| {
            cx.background_executor().timer(delay).await;
            let _ = view.update(cx, |this, cx| {
                if !this.accept_completion(operation) {
                    return;
                }
                let before_page = this.state.page;
                let before_focus = this.focus_target();
                // Confirmation is intentionally local-only without payment verification.
                match attempt {
                    Attempt::Initial => {
                        this.state.page = Page::Checkout {
                            plan,
                            payment,
                            confirmation: Confirmation::Unconfirmed,
                        };
                    }
                    Attempt::Retry => this.activate(plan, payment, cx),
                }
                this.trace_completion(operation);
                if this.state.page != before_page || this.focus_target() != before_focus {
                    cx.emit(SuperShareEvent::FocusChanged);
                }
                cx.notify();
            });
        })
        .detach();
    }

    fn accept_completion(&self, operation: usize) -> bool {
        let current = self.state.page.operation();
        if current == Some(operation) {
            return true;
        }
        tracing::info!(
            event = "supershare.completion_discarded",
            session = std::process::id(),
            operation,
            ?current,
            reason = "canceled_or_superseded",
        );
        false
    }

    fn trace_completion(&self, operation: usize) {
        tracing::info!(
            event = "supershare.completed", session = std::process::id(),
            operation, state = ?self.state, preview = self.mode.is_preview(), network = false,
        );
    }
}

impl Render for SuperShare {
    fn render(&mut self, window: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        let theme = windshare_ui::Theme::current(window, cx);
        let stage = layout::Stage::for_window(window);
        let content = match self.state.page {
            Page::Offer(plan) => self.offer_page(theme, stage, plan, window, cx),
            Page::Checkout {
                plan,
                payment,
                confirmation,
            } => self.checkout_page(theme, stage, plan, payment, confirmation, cx),
            Page::Redeem { .. } => self.redemption_page(
                theme,
                self.redemption.status(self.state, Instant::now()),
                cx,
            ),
            Page::ActivationComplete(_) => {
                self.enabled_page(theme, stage, EnabledMode::ActivationComplete, window, cx)
            }
            Page::Enabled { plan, .. } => self.enabled_page(
                theme,
                stage,
                EnabledMode::Reopened {
                    show_redeem: plan == Plan::Month,
                },
                window,
                cx,
            ),
        };
        windshare_ui::column()
            .id("super-page-scroll")
            .size_full()
            .overflow_y_scroll()
            // Keep a mounted fallback focus target whenever inputs or buttons are disabled.
            .track_focus(&self.container_focus)
            .child(
                windshare_ui::column()
                    .w_full()
                    // Preserve the natural scroll extent when a centered form exceeds the viewport.
                    .flex_shrink_0()
                    .min_h(gpui::px(stage.height))
                    .justify_center()
                    .px(gpui::px(stage.gutter))
                    .py(gpui::px(24.))
                    .child(content),
            )
    }
}
