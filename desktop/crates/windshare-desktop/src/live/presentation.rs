use super::{
    Runtime,
    application::{Application, ForegroundRequest},
    session::QuitState,
};
use crate::{
    desktop::Desktop,
    feedback::ErrorScope,
    flow_state::ShareRun,
    model::{Page, Share, ShareAge, ShareContents, ShareSource, ShareState},
    sharing::LinkDisclosure,
};
use gpui::{Context, Window};
use std::time::{Instant, SystemTime};
use windshare_activation::{ActivationToken, PresentAction, PresentTrigger};
use windshare_ui::{Icon, Tone};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum FallbackPresentation {
    ColdStart,
    InAppRecovery,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) enum DeferredPresentation {
    ColdStart,
    External(Option<ActivationToken>),
    InAppRecovery,
}

impl DeferredPresentation {
    const fn as_trigger(&self) -> PresentTrigger<'_> {
        match self {
            Self::ColdStart => PresentTrigger::ColdStart,
            Self::External(token) => PresentTrigger::External(token.as_ref()),
            Self::InAppRecovery => PresentTrigger::InAppRecovery,
        }
    }
}

pub(super) fn resolve_presentation(
    external: Option<ForegroundRequest>,
    fallback: Option<FallbackPresentation>,
) -> Option<DeferredPresentation> {
    if let Some(foreground) = external {
        return Some(DeferredPresentation::External(foreground.into_token()));
    }
    fallback.map(|fallback| match fallback {
        FallbackPresentation::ColdStart => DeferredPresentation::ColdStart,
        FallbackPresentation::InAppRecovery => DeferredPresentation::InAppRecovery,
    })
}

impl Desktop {
    pub fn observe_activations(application: Application, window: &Window, cx: &Context<Self>) {
        cx.spawn_in(window, async move |view, cx| {
            loop {
                application.changed().await;
                if view.update_in(cx, Self::consume_activations).is_err() {
                    break;
                }
            }
        })
        .detach();
    }

    /// Drains queued shares and external foreground requests.
    pub(super) fn consume_activations(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        self.consume_activations_inner(None, window, cx);
    }

    /// Drains queued shares and presents the window using any queued external foreground
    /// request, or `fallback` when no external request was queued.
    pub(super) fn consume_activations_or_present(
        &mut self,
        fallback: FallbackPresentation,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.consume_activations_inner(Some(fallback), window, cx);
    }

    fn consume_activations_inner(
        &mut self,
        fallback: Option<FallbackPresentation>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let pending = {
            let Runtime::Native(session) = &self.runtime else {
                return;
            };
            session.application.drain_pending()
        };
        for operation_id in pending.shares {
            self.present_native_operation(&operation_id, window, cx);
        }
        if let Some(error) = pending.error {
            // Surface OS activation rejections in the shell error layer so they
            // remain visible on showcase pages (such as SuperShare), scrolled
            // workspaces, and active overlays without overriding page navigation.
            self.report_error(ErrorScope::Share, "os_activation", error, cx);
        }
        let Some(target) = resolve_presentation(pending.foreground, fallback) else {
            return;
        };
        window.defer(cx, move |window, cx| {
            let is_foreground = Self::window_is_foreground(window);
            match windshare_activation::present_window(window, target.as_trigger(), is_foreground) {
                PresentAction::Handled => {}
                PresentAction::FallbackActivate => {
                    window.activate_window();
                    // Activates the `NSApplication` on macOS; GPUI's Windows and Linux backends
                    // treat `App::activate` as a no-op.
                    cx.activate(true);
                }
            }
        });
    }

    fn window_is_foreground(window: &Window) -> bool {
        window.is_visible() && window.is_window_active()
    }

    pub(super) fn present_native_operation(
        &mut self,
        operation_id: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> Option<usize> {
        let Runtime::Native(session) = &mut self.runtime else {
            return None;
        };
        let model = session.controller(cx).model();
        let operation = model.operations.iter().find(|op| op.id == operation_id)?;
        session.interaction_epoch += 1;
        let epoch = session.interaction_epoch;
        if let QuitState::Confirming { generation } = session.quit_state {
            session.cancel_quit(generation, cx);
        }
        if let Some(token) = self.picker.cancel() {
            tracing::info!(
                event = "desktop.picker_preempted",
                picker_token = token.as_u64(),
                epoch,
                operation = operation_id
            );
        }
        windshare_ui::dismiss_prompts(cx);
        let existing = self.shares.iter().position(|share| matches!(&share.source, ShareSource::Native { operation_id: id } if id == operation_id));
        let index = if let Some(index) = existing {
            index
        } else {
            let name = operation.paths.first().map_or_else(String::new, |path| {
                path.file_name()
                    .unwrap_or(path.as_os_str())
                    .to_string_lossy()
                    .into_owned()
            });
            let count = operation.paths.len();
            self.operation_sequence += 1;
            self.shares.insert(
                0,
                Share {
                    id: self.operation_sequence,
                    source: ShareSource::Native {
                        operation_id: operation_id.into(),
                    },
                    name: if count > 1 {
                        format!("{name} + {}", count - 1)
                    } else {
                        name
                    },
                    contents: ShareContents::Selected(count),
                    size: None,
                    age: ShareAge::CreatedAt(SystemTime::now()),
                    tone: Tone::Mint,
                    symbol: Icon::Folder,
                    omissions: None,
                    state: ShareState::Preparing { error: None },
                },
            );
            0
        };
        let has_account = super::projection::has_official_account(&model);
        let locally_stopping = model.is_operation_stopping(&operation.id);
        let share = &mut self.shares[index];
        super::projection::update_share(share, operation, has_account, locally_stopping);
        let id = share.id;
        let perch = self.intro_anchors.perch.get();
        let animation = cx
            .global::<crate::preferences::ShareAnimationSettings>()
            .choice;
        // Reopening an existing operation keeps its original run, so an
        // entrance that already played is not staged a second time.
        let run = *session
            .presentations
            .entry(operation_id.into())
            .or_insert_with(|| ShareRun::new(id, Instant::now(), perch, animation));
        self.clear_error_for(ErrorScope::Share, "share_presented", cx);
        self.link_disclosure = LinkDisclosure::Summary;
        self.navigate(Page::Share, window, cx);
        self.present_share(run, window, cx);
        cx.notify();
        Some(id)
    }
}
