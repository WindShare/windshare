mod view;

use crate::{
    account::{AccountEntry, AccountPage},
    desktop::Desktop,
    flow_state::{COPY_FEEDBACK_MS, ShareFlow},
    live::{HostStore, Runtime, host_share_state},
    localization::{Text, language},
    model::{Overlay, Page, ShareSource},
    sharing::LinkDisclosure,
};
use gpui::{
    App, ClipboardItem, Div, Entity, Subscription, Task, WeakEntity, Window, prelude::*, px,
};
use std::{sync::Arc, time::Duration};
use windshare_host::{
    AccountState, AccountView, Connection, Controller, Pickup, PickupAction, PickupCode,
    PickupMode, PickupPhase, PickupProblem, PickupReply, RepeatAccess, ShareState,
};
use windshare_ui::{Button, ButtonStyle, Icon, Tone, row};

fn now_ms() -> i64 {
    chrono::Utc::now().timestamp_millis()
}

struct Target<'a> {
    host: &'a Entity<HostStore>,
    operation: &'a str,
    task: &'a str,
    offer: Option<&'a Pickup>,
}

impl Desktop {
    fn pickup_target<'a>(&'a self, id: usize, cx: &'a App) -> Option<Target<'a>> {
        let Runtime::Native(session) = &self.runtime else {
            return None;
        };
        let share = self.shares.iter().find(|s| s.id == id && s.live())?;
        let ShareSource::Native { operation_id } = &share.source else {
            return None;
        };
        let ShareState::Sharing {
            task_id, pickup, ..
        } = host_share_state(session.model(cx), operation_id)?
        else {
            return None;
        };
        Some(Target {
            host: &session.host,
            operation: operation_id,
            task: task_id,
            offer: pickup.as_deref(),
        })
    }

    pub(super) fn pickup_controls(&self, id: usize, cx: &Context<Self>) -> Option<Div> {
        let target = self.pickup_target(id, cx)?;
        let locale = language(cx);
        let expanded = self.expanded_pickup(id, cx).is_some();
        let running = target.offer.filter(|p| p.running());
        let button = Button::new(("pickup-toggle", id), locale.text(Text::PickupCode))
            .compact()
            .style(if running.is_some() || expanded {
                ButtonStyle::Tinted(Tone::Mint)
            } else {
                ButtonStyle::Quiet
            })
            .trailing_icon(if expanded {
                Icon::ChevronUp
            } else {
                Icon::ChevronDown
            })
            .on_press(cx.listener(move |this, (), window, cx| this.toggle_pickup(id, window, cx)));
        Some(
            row()
                .gap(px(2.))
                .child(button)
                .when_some(running, |el, offer| {
                    let generation = offer.generation;
                    el.child(
                        Button::new(("pickup-close", id), "")
                            .icon(Icon::Close)
                            .compact()
                            .style(ButtonStyle::Quiet)
                            .tooltip(locale.text(Text::PickupClose))
                            .on_press(cx.listener(move |this, (), _, cx| {
                                this.close_pickup(id, generation, cx);
                            })),
                    )
                }),
        )
    }

    pub(super) fn expanded_pickup(&self, id: usize, cx: &App) -> Option<Entity<PickupPanel>> {
        self.pickup_panel
            .as_ref()
            .filter(|panel| panel.read(cx).id == id)
            .cloned()
    }

    // Navigation drops the private response channel, digits and clock together.
    // The share keeps its lease until explicitly closed or retired by the engine.
    pub(crate) fn retain_pickup_panel(&mut self, cx: &App) {
        let Some(panel) = &self.pickup_panel else {
            return;
        };
        let id = panel.read(cx).id;
        // A sign-in dialog temporarily covers the panel. Dismissing it must
        // return to the same running offer, without opening another code.
        let visible = match self
            .overlays
            .iter()
            .rev()
            .map(|frame| &frame.content)
            .find(|layer| !matches!(layer, Overlay::Account(_)))
        {
            Some(Overlay::Detail(detail)) => *detail == id,
            None => {
                self.page == Page::Share
                    && matches!(self.share_flow, ShareFlow::Running(run) if run.share_id == id)
            }
            _ => false,
        };
        if !visible || self.pickup_target(id, cx).is_none() {
            self.pickup_panel = None;
        }
    }

    fn toggle_pickup(&mut self, id: usize, window: &mut Window, cx: &mut Context<Self>) {
        if self.expanded_pickup(id, cx).is_some() {
            self.pickup_panel = None;
        } else if let Some(target) = self.pickup_target(id, cx) {
            let host = target.host.clone();
            let operation = target.operation.to_owned();
            let task = target.task.to_owned();
            self.link_disclosure = LinkDisclosure::Summary;
            let desktop = cx.weak_entity();
            self.pickup_panel = Some(
                cx.new(|cx| PickupPanel::new(desktop, id, operation, task, &host, window, cx)),
            );
        }
        cx.notify();
    }

    fn close_pickup(&mut self, id: usize, generation: u64, cx: &mut Context<Self>) {
        let Some(target) = self.pickup_target(id, cx) else {
            return;
        };
        let result = target.host.read(cx).controller().pickup(
            target.operation,
            target.task,
            PickupAction::Close { generation },
        );
        self.pickup_panel = None;
        cx.spawn(async move |view, cx| {
            if !matches!(result.recv().await, Ok(PickupReply::Accepted)) {
                let _ = view.update(cx, |this, cx| this.notify(Text::PickupCloseFailed, cx));
            }
        })
        .detach();
        cx.notify();
    }
}

enum Reveal {
    Hidden,
    Opening,
    Reading,
    Visible(PickupCode),
    Failed(PickupProblem),
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum RepeatControl {
    Unavailable,
    Toggle,
    SignIn,
    Manage(AccountEntry),
}

impl RepeatControl {
    fn resolve(offer: Option<&Pickup>, account: Option<&AccountView>) -> Self {
        let Some(offer) = offer else {
            return Self::Unavailable;
        };
        if offer.repeat_access == RepeatAccess::Deployment {
            return Self::Toggle;
        }
        let Some(view) = account else {
            return Self::Unavailable;
        };
        // A stored selection may have been revoked. Relay quota, on the
        // other hand, has no bearing on pickup admission.
        if view.status.unknown()
            || matches!(
                view.status.state,
                AccountState::StorageError | AccountState::Denied
            )
        {
            Self::Manage(AccountEntry::for_view(view))
        } else if view.status.signed_out() {
            Self::SignIn
        } else {
            Self::Toggle
        }
    }
}

pub struct PickupPanel {
    desktop: WeakEntity<Desktop>,
    repeat: RepeatControl,
    id: usize,
    operation: String,
    task: String,
    controller: Controller,
    offer: Option<Arc<Pickup>>,
    connected: bool,
    reveal: Reveal,
    pending: Option<Task<()>>,
    clock: Option<Task<()>>,
    copied: Option<Task<()>>,
    _subscriptions: [Subscription; 3],
}

impl PickupPanel {
    fn new(
        desktop: WeakEntity<Desktop>,
        id: usize,
        operation: String,
        task: String,
        host: &Entity<HostStore>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> Self {
        let mut panel = Self {
            desktop,
            repeat: RepeatControl::Unavailable,
            id,
            operation,
            task,
            controller: host.read(cx).controller().clone(),
            offer: None,
            connected: false,
            reveal: Reveal::Hidden,
            pending: None,
            clock: None,
            copied: None,
            _subscriptions: [
                HostStore::observe(host, cx, |this, _, cx| this.sync(cx)),
                cx.observe_window_activation(window, |this, _, cx| {
                    this.clock = None;
                    cx.notify();
                }),
                cx.observe_window_visibility(window, |this, _, _, cx| {
                    this.clock = None;
                    cx.notify();
                }),
            ],
        };
        panel.sync(cx);
        if panel.connected
            && panel
                .offer
                .as_ref()
                .is_none_or(|p| p.phase == PickupPhase::Closed)
        {
            panel.open(PickupMode::Single, cx);
        }
        panel
    }

    fn sync(&mut self, cx: &mut Context<Self>) {
        let model = self.controller.model();
        let offer = match host_share_state(&model, &self.operation) {
            Some(ShareState::Sharing {
                task_id, pickup, ..
            }) if task_id == &self.task => pickup.clone(),
            _ => None,
        };
        let repeat = RepeatControl::resolve(offer.as_deref(), model.account.as_ref());
        let connected = model.connection == Connection::Connected;
        let changed =
            self.offer.as_ref().map(|p| p.generation) != offer.as_ref().map(|p| p.generation);
        let readable = connected && offer.as_ref().is_some_and(|p| p.readable(now_ms()));
        if self.connected == connected
            && self.repeat == repeat
            && self.offer == offer
            && (!matches!(self.reveal, Reveal::Visible(_)) || readable)
        {
            return;
        }
        self.repeat = repeat;
        self.offer = offer;
        self.connected = connected;
        // An unacknowledged replacement can be replayed on reconnect. Do not
        // reveal the predecessor again while waiting for the new generation.
        if !changed && matches!(self.reveal, Reveal::Opening) {
            cx.notify();
            return;
        }
        if changed || !readable {
            self.clock = None;
            self.pending = None;
            self.copied = None;
            self.reveal = Reveal::Hidden;
        }
        if readable && matches!(self.reveal, Reveal::Hidden) {
            self.read(cx);
        }
        cx.notify();
    }

    fn open(&mut self, mode: PickupMode, cx: &mut Context<Self>) {
        let generation = self.offer.as_ref().map_or(0, |p| p.generation);
        self.copied = None;
        self.reveal = Reveal::Opening;
        self.submit(PickupAction::Open { generation, mode }, cx);
    }

    fn read(&mut self, cx: &mut Context<Self>) {
        let Some(offer) = &self.offer else { return };
        self.reveal = Reveal::Reading;
        self.submit(
            PickupAction::Read {
                generation: offer.generation,
            },
            cx,
        );
    }

    fn submit(&mut self, action: PickupAction, cx: &mut Context<Self>) {
        let response = self.controller.pickup(&self.operation, &self.task, action);
        self.pending = Some(cx.spawn(async move |view, cx| {
            let reply = response.recv().await.unwrap_or(PickupReply::Failed(PickupProblem::Unavailable));
            let _ = view.update(cx, |this, cx| {
                this.pending = None;
                match reply {
                    PickupReply::Accepted => this.sync(cx),
                    PickupReply::Code(code) => {
                        this.sync(cx);
                        if matches!(action, PickupAction::Read { generation }
                            if this.offer.as_ref().is_some_and(|p| p.generation == generation && p.readable(now_ms()))) && this.connected {
                            this.reveal = Reveal::Visible(code);
                        }
                    }
                    PickupReply::Failed(problem) => this.reveal = Reveal::Failed(problem),
                }
                cx.notify();
            });
        }));
        cx.notify();
    }

    fn copy(&mut self, cx: &mut Context<Self>) {
        self.sync(cx);
        let Reveal::Visible(code) = &self.reveal else {
            return;
        };
        cx.write_to_clipboard(ClipboardItem::new_string(code.digits().to_owned()));
        self.copied = Some(cx.spawn(async move |view, cx| {
            cx.background_executor()
                .timer(Duration::from_millis(COPY_FEEDBACK_MS))
                .await;
            let _ = view.update(cx, |this, cx| {
                this.copied = None;
                cx.notify();
            });
        }));
        cx.notify();
    }
}
