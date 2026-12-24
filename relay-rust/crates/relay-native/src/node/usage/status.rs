use std::collections::BTreeSet;
use windshare_relay_access::{AccountId, usage::STATUS_BATCH_ENTRIES};

#[derive(Clone, Copy, Debug)]
pub(super) struct Rotation {
    after: Option<AccountId>,
}

impl Rotation {
    pub(super) const fn new() -> Self {
        Self { after: None }
    }

    pub(super) fn select(&mut self, residents: BTreeSet<AccountId>) -> Vec<AccountId> {
        let mut accounts: Vec<_> = residents.into_iter().collect();
        if accounts.len() <= STATUS_BATCH_ENTRIES {
            self.after = None;
            return accounts;
        }

        // Resume by identity even if shares disappeared before the cursor.
        // Save the end of the circular walk before canonicalizing the wire list.
        let start = self
            .after
            .map_or(0, |last| accounts.partition_point(|id| *id <= last));
        accounts.rotate_left(start);
        accounts.truncate(STATUS_BATCH_ENTRIES);
        self.after = accounts.last().copied();
        accounts.sort_unstable();
        accounts
    }
}
