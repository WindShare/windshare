use crate::model::{Page, SettingsSection};
use std::collections::BTreeMap;
use windshare_host::{
    ConfigFailure, Connection, Failure, HostFailure, Model, RefreshFailure, RefreshFailureId,
    RefreshSource,
};

#[cfg(test)]
#[path = "refresh_tests.rs"]
mod tests;

#[derive(Debug, PartialEq, Eq)]
pub enum RuntimeNotice<'a> {
    Closed(&'a HostFailure),
    Refresh(RefreshSource, &'a RefreshFailure),
    RecheckDownloads,
}

/// Only active diagnostics can be hidden. The host still owns their recovery.
#[derive(Default)]
pub struct RefreshNotices {
    hidden: BTreeMap<RefreshFailureId, RefreshSource>,
}

impl RefreshNotices {
    pub fn dismiss(&mut self, model: &Model, id: RefreshFailureId) {
        // A click from the previous frame must not dismiss a replacement failure.
        let Some((source, failure)) = model
            .refresh_failures
            .active()
            .find(|(_, failure)| failure.id == id)
        else {
            return;
        };
        self.hidden.insert(id, source);
        tracing::debug!(
            event = "desktop.refresh_notice_hidden",
            session_id = ?model.session_id,
            ?id,
            ?source,
            code = %failure.error.code,
        );
    }

    pub fn reset_retained(&mut self) {
        self.hidden.retain(|_, source| !source.is_retained());
    }

    pub fn reconcile(&mut self, model: &Model) {
        self.hidden.retain(|id, _| {
            model
                .refresh_failures
                .active()
                .any(|(_, failure)| failure.id == *id)
        });
    }

    pub fn select<'a>(
        &self,
        model: &'a Model,
        page: Page,
        section: SettingsSection,
        rendered_config: Option<&ConfigFailure>,
        shown: &[Option<&Failure>],
    ) -> Vec<RuntimeNotice<'a>> {
        let mut notices = Vec::new();
        if let Connection::Closed(Err(error)) = &model.connection {
            notices.push(RuntimeNotice::Closed(error));
        }
        for (source, failure) in model.refresh_failures.active() {
            if !relevant(source, page, section)
                || rendered_config.is_some_and(|c| failure.error.config_failure.as_deref() == Some(c))
                || shown.iter().flatten().any(|other| other.same_diagnostic(&failure.error))
                || notices.iter().any(|notice| {
                    matches!(notice, RuntimeNotice::Refresh(_, other) if other.id == failure.id)
                })
            {
                continue;
            }
            // A rejected request has no new scan result. Keep a single recovery action.
            if source == RefreshSource::RetainedScan
                && model
                    .refresh_failures
                    .contains_key(&RefreshSource::RetainedRequest)
            {
                continue;
            }
            if self.hidden.contains_key(&failure.id) {
                if source.is_retained() && page == Page::Transfers {
                    notices.push(RuntimeNotice::RecheckDownloads);
                }
            } else {
                notices.push(RuntimeNotice::Refresh(source, failure));
            }
        }
        notices
    }
}

fn relevant(source: RefreshSource, page: Page, section: SettingsSection) -> bool {
    match source {
        RefreshSource::Preferences => matches!(page, Page::Share | Page::Settings),
        RefreshSource::AccountSelection | RefreshSource::AccountView => {
            page == Page::Share || (page == Page::Settings && section == SettingsSection::Account)
        }
        RefreshSource::RetainedRequest | RefreshSource::RetainedScan => {
            matches!(page, Page::Receive | Page::Transfers)
        }
    }
}
