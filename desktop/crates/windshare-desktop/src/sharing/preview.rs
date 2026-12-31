use crate::{
    desktop::Desktop,
    flow_state::SampleBundle,
    live::Runtime,
    localization::format_bytes,
    model::{Share, ShareAge, ShareSource, ShareState},
    sharing::{LinkDisclosure, SharePublication},
};
use gpui::{Context, Window};

impl Desktop {
    pub fn prepare_preview_share(
        &mut self,
        bundle: SampleBundle,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Runtime::Preview(preview) = &self.runtime else {
            return;
        };
        let delay = preview.delay;
        let operation = self.next_operation();
        self.shares.insert(
            0,
            Share {
                id: operation,
                source: ShareSource::Preview,
                name: bundle.name().into(),
                contents: bundle.contents(),
                size: Some(format_bytes(bundle.size_bytes())),
                age: ShareAge::JUST_NOW,
                tone: bundle.tone(),
                symbol: bundle.icon(),
                omissions: None,
                state: ShareState::Preparing {
                    error: None,
                    retry_at_ms: None,
                },
            },
        );
        self.link_disclosure = LinkDisclosure::Summary;
        self.present_share(self.share_run(operation, cx), window, cx);
        tracing::info!(
            event = "share.preparing",
            operation,
            preview_delay_ms = delay.as_millis(),
            ?bundle,
            preview = true
        );
        cx.spawn(async move |view, cx| {
            cx.background_executor().timer(delay).await;
            let _ = view.update(cx, |this, cx| {
                let Some(share) = this.shares.iter_mut().find(|share| share.id == operation) else {
                    return;
                };
                if !matches!(share.state, ShareState::Preparing { .. }) {
                    return;
                }
                share.state = ShareState::Live {
                    publication: SharePublication::preview(operation),
                    relay_status: None,
                    idle: Some(crate::sharing::PREVIEW_IDLE),
                };
                tracing::info!(event = "share.ready", operation, preview = true);
                cx.notify();
            });
        })
        .detach();
    }
}
