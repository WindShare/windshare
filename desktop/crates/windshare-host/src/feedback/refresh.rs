use crate::Failure;
use std::{collections::BTreeMap, sync::Arc};

#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub enum RefreshSource {
    Preferences,
    AccountSelection,
    AccountView,
    RetainedRequest,
    RetainedScan,
}

impl RefreshSource {
    pub const fn is_retained(self) -> bool {
        matches!(self, Self::RetainedRequest | Self::RetainedScan)
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub struct RefreshFailureId(u64);

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RefreshFailure {
    pub id: RefreshFailureId,
    pub error: Arc<Failure>,
}

/// An uninterrupted diagnostic can outlive any one source reporting it. Assign
/// identity as replies arrive, before an observer can coalesce recovery edges.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct RefreshFailures {
    sequence: u64,
    active: BTreeMap<RefreshSource, RefreshFailure>,
}

impl RefreshFailures {
    pub fn update(&mut self, source: RefreshSource, error: Option<Failure>) {
        let Some(error) = error else {
            self.active.remove(&source);
            return;
        };
        if self.get(&source) == Some(&error) {
            return;
        }
        // A queue refusal in the download inventory must remain independent of
        // an identical refusal while loading settings.
        let id = self
            .active
            .iter()
            .find_map(|(other, active)| {
                (source.is_retained() == other.is_retained()
                    && active.error.same_diagnostic(&error))
                .then_some(active.id)
            })
            .unwrap_or_else(|| {
                self.sequence += 1;
                RefreshFailureId(self.sequence)
            });
        self.active.insert(
            source,
            RefreshFailure {
                id,
                error: Arc::new(error),
            },
        );
    }

    pub fn get(&self, source: &RefreshSource) -> Option<&Failure> {
        self.active.get(source).map(|active| active.error.as_ref())
    }

    pub fn contains_key(&self, source: &RefreshSource) -> bool {
        self.active.contains_key(source)
    }

    pub fn active(&self) -> impl ExactSizeIterator<Item = (RefreshSource, &RefreshFailure)> {
        self.active.iter().map(|(&source, active)| (source, active))
    }

    pub const fn is_empty(&self) -> bool {
        self.active.is_empty()
    }
}

impl Failure {
    pub fn same_diagnostic(&self, other: &Self) -> bool {
        self == other
            || (self.config_failure.is_some() && self.config_failure == other.config_failure)
    }
}
