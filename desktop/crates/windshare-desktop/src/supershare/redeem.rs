use super::{
    SuperShare, SuperShareEvent,
    redeem_flow::canonical_code,
    state::{OFFLINE_CODE, PREVIEW_CODE, Page, REDEEM_DELAY},
};
use crate::live::{HostChange, HostStore};
use gpui::{Context, Entity};
use std::time::{Instant, SystemTime};
use windshare_host::{RedemptionStatus, SuperSharePlan};

pub enum RedeemMode {
    Preview,
    Native(Entity<HostStore>),
}

impl RedeemMode {
    pub(super) const fn is_preview(&self) -> bool {
        matches!(self, Self::Preview)
    }
}

impl SuperShare {
    pub(super) fn redeem(&mut self, cx: &mut Context<Self>) {
        if !matches!(self.state.page, Page::Redeem { .. }) || !self.redemption.can_edit(self.state)
        {
            return;
        }
        let raw = self.code.read(cx).value().trim();
        if raw.is_empty() {
            return;
        }
        match &self.mode {
            RedeemMode::Preview => {
                let status = if raw.eq_ignore_ascii_case(PREVIEW_CODE) {
                    RedemptionStatus::Succeeded {
                        plan: SuperSharePlan::LongTerm,
                    }
                } else if raw.eq_ignore_ascii_case(OFFLINE_CODE) {
                    RedemptionStatus::Unavailable
                } else {
                    RedemptionStatus::Invalid
                };
                self.sequence += 1;
                let id = format!("preview:{}", self.sequence);
                self.redemption.start(Some(id.clone()));
                self.sync_code_input(cx);
                self.sync_rate_limit_timer(cx);
                cx.spawn(async move |view, cx| {
                    cx.background_executor().timer(REDEEM_DELAY).await;
                    let _ = view.update(cx, |this, cx| this.complete_redemption(&id, status, cx));
                })
                .detach();
            }
            RedeemMode::Native(host) => {
                let Some(code) = canonical_code(raw) else {
                    self.redemption.reject_invalid();
                    self.sync_rate_limit_timer(cx);
                    tracing::info!(
                        event = "supershare.code_rejected_locally",
                        session = std::process::id(),
                        reason = "invalid_format",
                    );
                    return;
                };
                let Ok(key) = self.redemption.key(&code) else {
                    self.redemption.start(None);
                    self.sync_code_input(cx);
                    self.sync_rate_limit_timer(cx);
                    return;
                };
                let id = host.update(cx, |store, cx| store.redeem_supershare_code(code, key, cx));
                self.redemption.start(id);
                self.sync_code_input(cx);
                self.sync_rate_limit_timer(cx);
            }
        }
    }

    pub(super) fn host_changed(&mut self, change: &HostChange, cx: &mut Context<Self>) {
        let HostChange::ModelChanged { current, .. } = change else {
            return;
        };
        let Some(id) = self.redemption.pending_id() else {
            return;
        };
        if let Some(status) = current.supershare_request.result(id) {
            let id = id.to_owned();
            self.complete_redemption(&id, status, cx);
        }
    }

    fn complete_redemption(&mut self, id: &str, status: RedemptionStatus, cx: &mut Context<Self>) {
        let before_page = self.state.page;
        let before_focus = self.focus_target();
        if let Some(activation) = self.redemption.finish(
            id,
            status,
            &mut self.state,
            SystemTime::now(),
            Instant::now(),
        ) {
            self.code.update(cx, |input, cx| input.set_value("", cx));
            self.storage.save(activation);
            self.schedule_expiration(cx);
            tracing::info!(
                event = "supershare.redeemed",
                session = std::process::id(),
                operation_id = id,
                plan = activation.plan().code(),
                preview = self.mode.is_preview(),
            );
        }
        self.sync_code_input(cx);
        self.sync_rate_limit_timer(cx);
        if self.state.page != before_page || self.focus_target() != before_focus {
            cx.emit(SuperShareEvent::FocusChanged);
        }
        cx.notify();
    }
}
